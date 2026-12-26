package database

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// The platforms read here keep their access keys as stored (encrypted); the
// handlers open them with APP_KEY.

func (db *DB) GetPlatformsByState(ctx context.Context, state string) ([]models.Platform, error) {
	var list []models.Platform
	if err := db.WithContext(ctx).Where("state = ?", state).Find(&list).Error; err != nil {
		return nil, newGetRecordsDBError(err, "platforms")
	}
	return list, nil
}

// GetPlatformByID returns the platform, and false when there is none (or it
// was deleted).
func (db *DB) GetPlatformByID(ctx context.Context, id uint) (models.Platform, bool, error) {
	var list []models.Platform
	if err := db.WithContext(ctx).Where("id = ?", id).Find(&list).Error; err != nil {
		return models.Platform{}, false, newGetRecordsDBError(err, "platform")
	}
	if len(list) == 0 {
		return models.Platform{}, false, nil
	}
	return list[0], true, nil
}

// stateOrder lists enabled platforms first and archived ones last, as
// Provider Platforms' list did.
const stateOrder = "CASE state WHEN 'enabled' THEN 0 WHEN 'archived' THEN 2 ELSE 1 END"

// GetPlatformsPage returns one page of platforms and the total.
func (db *DB) GetPlatformsPage(ctx context.Context, offset, limit int) ([]models.Platform, int64, error) {
	q := db.WithContext(ctx).Model(&models.Platform{}).Session(&gorm.Session{})
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, newGetRecordsDBError(err, "platforms")
	}
	var list []models.Platform
	if err := q.Order(stateOrder).Order("id").Offset(offset).Limit(limit).Find(&list).Error; err != nil {
		return nil, 0, newGetRecordsDBError(err, "platforms")
	}
	return list, total, nil
}

// InPlatforms runs fn in one transaction holding the lock every platform
// add and edit takes, so two can't both find an address free.
func (db *DB) InPlatforms(ctx context.Context, fn func(q *Queries) error) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('provider-platforms-write',0))").Error; err != nil {
			return newGetRecordsDBError(err, "platforms")
		}
		return fn(&Queries{tx: tx})
	})
}

// CountPlatformsAt counts the platforms other than self at the address,
// ignoring case and a trailing slash, with the account.
func (q *Queries) CountPlatformsAt(self uint, baseURL, account string) (int64, error) {
	var n int64
	err := q.tx.Model(&models.Platform{}).
		Where("id <> ? AND lower(rtrim(base_url,'/')) = lower(rtrim(?,'/')) AND coalesce(account_id,'') = ?", self, baseURL, account).
		Count(&n).Error
	if err != nil {
		return 0, newGetRecordsDBError(err, "platforms")
	}
	return n, nil
}

func (q *Queries) CreatePlatform(p *models.Platform) error {
	if err := q.tx.Create(p).Error; err != nil {
		return newCreateDBError(err, "platform")
	}
	return nil
}

// UpdatePlatform saves changes to platform id. With clearSignIn its resident
// sign-in settings go too: its SAML settings and the sign-on provider
// recorded on the platform.
func (q *Queries) UpdatePlatform(id uint, changes map[string]any, clearSignIn bool) error {
	if clearSignIn {
		if err := q.tx.Where("provider_id = ?", id).Delete(&models.SAMLServiceProvider{}).Error; err != nil {
			return newDeleteDBError(err, "SAML settings")
		}
		changes["external_auth_provider_id"] = ""
	}
	if err := q.tx.Model(&models.Platform{}).Where("id = ?", id).Updates(changes).Error; err != nil {
		return newUpdateDBError(err, "platform")
	}
	return nil
}

// DeletePlatform soft-deletes the platform (deleted_at), as Provider
// Platforms did, so the rows that refer to it keep their history. Its SAML
// settings go with it, so the same platform can be added and set up again.
func (db *DB) DeletePlatform(ctx context.Context, id uint) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("provider_id = ?", id).Delete(&models.SAMLServiceProvider{}).Error; err != nil {
			return newDeleteDBError(err, "SAML settings")
		}
		if err := tx.Delete(&models.Platform{}, id).Error; err != nil {
			return newDeleteDBError(err, "platform")
		}
		return nil
	})
}

// SetPlatformAuthProvider records the platform's sign-on provider on the platform
// (Canvas's authentication provider ID).
func (db *DB) SetPlatformAuthProvider(ctx context.Context, id uint, external string) error {
	err := db.WithContext(ctx).Model(&models.Platform{}).Where("id = ?", id).
		Updates(map[string]any{"external_auth_provider_id": external, "updated_at": time.Now()}).Error
	if err != nil {
		return newUpdateDBError(err, "platform")
	}
	return nil
}
