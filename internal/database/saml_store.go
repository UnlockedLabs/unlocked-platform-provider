package database

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// GetActiveSAMLSigningKey is the deployment's SAML signing key, and false
// when none is stored yet.
func (db *DB) GetActiveSAMLSigningKey(ctx context.Context) (models.SAMLSigningKey, bool, error) {
	var rows []models.SAMLSigningKey
	if err := db.WithContext(ctx).Where("active").Limit(1).Find(&rows).Error; err != nil {
		return models.SAMLSigningKey{}, false, newGetRecordsDBError(err, "SAML signing key")
	}
	if len(rows) == 0 {
		return models.SAMLSigningKey{}, false, nil
	}
	return rows[0], true, nil
}

// CreateSAMLSigningKey stores row as the active key unless another instance
// stored one first; its key is then the one used, and row is discarded.
func (db *DB) CreateSAMLSigningKey(ctx context.Context, row *models.SAMLSigningKey) error {
	err := db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:     []clause.Column{{Name: "active"}},
		TargetWhere: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "active"}}},
		DoNothing:   true,
	}).Omit("ID", "CreatedAt").Create(row).Error
	if err != nil {
		return newCreateDBError(err, "SAML signing key")
	}
	return nil
}

// ConsumeSAMLRequest records an answered sign-in request in
// lms_saml_request_replays, so every serve instance refuses a repeat. It
// returns false when key was already recorded.
func (db *DB) ConsumeSAMLRequest(ctx context.Context, key string, expiresAt time.Time) (bool, error) {
	consumed := false
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DELETE FROM lms_saml_request_replays WHERE expires_at < now()").Error; err != nil {
			return newDeleteDBError(err, "SAML request replays")
		}
		res := tx.Exec("INSERT INTO lms_saml_request_replays(key, expires_at) VALUES (?, ?) ON CONFLICT (key) DO NOTHING", key, expiresAt)
		if res.Error != nil {
			return newCreateDBError(res.Error, "SAML request replay")
		}
		consumed = res.RowsAffected > 0
		return nil
	})
	return consumed, err
}

func (db *DB) getSAMLServiceProvider(ctx context.Context, column string, value any) (models.SAMLServiceProvider, bool, error) {
	var sp models.SAMLServiceProvider
	err := db.WithContext(ctx).Where(column+"=?", value).First(&sp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return sp, false, nil
	}
	if err != nil {
		return sp, false, newGetRecordsDBError(err, "SAML settings")
	}
	return sp, true, nil
}

// GetSAMLServiceProvider is the platform's SAML settings, and false when it
// has none.
func (db *DB) GetSAMLServiceProvider(ctx context.Context, provider uint) (models.SAMLServiceProvider, bool, error) {
	return db.getSAMLServiceProvider(ctx, "provider_id", provider)
}

func (db *DB) GetSAMLServiceProviderByEntityID(ctx context.Context, entityID string) (models.SAMLServiceProvider, bool, error) {
	return db.getSAMLServiceProvider(ctx, "entity_id", entityID)
}

func (db *DB) SaveSAMLServiceProvider(ctx context.Context, sp *models.SAMLServiceProvider) error {
	if err := db.WithContext(ctx).Save(sp).Error; err != nil {
		if strings.Contains(err.Error(), "lms_saml_service_providers_entity_id_key") {
			return newBadRequestDBError(ErrSAMLEntityIDTaken, ErrSAMLEntityIDTaken.Error())
		}
		return newUpdateDBError(err, "SAML settings")
	}
	return nil
}

// SaveSAMLRegistration saves the SAML settings a platform answered when
// UnlockEd registered with it, and the platform's reference to that
// registration, together.
func (db *DB) SaveSAMLRegistration(ctx context.Context, sp *models.SAMLServiceProvider, external string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(sp).Error; err != nil {
			if strings.Contains(err.Error(), "lms_saml_service_providers_entity_id_key") {
				return newBadRequestDBError(ErrSAMLEntityIDTaken, ErrSAMLEntityIDTaken.Error())
			}
			return newUpdateDBError(err, "SAML settings")
		}
		if err := tx.Model(&models.Platform{}).Where("id = ?", sp.ProviderID).
			Updates(map[string]any{"external_auth_provider_id": external, "updated_at": time.Now()}).Error; err != nil {
			return newUpdateDBError(err, "platform")
		}
		return nil
	})
}

func (db *DB) GetSAMLServiceProviders(ctx context.Context) ([]models.SAMLServiceProvider, error) {
	var rows []models.SAMLServiceProvider
	if err := db.WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "SAML settings")
	}
	return rows, nil
}

// GetSAMLServiceProvidersDue lists the platforms with a metadata URL not
// tried since before.
func (db *DB) GetSAMLServiceProvidersDue(ctx context.Context, before time.Time) ([]models.SAMLServiceProvider, error) {
	var due []models.SAMLServiceProvider
	if err := db.WithContext(ctx).Where("metadata_url <> '' AND (metadata_tried_at IS NULL OR metadata_tried_at < ?)", before).Find(&due).Error; err != nil {
		return nil, newGetRecordsDBError(err, "SAML settings")
	}
	return due, nil
}

// UpdateSAMLServiceProviderMetadata saves what a metadata read found, unless
// the platform's metadata URL has changed since.
func (db *DB) UpdateSAMLServiceProviderMetadata(ctx context.Context, sp models.SAMLServiceProvider, updates map[string]any) error {
	err := db.WithContext(ctx).Model(&models.SAMLServiceProvider{}).Where("provider_id=? AND metadata_url=?", sp.ProviderID, sp.MetadataURL).Updates(updates).Error
	if err != nil {
		return newUpdateDBError(err, "SAML settings")
	}
	return nil
}

func (db *DB) SaveSAMLLaunchChoice(ctx context.Context, choice *models.SAMLLaunchChoice) error {
	if err := db.WithContext(ctx).Save(choice).Error; err != nil {
		return newUpdateDBError(err, "launch choice")
	}
	return nil
}

// GetSAMLLaunchChoice is the course the resident last chose on the
// platform, and false when there is none.
func (db *DB) GetSAMLLaunchChoice(ctx context.Context, provider, user uint) (models.SAMLLaunchChoice, bool, error) {
	var choice models.SAMLLaunchChoice
	res := db.WithContext(ctx).Where("provider_id=? AND user_id=?", provider, user).Limit(1).Find(&choice)
	if res.Error != nil {
		return choice, false, newGetRecordsDBError(res.Error, "launch choice")
	}
	return choice, res.RowsAffected > 0, nil
}

// DeleteSAMLLaunchChoice forgets choice, unless the resident has chosen
// again since.
func (db *DB) DeleteSAMLLaunchChoice(ctx context.Context, choice models.SAMLLaunchChoice) error {
	err := db.WithContext(ctx).Where("provider_id=? AND user_id=? AND course_id=? AND created_at=?", choice.ProviderID, choice.UserID, choice.CourseID, choice.CreatedAt).Delete(&models.SAMLLaunchChoice{}).Error
	if err != nil {
		return newDeleteDBError(err, "launch choice")
	}
	return nil
}
