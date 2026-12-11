package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// ObservedAwaitingSignIn is an assignment's observed state on a platform that
// creates the account and course at the resident's first sign-in
// (providers.SignInProvisioning). Until then the assignment has a placeholder
// enrollment ID and can be launched; afterwards the account is linked and
// treated like any other.
const ObservedAwaitingSignIn = "awaiting_sign_in"

// AwaitingEnrollmentID is the placeholder enrollment ID of a course awaiting
// the resident's first sign-in.
func AwaitingEnrollmentID(course string, user uint) string {
	return fmt.Sprintf("%s:awaiting-sign-in:%d", course, user)
}

// rekeyAwaiting gives the resident's placeholder assignments the enrollment
// IDs the platform uses for their account, which enrollmentID gives by
// course. A placeholder whose real enrollment is already recorded is merged
// into it.
func rekeyAwaiting(tx *gorm.DB, provider, user uint, enrollmentID func(course string) string) error {
	var rows []models.CourseAssignment
	if err := tx.Where("provider_id=? AND user_id=? AND enrollment_id LIKE ?", provider, user, "%:awaiting-sign-in:%").Find(&rows).Error; err != nil {
		return newGetRecordsDBError(err, "course assignments")
	}
	for _, a := range rows {
		if a.EnrollmentID != AwaitingEnrollmentID(a.CourseID, user) {
			continue
		}
		real := enrollmentID(a.CourseID)
		var existing models.CourseAssignment
		err := tx.Where("provider_id=? AND facility_id=? AND enrollment_id=?", provider, a.FacilityID, real).First(&existing).Error
		switch {
		case err == nil:
			if err := tx.Model(&existing).Updates(map[string]any{"desired": a.Desired, "observed": a.Observed, "updated_at": time.Now()}).Error; err != nil {
				return newUpdateDBError(err, "course assignment")
			}
			if err := tx.Delete(&a).Error; err != nil {
				return newDeleteDBError(err, "course assignment")
			}
		case errors.Is(err, gorm.ErrRecordNotFound):
			if err := tx.Model(&a).Updates(map[string]any{"enrollment_id": real, "updated_at": time.Now()}).Error; err != nil {
				return newUpdateDBError(err, "course assignment")
			}
		default:
			return newGetRecordsDBError(err, "course assignment")
		}
	}
	return nil
}

// RekeyAwaiting is rekeyAwaiting for a resident whose account is linked.
func (db *DB) RekeyAwaiting(ctx context.Context, provider, user uint, enrollmentID func(course string) string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return rekeyAwaiting(tx, provider, user, enrollmentID)
	})
}

// LinkSignedInAccount links m, the account the resident's first sign-in
// created, unless one is linked by now, rekeys their placeholder
// assignments to it, and returns the linked account.
func (db *DB) LinkSignedInAccount(ctx context.Context, f uint, m models.UserMapping, enrollmentID func(course string) string) (models.UserMapping, error) {
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, m.ProviderPlatformID, f); err != nil {
			return err
		}
		current, linked, err := accountFor(tx, m.ProviderPlatformID, m.UserID)
		if err != nil {
			return err
		}
		if linked {
			m = current
		} else if err := linkAccount(tx, &m); err != nil {
			return err
		}
		return rekeyAwaiting(tx, m.ProviderPlatformID, m.UserID, enrollmentID)
	})
	return m, err
}

// GetAwaitingSignInResidents lists the facility's residents with a course
// awaiting their first sign-in.
func (db *DB) GetAwaitingSignInResidents(ctx context.Context, provider, f uint) ([]uint, error) {
	var waiting []uint
	if err := db.WithContext(ctx).Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND observed=?", provider, f, ObservedAwaitingSignIn).Distinct().Pluck("user_id", &waiting).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return waiting, nil
}

// ConfirmSignInEnrollment records that the platform gave the resident the
// enrollment awaiting their first sign-in.
func (db *DB) ConfirmSignInEnrollment(ctx context.Context, provider, f, user uint, enrollmentID, course, observed string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		r := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=? AND enrollment_id=? AND observed=?", provider, f, user, enrollmentID, ObservedAwaitingSignIn).Updates(map[string]any{"observed": observed, "updated_at": time.Now()})
		if r.Error != nil {
			return newUpdateDBError(r.Error, "course assignment")
		}
		if r.RowsAffected == 0 {
			return nil
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: f, CourseID: course, UserID: user, ActorID: user, Action: "sign_in_verified"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		return nil
	})
}

// AccessScope is one platform at one institution.
type AccessScope struct {
	ProviderID uint
	FacilityID uint
}

// GetAwaitingSignInScopes lists the platforms and institutions with a
// wanted course awaiting a resident's first sign-in.
func (db *DB) GetAwaitingSignInScopes(ctx context.Context) ([]AccessScope, error) {
	var scopes []AccessScope
	if err := db.WithContext(ctx).Model(&models.CourseAssignment{}).Where("observed=? AND desired='active'", ObservedAwaitingSignIn).Distinct("provider_id", "facility_id").Scan(&scopes).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return scopes, nil
}
