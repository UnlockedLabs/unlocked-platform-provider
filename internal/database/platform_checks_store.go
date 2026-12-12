package database

import (
	"context"
	"fmt"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// TryWithPlatformCheckLock runs fn holding a lock on the platform's
// connection test, so a second worker or the page's button doesn't call the
// platform twice at once. It refuses with ErrCheckRunning while another
// holds the lock.
func (db *DB) TryWithPlatformCheckLock(ctx context.Context, provider uint, fn func() error) error {
	return db.trySessionLock(ctx, fmt.Sprintf("lms-platform-check/%d", provider), ErrCheckRunning, fn)
}

// RequestPlatformCheck asks the worker to test the platform soon, such as
// after its settings are saved.
func (db *DB) RequestPlatformCheck(ctx context.Context, provider uint) error {
	err := db.WithContext(ctx).Exec(`INSERT INTO lms_platform_checks(provider_id,requested_at) VALUES (?,now())
		ON CONFLICT (provider_id) DO UPDATE SET requested_at=now()`, provider).Error
	if err != nil {
		return newUpdateDBError(err, "platform check")
	}
	return nil
}

// PlatformCheckDue reports whether the worker's test of a platform is still
// due when it starts, since another worker may have run it since it was
// listed: a "saved" test while a save is newer than the last test, a daily
// one while the last test is older than every.
func (db *DB) PlatformCheckDue(ctx context.Context, provider uint, trigger string, every time.Duration) (bool, error) {
	q := `SELECT NOT EXISTS (SELECT 1 FROM lms_platform_checks WHERE provider_id=? AND checked_at > ?)`
	args := []any{provider, time.Now().Add(-every)}
	if trigger == "saved" {
		q = `SELECT EXISTS (SELECT 1 FROM lms_platform_checks WHERE provider_id=? AND requested_at IS NOT NULL AND (checked_at IS NULL OR requested_at > checked_at))`
		args = args[:1]
	}
	var due bool
	if err := db.WithContext(ctx).Raw(q, args...).Scan(&due).Error; err != nil {
		return false, newGetRecordsDBError(err, "platform check")
	}
	return due, nil
}

// Now is the database's clock, which dates tests and the saves that request
// them alike.
func (db *DB) Now(ctx context.Context) (time.Time, error) {
	var now time.Time
	if err := db.WithContext(ctx).Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, newGetRecordsDBError(err, "clock")
	}
	return now, nil
}

// SavePlatformCheck saves a test's result, dated when it started. A request
// newer than that stays, so settings saved while it ran are tested too.
func (db *DB) SavePlatformCheck(ctx context.Context, provider uint, status, checks, trigger string, started time.Time) (models.PlatformCheck, error) {
	tx := db.WithContext(ctx)
	err := tx.Exec(`INSERT INTO lms_platform_checks(provider_id,status,checks,trigger,checked_at) VALUES (?,?,?::jsonb,?,?)
		ON CONFLICT (provider_id) DO UPDATE SET status=EXCLUDED.status, checks=EXCLUDED.checks, trigger=EXCLUDED.trigger, checked_at=EXCLUDED.checked_at,
		requested_at=CASE WHEN lms_platform_checks.requested_at > EXCLUDED.checked_at THEN lms_platform_checks.requested_at END`,
		provider, status, checks, trigger, started).Error
	if err != nil {
		return models.PlatformCheck{}, newUpdateDBError(err, "platform check")
	}
	var saved models.PlatformCheck
	if err := tx.Where("provider_id = ?", provider).Take(&saved).Error; err != nil {
		return models.PlatformCheck{}, newNotFoundDBError(err, "platform check")
	}
	return saved, nil
}

// GetPlatformCheck returns the platform's last test, empty when it has none.
func (db *DB) GetPlatformCheck(ctx context.Context, provider uint) (models.PlatformCheck, error) {
	var c models.PlatformCheck
	if err := db.WithContext(ctx).Where("provider_id = ?", provider).Limit(1).Find(&c).Error; err != nil {
		return models.PlatformCheck{}, newGetRecordsDBError(err, "platform check")
	}
	return c, nil
}

// GetRequestedPlatformChecks returns up to limit platforms whose settings
// were saved since their last test, longest waiting first.
func (db *DB) GetRequestedPlatformChecks(ctx context.Context, limit int) ([]uint, error) {
	var ids []uint
	err := db.WithContext(ctx).Model(&models.PlatformCheck{}).
		Where("requested_at IS NOT NULL AND (checked_at IS NULL OR requested_at > checked_at)").
		Order("requested_at").Limit(limit).Pluck("provider_id", &ids).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "platform checks")
	}
	return ids, nil
}

// GetPlatformsCheckedSince returns the platforms tested after since.
func (db *DB) GetPlatformsCheckedSince(ctx context.Context, since time.Time) ([]uint, error) {
	var ids []uint
	if err := db.WithContext(ctx).Model(&models.PlatformCheck{}).Where("checked_at > ?", since).Pluck("provider_id", &ids).Error; err != nil {
		return nil, newGetRecordsDBError(err, "platform checks")
	}
	return ids, nil
}

// ClearPlatformCheckRequest drops a request for a platform deleted since.
func (db *DB) ClearPlatformCheckRequest(ctx context.Context, provider uint) error {
	if err := db.WithContext(ctx).Model(&models.PlatformCheck{}).Where("provider_id = ?", provider).Update("requested_at", nil).Error; err != nil {
		return newUpdateDBError(err, "platform check")
	}
	return nil
}

// GetMappedOrgUnitIDs returns the org units the platform's facilities are
// mapped to, each once.
func (db *DB) GetMappedOrgUnitIDs(ctx context.Context, provider uint) ([]string, error) {
	var units []string
	err := db.WithContext(ctx).Model(&models.FacilityOrgUnit{}).Where("provider_id = ?", provider).
		Distinct().Order("org_unit_id").Pluck("org_unit_id", &units).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "facility schools")
	}
	return units, nil
}
