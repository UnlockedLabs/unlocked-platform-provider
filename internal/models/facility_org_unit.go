package models

import "time"

// FacilityOrgUnit is the organizational unit in a platform (an Essential
// Education school, ...) that a facility's residents belong to.
type FacilityOrgUnit struct {
	ProviderID uint      `json:"provider_id" gorm:"primaryKey"`
	FacilityID uint      `json:"facility_id" gorm:"primaryKey"`
	OrgUnitID  string    `json:"org_unit_id"`
	ActorID    uint      `json:"-"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (FacilityOrgUnit) TableName() string { return "platform_facility_org_units" }
