package models

import "time"

type SignInRotation struct {
	ProviderID uint   `gorm:"primaryKey"`
	StudentID  string `gorm:"primaryKey"`
	DueAt      time.Time
}

func (SignInRotation) TableName() string { return "lms_sign_in_rotations" }
