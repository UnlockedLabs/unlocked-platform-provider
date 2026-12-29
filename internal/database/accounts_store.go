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
// Every course-access change takes it, and every platform change is recorded as a
// durable operation before it is attempted.
func lockScope(tx *gorm.DB, provider, facility uint) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", fmt.Sprintf("platform-access/%d/%d", provider, facility)).Error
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

// AccountLinks are the resident's links at the platform, oldest first, with
// the account IDs as the platform compares them.
func (q *Queries) AccountLinks(provider, user uint) ([]models.UserMapping, error) {
	key, _, err := linkKey(q.tx, provider)
	if err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	var rows []models.UserMapping
	if err := q.tx.Where("provider_platform_id=? AND user_id=?", provider, user).Order("id").Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	for i := range rows {
		rows[i].ExternalUserID = key(rows[i].ExternalUserID)
	}
	return rows, nil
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

// CreateLink records the account link m.
func (q *Queries) CreateLink(m *models.UserMapping) error {
	if err := q.tx.Create(m).Error; err != nil {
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
	err := db.WithContext(ctx).Table("platform_seat_assignments s").Select("a.provider_id,a.facility_id,s.user_id,u.deleted_at IS NOT NULL AS deleted").
		Joins("JOIN platform_allocations a ON a.id=s.allocation_id").
		Joins("JOIN users u ON u.id=s.user_id").
		Where("(u.deleted_at IS NOT NULL OR u.facility_id IS DISTINCT FROM a.facility_id) AND s.status IN ?", openSeatStatuses).
		Where("s.end_retry_at IS NULL OR s.end_retry_at <= now()").
		Order("s.id").Scan(&open).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "seats")
	}
	return open, nil
}

// DeletedResidentsLinks are the account links of residents core has
// soft-deleted.
func (q *Queries) DeletedResidentsLinks() ([]models.UserMapping, error) {
	var rows []models.UserMapping
	if err := q.tx.Where("user_id IN (SELECT id FROM users WHERE deleted_at IS NOT NULL)").Order("id").Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	return rows, nil
}

// CountOpenSeats counts the resident's seats on the platform that still
// hold access, at any facility.
func (q *Queries) CountOpenSeats(provider, user uint) (int64, error) {
	var n int64
	err := q.tx.Table("platform_seat_assignments s").Joins("JOIN platform_allocations a ON a.id=s.allocation_id").
		Where("s.user_id=? AND a.provider_id=? AND s.status IN ?", user, provider, openSeatStatuses).Count(&n).Error
	if err != nil {
		return 0, newGetRecordsDBError(err, "seats")
	}
	return n, nil
}

// CountUnfinishedOperations counts the resident's course operations on the
// platform, at any facility, still pending, running or failed.
func (q *Queries) CountUnfinishedOperations(provider, user uint) (int64, error) {
	var n int64
	err := q.tx.Model(&models.CourseOperation{}).Where("user_id=? AND provider_id=? AND status IN ?", user, provider, []string{"pending", "running", "failed"}).Count(&n).Error
	if err != nil {
		return 0, newGetRecordsDBError(err, "course operations")
	}
	return n, nil
}

// ResidentWorkFacilities lists the facilities where the resident has course
// assignments, seats or course operations on the platform.
func (q *Queries) ResidentWorkFacilities(provider, user uint) ([]uint, error) {
	var ids []uint
	err := q.tx.Raw(`SELECT facility_id FROM platform_course_assignments WHERE provider_id=? AND user_id=?
		UNION SELECT a.facility_id FROM platform_seat_assignments s JOIN platform_allocations a ON a.id=s.allocation_id WHERE a.provider_id=? AND s.user_id=?
		UNION SELECT facility_id FROM platform_course_operations WHERE provider_id=? AND user_id=?
		ORDER BY 1`, provider, user, provider, user, provider, user).Scan(&ids).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "resident's facilities")
	}
	return ids, nil
}

// DeleteLink removes the account link id.
func (q *Queries) DeleteLink(id uint) error {
	if err := q.tx.Delete(&models.UserMapping{}, id).Error; err != nil {
		return newDeleteDBError(err, "account link")
	}
	return nil
}
