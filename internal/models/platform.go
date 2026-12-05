package models

import (
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"
)

// Platform is a row of provider_platforms, with Provider Platforms' columns.
// AccessKey holds the decrypted key once loaded through loadPlatforms; it is
// never logged or returned to a caller, and a loaded platform is never saved
// back whole, so the decrypted key can't reach the table.
type Platform struct {
	ID                     uint                           `gorm:"primaryKey" json:"id"`
	CreatedAt              time.Time                      `json:"created_at"`
	UpdatedAt              time.Time                      `json:"updated_at"`
	DeletedAt              gorm.DeletedAt                 `json:"-"`
	Type                   providerplatforms.ProviderType `gorm:"column:type" json:"type"`
	Name                   string                         `gorm:"column:name" json:"name"`
	AccountID              string                         `gorm:"column:account_id" json:"account_id"`
	AccessKey              string                         `gorm:"column:access_key" json:"-"`
	BaseURL                string                         `gorm:"column:base_url" json:"base_url"`
	State                  string                         `gorm:"column:state" json:"state"`
	ExternalAuthProviderID string                         `gorm:"column:external_auth_provider_id" json:"external_auth_provider_id"`
	CreateUserID           *uint                          `json:"create_user_id"`
	UpdateUserID           *uint                          `json:"update_user_id"`
	// OidcID is the platform's sign-on client in oidc_clients, 0 when none.
	OidcID uint `gorm:"-" json:"oidc_id"`
}

func (Platform) TableName() string { return "provider_platforms" }
