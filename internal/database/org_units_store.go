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

// SaveFacilityOrgUnit refuses to move a facility whose residents already
// have course access or enrollment requests on the platform: accounts can't
// leave their unit (an Essential Education school can't be changed after an
// account is created).
func (db *DB) SaveFacilityOrgUnit(ctx context.Context, unit models.FacilityOrgUnit) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, unit.ProviderID, unit.FacilityID); err != nil {
			return err
		}
		var current models.FacilityOrgUnit
		err := tx.Where("provider_id=? AND facility_id=?", unit.ProviderID, unit.FacilityID).First(&current).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return newGetRecordsDBError(err, "school")
		}
		if err == nil && current.OrgUnitID != unit.OrgUnitID {
			var used int64
			if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=?", unit.ProviderID, unit.FacilityID).Count(&used).Error; err != nil {
				return newGetRecordsDBError(err, "course assignments")
			}
			if used == 0 {
				if err := tx.Model(&models.EnrollmentRequest{}).Where("provider_id=? AND facility_id=?", unit.ProviderID, unit.FacilityID).Count(&used).Error; err != nil {
					return newGetRecordsDBError(err, "enrollment requests")
				}
			}
			if used > 0 {
				return refuse("Residents at this facility already have access through school " + current.OrgUnitID + "; their accounts can't move to another school")
			}
		}
		err = tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"org_unit_id", "actor_id", "updated_at"}),
		}).Create(&unit).Error
		if err != nil {
			return newUpdateDBError(err, "school")
		}
		return nil
	})
}
