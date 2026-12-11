package database

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

func (db *DB) GetOIDCClients(ctx context.Context) ([]models.OIDCClient, error) {
	var clients []models.OIDCClient
	if err := db.WithContext(ctx).Order("id").Find(&clients).Error; err != nil {
		return nil, newGetRecordsDBError(err, "sign-on clients")
	}
	return clients, nil
}

func (db *DB) GetOIDCClientsForPlatform(ctx context.Context, provider uint) ([]models.OIDCClient, error) {
	var clients []models.OIDCClient
	if err := db.WithContext(ctx).Where("provider_platform_id = ?", provider).Order("id").Find(&clients).Error; err != nil {
		return nil, newGetRecordsDBError(err, "sign-on clients")
	}
	return clients, nil
}

func (db *DB) GetOIDCClientByID(ctx context.Context, id uint) (models.OIDCClient, error) {
	var c models.OIDCClient
	if err := db.WithContext(ctx).Where("id = ?", id).Take(&c).Error; err != nil {
		return models.OIDCClient{}, newNotFoundDBError(err, "sign-on client")
	}
	return c, nil
}

func (db *DB) UpdateOIDCClientRedirectURIs(ctx context.Context, id uint, redirects string) error {
	if err := db.WithContext(ctx).Model(&models.OIDCClient{}).Where("id = ?", id).Update("redirect_uris", redirects).Error; err != nil {
		return newUpdateDBError(err, "sign-on client")
	}
	return nil
}

// CreateOIDCClient records a platform's new sign-on client and its sign-on
// provider in the LMS (empty when none was registered).
func (db *DB) CreateOIDCClient(ctx context.Context, c *models.OIDCClient, external string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(c).Error; err != nil {
			return newCreateDBError(err, "sign-on client")
		}
		err := tx.Model(&models.Platform{}).Where("id = ?", c.ProviderPlatformID).
			Updates(map[string]any{"external_auth_provider_id": external, "updated_at": time.Now()}).Error
		if err != nil {
			return newUpdateDBError(err, "platform")
		}
		return nil
	})
}
