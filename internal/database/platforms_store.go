package database

import (
	"context"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// The platforms read here keep their access keys as stored (encrypted); the
// handlers open them with APP_KEY.

func (db *DB) GetPlatforms(ctx context.Context) ([]models.Platform, error) {
	var list []models.Platform
	if err := db.WithContext(ctx).Find(&list).Error; err != nil {
		return nil, newGetRecordsDBError(err, "platforms")
	}
	return list, nil
}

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

// GetPlatformsPage returns one page of platforms, with their sign-on client
// IDs, and the total. signOnOnly keeps the platforms residents can get
// accounts on through sign-on; Kolibri creates its users itself.
func (db *DB) GetPlatformsPage(ctx context.Context, signOnOnly bool, offset, limit int) ([]models.Platform, int64, error) {
	tx := db.WithContext(ctx)
	q := tx.Model(&models.Platform{})
	if signOnOnly {
		q = q.Where("type <> ? AND EXISTS (SELECT 1 FROM oidc_clients c WHERE c.provider_platform_id = provider_platforms.id AND c.deleted_at IS NULL)", providerplatforms.Kolibri)
	}
	q = q.Session(&gorm.Session{})
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, newGetRecordsDBError(err, "platforms")
	}
	var list []models.Platform
	if err := q.Order(stateOrder).Order("id").Offset(offset).Limit(limit).Find(&list).Error; err != nil {
		return nil, 0, newGetRecordsDBError(err, "platforms")
	}
	if err := addOidcIDs(tx, list); err != nil {
		return nil, 0, err
	}
	return list, total, nil
}

// addOidcIDs sets each platform's OidcID from oidc_clients.
func addOidcIDs(tx *gorm.DB, list []models.Platform) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]uint, len(list))
	for i, p := range list {
		ids[i] = p.ID
	}
	var clients []models.OIDCClient
	if err := tx.Where("provider_platform_id IN ?", ids).Order("id").Find(&clients).Error; err != nil {
		return newGetRecordsDBError(err, "sign-on clients")
	}
	byPlatform := map[uint]uint{}
	for _, c := range clients {
		byPlatform[c.ProviderPlatformID] = c.ID
	}
	for i := range list {
		list[i].OidcID = byPlatform[list[i].ID]
	}
	return nil
}

func (db *DB) AddPlatformOidcIDs(ctx context.Context, list []models.Platform) error {
	return addOidcIDs(db.WithContext(ctx), list)
}

// refuseDuplicate refuses a platform at the same address and account as
// another one, which also stops a retried add from saving a second copy. It
// locks platform writes for the rest of tx, so two saves can't both pass.
func refuseDuplicate(tx *gorm.DB, self uint, baseURL, account string) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('provider-platforms-write',0))").Error; err != nil {
		return newGetRecordsDBError(err, "platforms")
	}
	var n int64
	err := tx.Model(&models.Platform{}).
		Where("id <> ? AND lower(rtrim(base_url,'/')) = lower(rtrim(?,'/')) AND coalesce(account_id,'') = ?", self, baseURL, account).
		Count(&n).Error
	if err != nil {
		return newGetRecordsDBError(err, "platforms")
	}
	if n > 0 {
		return newBadRequestDBError(ErrDuplicatePlatform, ErrDuplicatePlatform.Error())
	}
	return nil
}

func (db *DB) CreatePlatform(ctx context.Context, p *models.Platform) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := refuseDuplicate(tx, 0, p.BaseURL, p.AccountID); err != nil {
			return err
		}
		if err := tx.Create(p).Error; err != nil {
			return newCreateDBError(err, "platform")
		}
		return nil
	})
}

// UpdatePlatform writes changes to platform p. A new baseURL is checked
// against the other platforms first; empty leaves the address alone.
func (db *DB) UpdatePlatform(ctx context.Context, p models.Platform, baseURL string, changes map[string]any) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if baseURL != "" {
			if err := refuseDuplicate(tx, p.ID, baseURL, p.AccountID); err != nil {
				return err
			}
		}
		if err := tx.Model(&models.Platform{}).Where("id = ?", p.ID).Updates(changes).Error; err != nil {
			return newUpdateDBError(err, "platform")
		}
		return nil
	})
}

// DeletePlatform soft-deletes the platform (deleted_at), as Provider
// Platforms did, so the rows that refer to it keep their history.
func (db *DB) DeletePlatform(ctx context.Context, id uint) error {
	if err := db.WithContext(ctx).Delete(&models.Platform{}, id).Error; err != nil {
		return newDeleteDBError(err, "platform")
	}
	return nil
}

// SetPlatformAuthProvider records the platform's sign-on provider in the LMS
// (Canvas's authentication provider ID).
func (db *DB) SetPlatformAuthProvider(ctx context.Context, id uint, external string) error {
	err := db.WithContext(ctx).Model(&models.Platform{}).Where("id = ?", id).
		Updates(map[string]any{"external_auth_provider_id": external, "updated_at": time.Now()}).Error
	if err != nil {
		return newUpdateDBError(err, "platform")
	}
	return nil
}
