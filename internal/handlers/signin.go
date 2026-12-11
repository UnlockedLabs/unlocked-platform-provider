package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// observedAwaitingSignIn is an assignment's observed state on a platform that
// creates the account and course at the resident's first sign-in
// (providers.SignInProvisioning). Until then the assignment has a placeholder
// enrollment ID and can be launched; afterwards the account is linked and
// treated like any other.
const observedAwaitingSignIn = "awaiting_sign_in"

func signInProvisioning(c providers.Connector) (providers.SignInProvisioning, bool) {
	sp, ok := c.(providers.SignInProvisioning)
	return sp, ok
}

func awaitingEnrollmentID(course string, user uint) string {
	return fmt.Sprintf("%s:awaiting-sign-in:%d", course, user)
}

// linkSignedIn returns the resident's account at p, first linking the one
// their sign-in created when none is linked yet. found is false when the
// resident hasn't signed in.
func (s *server) linkSignedIn(ctx context.Context, p models.Platform, sp providers.SignInProvisioning, f, user uint) (models.UserMapping, bool, error) {
	return s.linkSignedInResident(ctx, p, sp, f, user, func(tx *gorm.DB) *gorm.DB { return tx.Where("facility_id=?", f) })
}

// linkSignedInResident is linkSignedIn with the resident read through
// lookup, so ending access can find a resident who was deleted or moved.
func (s *server) linkSignedInResident(ctx context.Context, p models.Platform, sp providers.SignInProvisioning, f, user uint, lookup func(*gorm.DB) *gorm.DB) (models.UserMapping, bool, error) {
	db := s.DB.WithContext(ctx)
	if m, found, e := database.AccountFor(db, p.ID, user); e != nil || found {
		if found {
			e = db.Transaction(func(tx *gorm.DB) error { return rekeyAwaiting(tx, p.ID, sp, user, m.ExternalUserID) })
		}
		return m, found, e
	}
	var res models.Resident
	if lookup(db).Where("id=?", user).First(&res).Error != nil || res.KratosID == nil || *res.KratosID == "" {
		return models.UserMapping{}, false, nil
	}
	acct, found, e := sp.FindStudent(ctx, *res.KratosID)
	if e != nil {
		return models.UserMapping{}, false, providerFailed(providers.OpListStudents, e, "The resident's platform account could not be looked up")
	}
	if !found || acct.ID == "" {
		return models.UserMapping{}, false, nil
	}
	var m models.UserMapping
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := database.LockScope(tx, p.ID, f); e != nil {
			return e
		}
		current, linked, e := database.AccountFor(tx, p.ID, user)
		if e != nil {
			return e
		}
		if linked {
			m = current
		} else {
			login := acct.Username
			m = models.UserMapping{ProviderPlatformID: p.ID, UserID: user, ExternalUserID: acct.ID, ExternalUsername: res.Username, ExternalLoginID: &login}
			if e := database.LinkAccount(tx, &m); e != nil {
				return e
			}
		}
		return rekeyAwaiting(tx, p.ID, sp, user, m.ExternalUserID)
	})
	return m, e == nil, e
}

// rekeyAwaiting gives the resident's placeholder assignments the enrollment
// IDs the platform uses for their account. A placeholder whose real
// enrollment is already recorded is merged into it.
func rekeyAwaiting(tx *gorm.DB, provider uint, sp providers.SignInProvisioning, user uint, external string) error {
	var rows []models.CourseAssignment
	if e := tx.Where("provider_id=? AND user_id=? AND enrollment_id LIKE ?", provider, user, "%:awaiting-sign-in:%").Find(&rows).Error; e != nil {
		return e
	}
	for _, a := range rows {
		if a.EnrollmentID != awaitingEnrollmentID(a.CourseID, user) {
			continue
		}
		real := sp.EnrollmentID(external, a.CourseID)
		var existing models.CourseAssignment
		e := tx.Where("provider_id=? AND facility_id=? AND enrollment_id=?", provider, a.FacilityID, real).First(&existing).Error
		switch {
		case e == nil:
			if e := tx.Model(&existing).Updates(map[string]any{"desired": a.Desired, "observed": a.Observed, "updated_at": time.Now()}).Error; e != nil {
				return e
			}
			if e := tx.Delete(&a).Error; e != nil {
				return e
			}
		case errors.Is(e, gorm.ErrRecordNotFound):
			if e := tx.Model(&a).Updates(map[string]any{"enrollment_id": real, "updated_at": time.Now()}).Error; e != nil {
				return e
			}
		default:
			return e
		}
	}
	return nil
}

// confirmSignIns links the facility's residents awaiting a first sign-in who
// have since signed in, and records the courses the platform gave them. One
// resident's failure, such as two account links or a platform timeout, is
// logged and doesn't hold up the others; those residents are returned, since
// whether they've signed in is unknown until a retry succeeds.
func (s *server) confirmSignIns(ctx context.Context, p models.Platform, c providers.Connector, f uint) ([]uint, error) {
	sp, ok := signInProvisioning(c)
	if !ok {
		return nil, nil
	}
	var waiting []uint
	if e := s.DB.WithContext(ctx).Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND observed=?", p.ID, f, observedAwaitingSignIn).Distinct().Pluck("user_id", &waiting).Error; e != nil {
		return nil, e
	}
	var unchecked []uint
	for _, user := range waiting {
		if e := s.confirmSignIn(ctx, p, sp, f, user); e != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			slog.Warn("sign-in confirmation failed; will retry", "provider_id", p.ID, "facility_id", f, "user_id", user, "error", e)
			unchecked = append(unchecked, user)
		}
	}
	return unchecked, nil
}

// confirmSignIn does confirmSignIns' work for one resident.
func (s *server) confirmSignIn(ctx context.Context, p models.Platform, sp providers.SignInProvisioning, f, user uint) error {
	db := s.DB.WithContext(ctx)
	m, found, e := s.linkSignedIn(ctx, p, sp, f, user)
	if e != nil {
		return e
	}
	if !found {
		return nil
	}
	list, e := sp.StudentEnrollments(ctx, m.ExternalUserID)
	if e != nil {
		return providerFailed(providers.OpListEnrollments, e, "The resident's platform courses could not be read")
	}
	for _, enrollment := range list {
		if enrollment.State != "active" {
			continue
		}
		e := db.Transaction(func(tx *gorm.DB) error {
			if e := database.LockScope(tx, p.ID, f); e != nil {
				return e
			}
			r := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=? AND enrollment_id=? AND observed=?", p.ID, f, user, enrollment.ID, observedAwaitingSignIn).Updates(map[string]any{"observed": enrollment.State, "updated_at": time.Now()})
			if r.Error != nil || r.RowsAffected == 0 {
				return r.Error
			}
			return tx.Create(&models.CourseEvent{ProviderID: p.ID, FacilityID: f, CourseID: enrollment.CourseID, UserID: user, ActorID: user, Action: "sign_in_verified"}).Error
		})
		if e != nil {
			return e
		}
	}
	return nil
}

func (s *server) sweepSignIns(ctx context.Context) {
	var scopes []struct {
		ProviderID uint
		FacilityID uint
	}
	if s.DB.WithContext(ctx).Model(&models.CourseAssignment{}).Where("observed=? AND desired='active'", observedAwaitingSignIn).Distinct("provider_id", "facility_id").Scan(&scopes).Error != nil {
		return
	}
	for _, scope := range scopes {
		p, c, e := s.openPlatform(ctx, scope.ProviderID, providers.OpListCourses)
		if e == nil {
			_, e = s.confirmSignIns(ctx, p, c, scope.FacilityID)
		}
		if e != nil {
			slog.Warn("sign-in confirmation failed; will retry", "provider_id", scope.ProviderID, "facility_id", scope.FacilityID, "error", e)
		}
	}
}

// enrollAtPlatform returns the enrollment to record. On a sign-in
// provisioning platform a resident without an account is recorded as awaiting
// sign-in, and one with an account gets the course via ChangeEnrollmentState.
func enrollAtPlatform(ctx context.Context, tx *gorm.DB, p models.Platform, conn providers.Connector, f, user uint, course string) (providers.Enrollment, error) {
	account, found, e := database.AccountFor(tx, p.ID, user)
	if e != nil {
		return providers.Enrollment{}, e
	}
	if sp, ok := signInProvisioning(conn); ok {
		if !found {
			return providers.Enrollment{ID: awaitingEnrollmentID(course, user), CourseID: course, State: observedAwaitingSignIn}, nil
		}
		result, e := conn.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: account.ExternalUserID, CourseID: course, EnrollmentID: sp.EnrollmentID(account.ExternalUserID, course), State: "active"})
		if errors.Is(e, providers.ErrGrantedAtSignIn) {
			// The platform adds it at the resident's next sign-in, which
			// confirmSignIns then confirms.
			return providers.Enrollment{ID: sp.EnrollmentID(account.ExternalUserID, course), CourseID: course, State: observedAwaitingSignIn}, nil
		}
		if e != nil {
			return providers.Enrollment{}, providerFailed(providers.OpChangeEnrollmentState, e, "The platform could not give the resident this course")
		}
		if result.ID == "" || result.State != "active" {
			return providers.Enrollment{}, fail("The platform did not confirm the resident's access to this course")
		}
		return result, nil
	}
	if !found {
		return providers.Enrollment{}, fail("LMS account link changed; retry the enrollment")
	}
	role, e := database.ResidentPolicyRole(tx, p.ID, f)
	if e != nil {
		return providers.Enrollment{}, e
	}
	request := providers.EnrollmentRequest{StudentID: account.ExternalUserID, CourseID: course}
	if role != "" {
		request.Options = providers.ProviderOptions{RestrictionReferenceOption: role}
	}
	result, e := conn.CreateEnrollment(ctx, request)
	if e != nil {
		return providers.Enrollment{}, providerFailed(providers.OpCreateEnrollment, e, "The LMS enrollment could not be created")
	}
	if result.ID == "" || result.State != "active" {
		return providers.Enrollment{}, fail("The LMS did not confirm an active enrollment")
	}
	return result, nil
}

// enrollmentConnector opens p's connector for enrolling residents. A sign-in
// provisioning platform also needs its student sign-in configured, since
// that's how residents' accounts are created.
func (s *server) enrollmentConnector(ctx context.Context, p models.Platform) (providers.Connector, error) {
	conn, e := s.connector(p, providers.OpListCourses)
	if e != nil {
		return nil, e
	}
	if _, ok := signInProvisioning(conn); !ok {
		return conn, require(conn, providers.OpCreateEnrollment)
	}
	if e := require(conn, providers.OpChangeEnrollmentState); e != nil {
		return nil, e
	}
	if _, found, e := s.store.GetSAMLServiceProvider(ctx, p.ID); e != nil {
		return nil, e
	} else if !found {
		return nil, fail("Set up student sign-in for this platform in Platform Setup before enrolling residents")
	}
	return conn, nil
}
