package platpro

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"unlocked-platform-provider/internal/providers"
)

// Some platforms create a student's account, and grant the course they
// launch, the first time the student signs in through UnlockEd (SAML
// just-in-time provisioning; providers.SignInProvisioning). Enrolling a
// resident who has no account there yet creates nothing at the platform. The
// assignment is recorded as awaiting sign-in under a placeholder enrollment
// ID, and the resident can launch it. After the first sign-in, the service
// finds the account the platform created, links it, gives the assignment its
// real enrollment ID and confirms the course from the platform. From then on
// the account is treated like any other: courses are added, removed and
// restored with ChangeEnrollmentState.

// observedAwaitingSignIn is an assignment's observed state until the
// resident's first sign-in creates their account and course at the platform.
const observedAwaitingSignIn = "awaiting_sign_in"

func signInProvisioning(c providers.Connector) (providers.SignInProvisioning, bool) {
	sp, ok := c.(providers.SignInProvisioning)
	return sp, ok
}

// awaitingEnrollmentID is the placeholder enrollment ID of a resident's
// assignment while their account doesn't exist.
func awaitingEnrollmentID(course string, user uint) string {
	return fmt.Sprintf("%s:awaiting-sign-in:%d", course, user)
}

// linkSignedIn returns the resident's account at p, first linking the one
// their sign-in created when none is linked yet. found is false when the
// resident hasn't signed in.
func (s *server) linkSignedIn(ctx context.Context, p platform, sp providers.SignInProvisioning, f, user uint) (userMapping, bool, error) {
	db := s.DB.WithContext(ctx)
	if m, found, e := accountFor(db, p.ID, user); e != nil || found {
		if found {
			e = db.Transaction(func(tx *gorm.DB) error { return rekeyAwaiting(tx, p.ID, sp, user, m.ExternalUserID) })
		}
		return m, found, e
	}
	var res resident
	if db.Where("id=? AND facility_id=?", user, f).First(&res).Error != nil || res.KratosID == nil || *res.KratosID == "" {
		return userMapping{}, false, nil
	}
	acct, found, e := sp.FindStudent(ctx, *res.KratosID)
	if e != nil {
		return userMapping{}, false, providerFailed(providers.OpListStudents, e, "The resident's platform account could not be looked up")
	}
	if !found || acct.ID == "" {
		return userMapping{}, false, nil
	}
	var m userMapping
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, p.ID, f); e != nil {
			return e
		}
		current, linked, e := accountFor(tx, p.ID, user)
		if e != nil {
			return e
		}
		if linked {
			m = current
		} else {
			login := acct.Username
			m = userMapping{ProviderPlatformID: p.ID, UserID: user, ExternalUserID: acct.ID, ExternalUsername: res.Username, ExternalLoginID: &login}
			if e := linkAccount(tx, &m); e != nil {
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
	var rows []courseAssignment
	if e := tx.Where("provider_id=? AND user_id=? AND enrollment_id LIKE ?", provider, user, "%:awaiting-sign-in:%").Find(&rows).Error; e != nil {
		return e
	}
	for _, a := range rows {
		if a.EnrollmentID != awaitingEnrollmentID(a.CourseID, user) {
			continue
		}
		real := sp.EnrollmentID(external, a.CourseID)
		var existing courseAssignment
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

// confirmSignIns checks the scope's assignments awaiting sign-in: residents
// who have signed in are linked, and their courses confirmed from the
// platform. Residents who haven't are left waiting.
func (s *server) confirmSignIns(ctx context.Context, p platform, c providers.Connector, f uint) error {
	sp, ok := signInProvisioning(c)
	if !ok {
		return nil
	}
	db := s.DB.WithContext(ctx)
	var waiting []uint
	if e := db.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND observed=?", p.ID, f, observedAwaitingSignIn).Distinct().Pluck("user_id", &waiting).Error; e != nil {
		return e
	}
	for _, user := range waiting {
		m, found, e := s.linkSignedIn(ctx, p, sp, f, user)
		if e != nil {
			return e
		}
		if !found {
			continue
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
				if e := lockScope(tx, p.ID, f); e != nil {
					return e
				}
				r := tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=? AND enrollment_id=? AND observed=?", p.ID, f, user, enrollment.ID, observedAwaitingSignIn).Updates(map[string]any{"observed": enrollment.State, "updated_at": time.Now()})
				if r.Error != nil || r.RowsAffected == 0 {
					return r.Error
				}
				return tx.Create(&courseEvent{ProviderID: p.ID, FacilityID: f, CourseID: enrollment.CourseID, UserID: user, ActorID: user, Action: "sign_in_verified"}).Error
			})
			if e != nil {
				return e
			}
		}
	}
	return nil
}

// sweepSignIns confirms sign-ins in every scope with assignments awaiting
// them.
func (s *server) sweepSignIns(ctx context.Context) {
	var scopes []struct {
		ProviderID uint
		FacilityID uint
	}
	if s.DB.WithContext(ctx).Model(&courseAssignment{}).Where("observed=? AND desired='active'", observedAwaitingSignIn).Distinct("provider_id", "facility_id").Scan(&scopes).Error != nil {
		return
	}
	for _, scope := range scopes {
		p, c, e := s.openPlatform(ctx, scope.ProviderID, providers.OpListCourses)
		if e == nil {
			e = s.confirmSignIns(ctx, p, c, scope.FacilityID)
		}
		if e != nil {
			slog.Warn("sign-in confirmation failed; will retry", "provider_id", scope.ProviderID, "facility_id", scope.FacilityID, "error", e)
		}
	}
}

// enrollAtPlatform gives resident user the course at the platform and
// returns the enrollment to record. On a sign-in provisioning platform a
// resident without an account is recorded as awaiting sign-in; one with an
// account is given the course through ChangeEnrollmentState. Elsewhere the
// connector creates the enrollment.
func enrollAtPlatform(ctx context.Context, tx *gorm.DB, p platform, conn providers.Connector, f, user uint, course string) (providers.Enrollment, error) {
	account, found, e := accountFor(tx, p.ID, user)
	if e != nil {
		return providers.Enrollment{}, e
	}
	if sp, ok := signInProvisioning(conn); ok {
		if !found {
			return providers.Enrollment{ID: awaitingEnrollmentID(course, user), CourseID: course, State: observedAwaitingSignIn}, nil
		}
		result, e := conn.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: account.ExternalUserID, CourseID: course, EnrollmentID: sp.EnrollmentID(account.ExternalUserID, course), State: "active"})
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
	role, e := residentPolicyRole(tx, p.ID, f)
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
func (s *server) enrollmentConnector(ctx context.Context, p platform) (providers.Connector, error) {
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
	if _, found, e := s.samlServiceProviderFor(ctx, p.ID); e != nil {
		return nil, e
	} else if !found {
		return nil, fail("Set up student sign-in for this platform in Platform Setup before enrolling residents")
	}
	return conn, nil
}
