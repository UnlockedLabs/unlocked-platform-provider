package models

import "time"

type SAMLServiceProvider struct {
	ProviderID          uint       `json:"provider_id" gorm:"primaryKey"`
	EntityID            string     `json:"entity_id"`
	ACSURL              string     `json:"acs_url" gorm:"column:acs_url"`
	MetadataURL         string     `json:"metadata_url"`
	SigningCertificates string     `json:"-"`
	MetadataReadAt      *time.Time `json:"metadata_read_at"`
	MetadataTriedAt     *time.Time `json:"-"`
	ActorID             uint       `json:"-"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

func (SAMLServiceProvider) TableName() string { return "platform_saml_service_providers" }

type SAMLSigningKey struct {
	ID               int64
	Certificate      []byte
	SealedPrivateKey []byte
	NotAfter         time.Time
	Active           bool
}

func (SAMLSigningKey) TableName() string { return "platform_saml_signing_keys" }

type SAMLLaunchChoice struct {
	ProviderID uint `gorm:"primaryKey"`
	UserID     uint `gorm:"primaryKey"`
	CourseID   string
	CreatedAt  time.Time
}

func (SAMLLaunchChoice) TableName() string { return "platform_saml_launches" }
