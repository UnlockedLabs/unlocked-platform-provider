package models

import "time"

// PlatformCheck is a platform's last connection test. Checks is the JSON list
// of providers.SetupCheck results. A RequestedAt after CheckedAt means the
// worker is due to run it again.
type PlatformCheck struct {
	ProviderID  uint       `json:"provider_id" gorm:"primaryKey"`
	Status      string     `json:"status"`
	Checks      string     `json:"-"`
	Trigger     string     `json:"trigger"`
	CheckedAt   *time.Time `json:"checked_at"`
	RequestedAt *time.Time `json:"requested_at"`
}

func (PlatformCheck) TableName() string { return "lms_platform_checks" }
