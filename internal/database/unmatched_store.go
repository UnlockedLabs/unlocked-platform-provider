package database

import (
	"context"
	"strings"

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

// MarkNotResident records that the platform's account isn't a resident's,
// unless it's marked already.
func (q *Queries) MarkNotResident(mark models.NonResidentAccount) error {
	key, _, err := linkKey(q.tx, mark.ProviderID)
	if err != nil {
		return newGetRecordsDBError(err, "account links")
	}
	if err := q.tx.Exec(`INSERT INTO platform_non_resident_accounts(provider_id,external_user_id,facility_id,actor_id,created_at)
		VALUES (?,?,?,?,?) ON CONFLICT (provider_id,external_user_id) DO NOTHING`,
		mark.ProviderID, key(mark.ExternalUserID), mark.FacilityID, mark.ActorID, mark.CreatedAt).Error; err != nil {
		return newCreateDBError(err, "account marked not a resident")
	}
	return nil
}

// NonResidentMark returns the account's mark as not a resident's, if any.
func (q *Queries) NonResidentMark(provider uint, account string) (models.NonResidentAccount, bool, error) {
	var mark models.NonResidentAccount
	key, _, err := linkKey(q.tx, provider)
	if err != nil {
		return mark, false, newGetRecordsDBError(err, "account links")
	}
	found, err := first(q.tx.Where("provider_id=? AND external_user_id=?", provider, key(account)), &mark, "account marked not a resident")
	return mark, found, err
}

// UnmarkNotResident removes the account's mark as not a resident's, and
// reports whether it had one.
func (q *Queries) UnmarkNotResident(provider uint, account string) (bool, error) {
	key, _, err := linkKey(q.tx, provider)
	if err != nil {
		return false, newGetRecordsDBError(err, "account links")
	}
	res := q.tx.Where("provider_id=? AND external_user_id=?", provider, key(account)).Delete(&models.NonResidentAccount{})
	if res.Error != nil {
		return false, newDeleteDBError(res.Error, "account marked not a resident")
	}
	return res.RowsAffected > 0, nil
}

// otherLinks are the account's links to residents other than user.
func (q *Queries) otherLinks(provider uint, account string, user uint) (*gorm.DB, error) {
	key, column, err := linkKey(q.tx, provider)
	if err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	return q.tx.Table("provider_user_mappings AS m").Where("m.provider_platform_id=? AND "+column+"=? AND m.user_id<>? AND m.deleted_at IS NULL", provider, key(account), user), nil
}

// CountOtherLinks counts the account's links to residents other than user.
func (q *Queries) CountOtherLinks(provider uint, account string, user uint) (int64, error) {
	others, err := q.otherLinks(provider, account, user)
	if err != nil {
		return 0, err
	}
	var n int64
	if err := others.Count(&n).Error; err != nil {
		return 0, newGetRecordsDBError(err, "account links")
	}
	return n, nil
}

// CountOtherLinksInUse counts the account's links to residents other than
// user who still have a seat or a course operation open on the platform.
func (q *Queries) CountOtherLinksInUse(provider uint, account string, user uint) (int64, error) {
	others, err := q.otherLinks(provider, account, user)
	if err != nil {
		return 0, err
	}
	var busy int64
	err = others.Where("EXISTS (SELECT 1 FROM platform_seat_assignments s JOIN platform_allocations a ON a.id=s.allocation_id WHERE s.user_id=m.user_id AND a.provider_id=m.provider_platform_id AND s.status IN ?) OR EXISTS (SELECT 1 FROM platform_course_operations o WHERE o.user_id=m.user_id AND o.provider_id=m.provider_platform_id AND o.status IN ?)", openSeatStatuses, []string{"pending", "running", "failed"}).
		Count(&busy).Error
	if err != nil {
		return 0, newGetRecordsDBError(err, "account links")
	}
	return busy, nil
}

// DeleteOtherLinks removes the account's links to residents other than
// user, and returns those residents.
func (q *Queries) DeleteOtherLinks(provider uint, account string, user uint) ([]uint, error) {
	others, err := q.otherLinks(provider, account, user)
	if err != nil {
		return nil, err
	}
	var dropped []models.UserMapping
	if err := others.Select("m.id, m.user_id").Find(&dropped).Error; err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	if len(dropped) == 0 {
		return nil, nil
	}
	ids, residents := make([]uint, len(dropped)), make([]uint, len(dropped))
	for i, d := range dropped {
		ids[i], residents[i] = d.ID, d.UserID
	}
	if err := q.tx.Where("id IN ?", ids).Delete(&models.UserMapping{}).Error; err != nil {
		return nil, newDeleteDBError(err, "account links")
	}
	return residents, nil
}

// DeleteAccountAssignments removes residents' course assignments on the
// platform, except those still waiting for a sign-in.
func (q *Queries) DeleteAccountAssignments(provider uint, residents []uint) error {
	if len(residents) == 0 {
		return nil
	}
	if err := q.tx.Where("provider_id=? AND user_id IN ? AND enrollment_id NOT LIKE ?", provider, residents, "%:awaiting-sign-in:%").Delete(&models.CourseAssignment{}).Error; err != nil {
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
