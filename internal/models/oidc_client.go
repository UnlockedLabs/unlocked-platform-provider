package models

import (
	"time"

	"gorm.io/gorm"
)

// OIDCClient is a row of oidc_clients, with Provider Platforms' columns.
type OIDCClient struct {
	ID                 uint           `gorm:"primaryKey" json:"id"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	DeletedAt          gorm.DeletedAt `json:"-"`
	ProviderPlatformID uint           `gorm:"column:provider_platform_id" json:"provider_platform_id"`
	ClientID           string         `gorm:"column:client_id" json:"client_id"`
	ClientName         string         `gorm:"column:client_name" json:"client_name"`
	ClientSecret       string         `gorm:"column:client_secret" json:"client_secret"`
	RedirectURIs       string         `gorm:"column:redirect_uris" json:"redirect_uris"`
	Scopes             string         `gorm:"column:scopes" json:"scope"`
	CreateUserID       *uint          `json:"create_user_id"`
	UpdateUserID       *uint          `json:"update_user_id"`
}

func (OIDCClient) TableName() string { return "oidc_clients" }
