package database

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// GetFacilityOrgUnit is the facility's organizational unit at the platform,
// and false when none is chosen.
func (db *DB) GetFacilityOrgUnit(ctx context.Context, provider, facility uint) (models.FacilityOrgUnit, bool, error) {
	var unit models.FacilityOrgUnit
	err := db.WithContext(ctx).Where("provider_id=? AND facility_id=?", provider, facility).First(&unit).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return unit, false, nil
	}
	if err != nil {
		return unit, false, newGetRecordsDBError(err, "school")
	}
	return unit, true, nil
}

// GetFacilityOrgUnits lists the platform's facility mappings: every
// facility's, or only facility's when it isn't nil.
func (db *DB) GetFacilityOrgUnits(ctx context.Context, provider uint, facility *uint) ([]models.FacilityOrgUnit, error) {
	q := db.WithContext(ctx).Where("provider_id=?", provider)
	if facility != nil {
		q = q.Where("facility_id=?", *facility)
	}
	rows := []models.FacilityOrgUnit{}
	if err := q.Order("facility_id").Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "schools")
	}
	return rows, nil
}

// FacilityOrgUnit is the facility's school at the platform, if one is saved.
func (q *Queries) FacilityOrgUnit(provider, facility uint) (models.FacilityOrgUnit, bool, error) {
	var unit models.FacilityOrgUnit
	found, err := first(q.tx.Where("provider_id=? AND facility_id=?", provider, facility), &unit, "school")
	return unit, found, err
}

// CountEnrollmentRequests counts the facility's enrollment requests on the
// platform.
func (q *Queries) CountEnrollmentRequests(provider, facility uint) (int64, error) {
	var n int64
	if err := q.tx.Model(&models.EnrollmentRequest{}).Where("provider_id=? AND facility_id=?", provider, facility).Count(&n).Error; err != nil {
		return 0, newGetRecordsDBError(err, "enrollment requests")
	}
	return n, nil
}

// SaveFacilityOrgUnit saves the facility's school, replacing the one saved.
func (q *Queries) SaveFacilityOrgUnit(unit models.FacilityOrgUnit) error {
	err := q.tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"org_unit_id", "actor_id", "updated_at"}),
	}).Create(&unit).Error
	if err != nil {
		return newUpdateDBError(err, "school")
	}
	return nil
}
