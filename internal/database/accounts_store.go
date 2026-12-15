package database

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// lockScope serializes workflow changes for one platform at one institution.
// Every course-access change takes it, and every LMS change is recorded as a
// durable operation before it is attempted.
func lockScope(tx *gorm.DB, provider, facility uint) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", fmt.Sprintf("lms-access/%d/%d", provider, facility)).Error
}

// residentMappings returns the platform's linked resident accounts by
// external user ID, from Provider Platforms' provider_user_mappings. A list
// longer than one is ambiguous, and callers treat it as unresolved rather
// than guess.
func residentMappings(tx *gorm.DB, provider uint) (map[string][]models.ResidentMapping, error) {
	return scanResidentMappings(tx, provider, nil)
}

// accountMappings is residentMappings for one platform account only.
func accountMappings(tx *gorm.DB, provider uint, external string) ([]models.ResidentMapping, error) {
	key, _, err := linkKey(tx, provider)
	if err != nil {
		return nil, err
	}
	m, err := scanResidentMappings(tx, provider, &external)
	return m[key(external)], err
}

// GetResidentLinks returns the platform's account links of residents who
// aren't deleted, oldest first.
func (db *DB) GetResidentLinks(ctx context.Context, provider uint) ([]models.UserMapping, error) {
	var rows []models.UserMapping
	if err := db.WithContext(ctx).Table("provider_user_mappings AS m").Select("m.*").
		Joins("JOIN users u ON u.id=m.user_id AND u.deleted_at IS NULL").
		Where("m.provider_platform_id=? AND m.deleted_at IS NULL AND u.role='student'", provider).
		Order("m.id").Scan(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	return rows, nil
}

func scanResidentMappings(tx *gorm.DB, provider uint, external *string) (map[string][]models.ResidentMapping, error) {
	key, column, err := linkKey(tx, provider)
	if err != nil {
		return nil, err
	}
	q := tx.Table("provider_user_mappings AS m").Select(column+" AS external_user_id,m.user_id,u.facility_id").
		Joins("JOIN users u ON u.id=m.user_id AND u.deleted_at IS NULL").
		Where("m.provider_platform_id=? AND m.deleted_at IS NULL AND u.role='student'", provider)
	if external != nil {
		q = q.Where(column+"=?", key(*external))
	}
	var rows []models.ResidentMapping
	e := q.Order("m.id").Scan(&rows).Error
	out := map[string][]models.ResidentMapping{}
	for _, r := range rows {
		out[r.ExternalUserID] = append(out[r.ExternalUserID], r)
	}
	return out, e
}

// linkKey returns how the platform's account links compare: as a Go
// function and as an expression on provider_user_mappings AS m. Provider
// Platforms saved Kolibri's account IDs as UUIDs with dashes, and Kolibri
// lists them as 32 lowercase hex characters; other platforms' IDs compare as
// stored.
func linkKey(tx *gorm.DB, provider uint) (func(string) string, string, error) {
	var kolibri int64
	if err := tx.Table("provider_platforms").Where("id=? AND type=?", provider, providerplatforms.Kolibri).Count(&kolibri).Error; err != nil {
		return nil, "", err
	}
	if kolibri == 0 {
		return func(id string) string { return id }, "m.external_user_id", nil
	}
	return kolibriAccountID, "lower(replace(m.external_user_id,'-',''))", nil
}

func kolibriAccountID(id string) string {
	return strings.ToLower(strings.ReplaceAll(id, "-", ""))
}

// accountFor returns the resident's account at the platform, if any. More
// than one distinct account is refused.
func accountFor(tx *gorm.DB, provider, user uint) (models.UserMapping, bool, error) {
	key, _, err := linkKey(tx, provider)
	if err != nil {
		return models.UserMapping{}, false, newGetRecordsDBError(err, "account links")
	}
	var rows []models.UserMapping
	if err := tx.Where("provider_platform_id=? AND user_id=?", provider, user).Order("id").Find(&rows).Error; err != nil {
		return models.UserMapping{}, false, newGetRecordsDBError(err, "account links")
	}
	if len(rows) == 0 {
		return models.UserMapping{}, false, nil
	}
	for i := range rows {
		rows[i].ExternalUserID = key(rows[i].ExternalUserID)
		if rows[i].ExternalUserID != rows[0].ExternalUserID {
			return models.UserMapping{}, false, newBadRequestDBError(ErrAccountLinkConflict, ErrAccountLinkConflict.Error())
		}
	}
	return rows[0], true, nil
}

func (db *DB) GetResidentAccount(ctx context.Context, provider, user uint) (models.UserMapping, bool, error) {
	return accountFor(db.WithContext(ctx), provider, user)
}

// GetSignInAccount is GetResidentAccount for signing the resident in. An
// account also linked to another resident, which only old Provider
// Platforms links can be, is refused: both would sign in as one platform
// user. Other uses still find it, so staff can end access while they fix
// the links.
func (db *DB) GetSignInAccount(ctx context.Context, provider, user uint) (models.UserMapping, bool, error) {
	tx := db.WithContext(ctx)
	m, found, err := accountFor(tx, provider, user)
	if err != nil || !found {
		return m, found, err
	}
	shared, err := accountMappings(tx, provider, m.ExternalUserID)
	if err != nil {
		return models.UserMapping{}, false, newGetRecordsDBError(err, "account links")
	}
	for _, r := range shared {
		if r.UserID != user {
			return models.UserMapping{}, false, newBadRequestDBError(ErrAccountShared, ErrAccountShared.Error())
		}
	}
	return m, true, nil
}

// GetOldKolibriLink returns the resident's Kolibri account link as Provider
// Platforms saved it, a UUID with dashes, while it still is one.
func (db *DB) GetOldKolibriLink(ctx context.Context, provider, user uint) (string, bool, error) {
	var ids []string
	err := db.WithContext(ctx).Table("provider_user_mappings AS m").Joins("JOIN provider_platforms p ON p.id=m.provider_platform_id").
		Where("m.provider_platform_id=? AND m.user_id=? AND m.deleted_at IS NULL AND p.type=?", provider, user, providerplatforms.Kolibri).
		Where("m.external_user_id<>lower(replace(m.external_user_id,'-',''))").Order("m.id").Limit(1).Pluck("m.external_user_id", &ids).Error
	if err != nil {
		return "", false, newGetRecordsDBError(err, "account links")
	}
	if len(ids) == 0 {
		return "", false, nil
	}
	return ids[0], true, nil
}

// ConvertKolibriLink stores the resident's links to Kolibri account id, once
// the connector has taken it over, in the form Kolibri lists it.
func (db *DB) ConvertKolibriLink(ctx context.Context, provider, user uint, id string) error {
	err := db.WithContext(ctx).Model(&models.UserMapping{}).
		Where("provider_platform_id=? AND user_id=? AND lower(replace(external_user_id,'-',''))=? AND external_user_id<>?", provider, user, id, id).
		Where("provider_platform_id IN (SELECT id FROM provider_platforms WHERE type=?)", providerplatforms.Kolibri).
		Updates(map[string]any{"external_user_id": id, "updated_at": time.Now()}).Error
	if err != nil {
		return newUpdateDBError(err, "account link")
	}
	return nil
}

// linkAccount records a new account for a resident who has none. The table
// has no unique constraints, so callers must hold the facility's lockScope;
// an account already linked to another resident is refused.
func linkAccount(tx *gorm.DB, m *models.UserMapping) error {
	key, column, err := linkKey(tx, m.ProviderPlatformID)
	if err != nil {
		return newGetRecordsDBError(err, "account links")
	}
	var others int64
	if err := tx.Table("provider_user_mappings AS m").Where("m.provider_platform_id=? AND "+column+"=? AND m.user_id<>? AND m.deleted_at IS NULL", m.ProviderPlatformID, key(m.ExternalUserID), m.UserID).Count(&others).Error; err != nil {
		return newGetRecordsDBError(err, "account links")
	}
	if others > 0 {
		return newBadRequestDBError(ErrAccountLinkedElsewhere, ErrAccountLinkedElsewhere.Error())
	}
	if err := tx.Create(m).Error; err != nil {
		return newCreateDBError(err, "account link")
	}
	return nil
}

// GetResident is the resident's row in core's users, even once core has
// deleted it or moved them.
func (db *DB) GetResident(ctx context.Context, user uint) (models.Resident, error) {
	var res models.Resident
	if err := db.WithContext(ctx).Unscoped().Where("id=? AND role='student'", user).First(&res).Error; err != nil {
		return models.Resident{}, newNotFoundDBError(err, "resident")
	}
	return res, nil
}

// GetResidentAtFacility is the caller's own row in core's users.
func (db *DB) GetResidentAtFacility(ctx context.Context, user, facility uint) (models.Resident, error) {
	var res models.Resident
	if err := db.WithContext(ctx).Where("id=? AND facility_id=?", user, facility).First(&res).Error; err != nil {
		return models.Resident{}, newNotFoundDBError(err, "resident")
	}
	return res, nil
}

// openSeatStatuses are the seat states that still hold platform access.
var openSeatStatuses = []string{"reserved", "active", "ending"}

// GetDepartedSeats lists the open seats of residents core has soft-deleted
// or moved to another facility, leaving out those whose last try to end
// access failed until their retry is due.
func (db *DB) GetDepartedSeats(ctx context.Context) ([]models.DepartedSeat, error) {
	var open []models.DepartedSeat
	err := db.WithContext(ctx).Table("lms_seat_assignments s").Select("a.provider_id,a.facility_id,s.user_id,u.deleted_at IS NOT NULL AS deleted").
		Joins("JOIN lms_allocations a ON a.id=s.allocation_id").
		Joins("JOIN users u ON u.id=s.user_id").
		Where("(u.deleted_at IS NOT NULL OR u.facility_id IS DISTINCT FROM a.facility_id) AND s.status IN ?", openSeatStatuses).
		Where("s.end_retry_at IS NULL OR s.end_retry_at <= now()").
		Order("s.id").Scan(&open).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "seats")
	}
	return open, nil
}

// DeleteDeletedResidentsAccounts removes the account links of residents core
// has soft-deleted once nothing is left to undo for them at the platform, and
// returns how many it removed.
func (db *DB) DeleteDeletedResidentsAccounts(ctx context.Context) (int64, error) {
	res := db.WithContext(ctx).Where("user_id IN (SELECT id FROM users WHERE deleted_at IS NOT NULL)").
		Where("NOT EXISTS (SELECT 1 FROM lms_seat_assignments s JOIN lms_allocations a ON a.id=s.allocation_id WHERE s.user_id=provider_user_mappings.user_id AND a.provider_id=provider_user_mappings.provider_platform_id AND s.status IN ?)", openSeatStatuses).
		Where("NOT EXISTS (SELECT 1 FROM lms_course_operations o WHERE o.user_id=provider_user_mappings.user_id AND o.provider_id=provider_user_mappings.provider_platform_id AND o.status IN ?)", []string{"pending", "running", "failed"}).
		Delete(&models.UserMapping{})
	if res.Error != nil {
		return 0, newDeleteDBError(res.Error, "account links")
	}
	return res.RowsAffected, nil
}
