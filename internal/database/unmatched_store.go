package database

import (
	"context"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-contracts/users"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// GetNonResidentAccounts returns the platform's accounts staff marked as
// not a resident's, keyed as GetResidentMappings keys accounts.
func (db *DB) GetNonResidentAccounts(ctx context.Context, provider uint) (map[string]models.NonResidentAccount, error) {
	var rows []models.NonResidentAccount
	if err := db.WithContext(ctx).Where("provider_id=?", provider).Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "accounts marked not a resident")
	}
	out := make(map[string]models.NonResidentAccount, len(rows))
	for _, r := range rows {
		out[r.ExternalUserID] = r
	}
	return out, nil
}

// MarkNotResident records that account isn't a resident's. An account
// linked to a resident is refused: its link decides whose it is.
func (db *DB) MarkNotResident(ctx context.Context, provider, facility, actor uint, account string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, facility); err != nil {
			return err
		}
		key, _, err := linkKey(tx, provider)
		if err != nil {
			return newGetRecordsDBError(err, "account links")
		}
		linked, err := accountMappings(tx, provider, account)
		if err != nil {
			return newGetRecordsDBError(err, "account links")
		}
		if len(linked) > 0 {
			return newBadRequestDBError(ErrNonResidentIsLinked, ErrNonResidentIsLinked.Error())
		}
		mark := models.NonResidentAccount{ProviderID: provider, ExternalUserID: key(account), FacilityID: facility, ActorID: actor, CreatedAt: time.Now()}
		if err := tx.Exec(`INSERT INTO lms_non_resident_accounts(provider_id,external_user_id,facility_id,actor_id,created_at)
			VALUES (?,?,?,?,?) ON CONFLICT (provider_id,external_user_id) DO NOTHING`,
			mark.ProviderID, mark.ExternalUserID, mark.FacilityID, mark.ActorID, mark.CreatedAt).Error; err != nil {
			return newCreateDBError(err, "account marked not a resident")
		}
		return nil
	})
}

// UnmarkNotResident removes account's mark, so it counts as unmatched again.
func (db *DB) UnmarkNotResident(ctx context.Context, provider, facility uint, account string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, facility); err != nil {
			return err
		}
		key, _, err := linkKey(tx, provider)
		if err != nil {
			return newGetRecordsDBError(err, "account links")
		}
		res := tx.Where("provider_id=? AND external_user_id=?", provider, key(account)).Delete(&models.NonResidentAccount{})
		if res.Error != nil {
			return newDeleteDBError(res.Error, "account marked not a resident")
		}
		if res.RowsAffected == 0 {
			return newBadRequestDBError(ErrNonResidentMarkAbsent, ErrNonResidentMarkAbsent.Error())
		}
		return nil
	})
}

// GetLinkableResidents lists the facility's active residents with no
// account on the platform, by name.
func (db *DB) GetLinkableResidents(ctx context.Context, provider, facility uint) ([]models.Resident, error) {
	var rows []models.Resident
	err := db.WithContext(ctx).Where("facility_id=? AND role=? AND deactivated_at IS NULL", facility, users.Student).
		Where("NOT EXISTS (SELECT 1 FROM provider_user_mappings m WHERE m.user_id=users.id AND m.provider_platform_id=? AND m.deleted_at IS NULL)", provider).
		Order("name_last, name_first, id").Find(&rows).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "residents")
	}
	return rows, nil
}

// LinkUnmatchedAccount links the platform account m names to the resident
// m.UserID, at facility. An account with no link gets one, if the resident
// has no account on the platform yet. An account linked to several
// residents keeps only m.UserID's link, if the others have no access left
// on the platform to undo. Either way a mark as not a resident is removed.
func (db *DB) LinkUnmatchedAccount(ctx context.Context, facility uint, m *models.UserMapping) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, m.ProviderPlatformID, facility); err != nil {
			return err
		}
		var res models.Resident
		found, err := first(tx.Where("id=? AND facility_id=? AND role=? AND deactivated_at IS NULL", m.UserID, facility, users.Student), &res, "resident")
		if err != nil {
			return err
		}
		if !found {
			return newBadRequestDBError(ErrResidentNotLinkable, ErrResidentNotLinkable.Error())
		}
		key, _, err := linkKey(tx, m.ProviderPlatformID)
		if err != nil {
			return newGetRecordsDBError(err, "account links")
		}
		account := key(m.ExternalUserID)
		linked, err := accountMappings(tx, m.ProviderPlatformID, account)
		if err != nil {
			return newGetRecordsDBError(err, "account links")
		}
		switch {
		case len(linked) == 1:
			return newBadRequestDBError(ErrAccountAlreadyLinked, ErrAccountAlreadyLinked.Error())
		case len(linked) > 1:
			if err := keepOneLink(tx, m.ProviderPlatformID, account, m.UserID, linked); err != nil {
				return err
			}
		default:
			if _, has, err := accountFor(tx, m.ProviderPlatformID, m.UserID); err != nil {
				return err
			} else if has {
				return newBadRequestDBError(ErrResidentHasAccount, ErrResidentHasAccount.Error())
			}
			if err := linkAccount(tx, m); err != nil {
				return err
			}
			if err := dropAccountAssignments(tx, m.ProviderPlatformID, []uint{m.UserID}); err != nil {
				return err
			}
		}
		if err := tx.Where("provider_id=? AND external_user_id=?", m.ProviderPlatformID, account).Delete(&models.NonResidentAccount{}).Error; err != nil {
			return newDeleteDBError(err, "account marked not a resident")
		}
		return nil
	})
}

// keepOneLink removes an account's links to residents other than user. A
// resident whose seat or course operation on the platform is still open
// keeps theirs, and nothing is removed: ending their access needs the link.
func keepOneLink(tx *gorm.DB, provider uint, account string, user uint, linked []models.ResidentMapping) error {
	if !slices.ContainsFunc(linked, func(r models.ResidentMapping) bool { return r.UserID == user }) {
		return newBadRequestDBError(ErrAccountNotCandidate, ErrAccountNotCandidate.Error())
	}
	_, column, err := linkKey(tx, provider)
	if err != nil {
		return newGetRecordsDBError(err, "account links")
	}
	others := tx.Table("provider_user_mappings AS m").Where("m.provider_platform_id=? AND "+column+"=? AND m.user_id<>? AND m.deleted_at IS NULL", provider, account, user)
	var busy int64
	err = others.Session(&gorm.Session{}).
		Where("EXISTS (SELECT 1 FROM lms_seat_assignments s JOIN lms_allocations a ON a.id=s.allocation_id WHERE s.user_id=m.user_id AND a.provider_id=m.provider_platform_id AND s.status IN ?) OR EXISTS (SELECT 1 FROM lms_course_operations o WHERE o.user_id=m.user_id AND o.provider_id=m.provider_platform_id AND o.status IN ?)", openSeatStatuses, []string{"pending", "running", "failed"}).
		Count(&busy).Error
	if err != nil {
		return newGetRecordsDBError(err, "account links")
	}
	if busy > 0 {
		return newBadRequestDBError(ErrLinkedResidentInUse, ErrLinkedResidentInUse.Error())
	}
	var dropped []models.UserMapping
	if err := others.Select("m.id, m.user_id").Find(&dropped).Error; err != nil {
		return newGetRecordsDBError(err, "account links")
	}
	ids, residents := make([]uint, len(dropped)), make([]uint, len(dropped))
	for i, d := range dropped {
		ids[i], residents[i] = d.ID, d.UserID
	}
	if err := tx.Where("id IN ?", ids).Delete(&models.UserMapping{}).Error; err != nil {
		return newDeleteDBError(err, "account links")
	}
	return dropAccountAssignments(tx, provider, residents)
}

// dropAccountAssignments removes residents' course assignments on the
// platform, made for an account they no longer have: reactivating one
// would give the course back to that account, so enrolling them again
// starts a new enrollment for the account they have now.
func dropAccountAssignments(tx *gorm.DB, provider uint, residents []uint) error {
	if len(residents) == 0 {
		return nil
	}
	if err := tx.Where("provider_id=? AND user_id IN ? AND enrollment_id NOT LIKE ?", provider, residents, "%:awaiting-sign-in:%").Delete(&models.CourseAssignment{}).Error; err != nil {
		return newDeleteDBError(err, "course assignments")
	}
	return nil
}

// GetResidentNames returns the names of users, deleted or not, by ID.
func (db *DB) GetResidentNames(ctx context.Context, ids []uint) (map[uint]string, error) {
	var rows []models.Resident
	if err := db.WithContext(ctx).Unscoped().Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "residents")
	}
	out := make(map[uint]string, len(rows))
	for _, r := range rows {
		out[r.ID] = strings.TrimSpace(r.NameFirst + " " + r.NameLast)
	}
	return out, nil
}
