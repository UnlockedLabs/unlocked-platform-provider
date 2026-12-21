package database

import (
	"context"
	"errors"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// GetActiveResident is an active resident at the facility.
func (db *DB) GetActiveResident(ctx context.Context, user, facility uint) (models.Resident, error) {
	var res models.Resident
	if err := activeResident(db.WithContext(ctx), user, facility).First(&res).Error; err != nil {
		return res, newNotFoundDBError(err, "active resident")
	}
	return res, nil
}

func activeResident(tx *gorm.DB, user, facility uint) *gorm.DB {
	return tx.Where("id=? AND facility_id=? AND role=? AND deactivated_at IS NULL", user, facility, users.Student)
}

// CreateEnrollmentRequest records the request before any platform change,
// or returns the one already recorded for the resident and course, which a
// retry reuses.
func (db *DB) CreateEnrollmentRequest(ctx context.Context, in models.EnrollmentRequest) (models.EnrollmentRequest, error) {
	tx := db.WithContext(ctx)
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&in).Error; err != nil {
		return in, newCreateDBError(err, "enrollment request")
	}
	var req models.EnrollmentRequest
	if err := tx.Where("provider_id=? AND facility_id=? AND user_id=? AND course_id=?", in.ProviderID, in.FacilityID, in.UserID, in.CourseID).First(&req).Error; err != nil {
		// It was just saved, and requests aren't deleted.
		return req, internalDBError(err, "enrollment request")
	}
	return req, nil
}

// HasEndedAssignment reports whether the resident has an earlier assignment
// to the course that's no longer wanted: their access ended or the course
// was withdrawn.
func (db *DB) HasEndedAssignment(ctx context.Context, provider, facility, user uint, course string) (bool, error) {
	var ended int64
	if err := db.WithContext(ctx).Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired<>'active'", provider, facility, course, user).Count(&ended).Error; err != nil {
		return false, newGetRecordsDBError(err, "course assignments")
	}
	return ended > 0, nil
}

// FailEnrollmentRequest records the request's failure. A request that
// succeeded before keeps its success unless overSucceeded is set.
func (db *DB) FailEnrollmentRequest(ctx context.Context, id uint, msg string, overSucceeded bool) error {
	q := db.WithContext(ctx).Model(&models.EnrollmentRequest{}).Where("id=?", id)
	if !overSucceeded {
		q = q.Where("status <> ?", "succeeded")
	}
	if err := q.Updates(map[string]any{"status": "failed", "message": msg, "updated_at": time.Now()}).Error; err != nil {
		return newUpdateDBError(err, "enrollment request")
	}
	return nil
}

// LinkCreatedAccount records the account just created at the platform for
// a resident who had none. The caller holds the resident's lock, so no other
// enrollment created one meanwhile; one linked some other way since is kept,
// and m set to it.
func (db *DB) LinkCreatedAccount(ctx context.Context, f uint, m *models.UserMapping) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, m.ProviderPlatformID, f); err != nil {
			return err
		}
		current, found, err := accountFor(tx, m.ProviderPlatformID, m.UserID)
		if err != nil {
			return err
		}
		if found {
			if current.ExternalUserID != m.ExternalUserID {
				return newBadRequestDBError(ErrAccountLinkConflict, ErrAccountLinkConflict.Error())
			}
			*m = current
			return nil
		}
		return linkAccount(tx, m)
	})
}

// FindResident returns the resident where scope looks, whatever their role,
// and false when there is none.
func (db *DB) FindResident(ctx context.Context, user, f uint, scope ResidentScope) (models.Resident, bool, error) {
	var res models.Resident
	err := residentIn(db.WithContext(ctx), f, scope).Where("id=?", user).First(&res).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return res, false, nil
	}
	if err != nil {
		return res, false, newGetRecordsDBError(err, "resident")
	}
	return res, true, nil
}
