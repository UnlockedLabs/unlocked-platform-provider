package handlers

import (
	"context"
	"errors"
	"log/slog"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const observedAwaitingSignIn = database.ObservedAwaitingSignIn

func signInProvisioning(c providers.Connector) (providers.SignInProvisioning, bool) {
	sp, ok := c.(providers.SignInProvisioning)
	return sp, ok
}

func awaitingEnrollmentID(course string, user uint) string {
	return database.AwaitingEnrollmentID(course, user)
}

// linkSignedIn returns the resident's account at p, first linking the one
// their sign-in created when none is linked yet. found is false when the
// resident hasn't signed in.
func (s *server) linkSignedIn(ctx context.Context, p models.Platform, sp providers.SignInProvisioning, f, user uint) (models.UserMapping, bool, error) {
	return s.linkSignedInResident(ctx, p, sp, f, user, endByAdmin)
}

// linkSignedInResident is linkSignedIn with the resident read as ending
// their access for why reads them, so it can find one who was deleted or
// moved. The platform is read before the link is recorded.
func (s *server) linkSignedInResident(ctx context.Context, p models.Platform, sp providers.SignInProvisioning, f, user uint, why endReason) (models.UserMapping, bool, error) {
	enrollmentID := func(external string) func(string) string {
		return func(course string) string { return sp.EnrollmentID(external, course) }
	}
	if m, found, e := s.store.GetResidentAccount(ctx, p.ID, user); e != nil || found {
		if found {
			e = s.store.RekeyAwaiting(ctx, p.ID, user, enrollmentID(m.ExternalUserID))
		}
		return m, found, e
	}
	res, found, e := s.store.FindResident(ctx, user, f, why)
	if e != nil {
		return models.UserMapping{}, false, e
	}
	if !found || res.KratosID == nil || *res.KratosID == "" {
		return models.UserMapping{}, false, nil
	}
	acct, found, e := sp.FindStudent(ctx, *res.KratosID)
	if e != nil {
		return models.UserMapping{}, false, providerFailed(providers.OpListStudents, e, "The resident's platform account could not be looked up")
	}
	if !found || acct.ID == "" {
		return models.UserMapping{}, false, nil
	}
	login := acct.Username
	m := models.UserMapping{ProviderPlatformID: p.ID, UserID: user, ExternalUserID: acct.ID, ExternalUsername: res.Username, ExternalLoginID: &login}
	m, e = s.store.LinkSignedInAccount(ctx, f, m, enrollmentID(acct.ID))
	return m, e == nil, e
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
	waiting, e := s.store.GetAwaitingSignInResidents(ctx, p.ID, f)
	if e != nil {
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
		if e := s.store.ConfirmSignInEnrollment(ctx, p.ID, f, user, enrollment.ID, enrollment.CourseID, enrollment.State); e != nil {
			return e
		}
	}
	return nil
}

func (s *server) sweepSignIns(ctx context.Context) {
	scopes, e := s.store.GetAwaitingSignInScopes(ctx)
	if e != nil {
		slog.Warn("sign-in confirmation: list platforms awaiting sign-in", "error", e)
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

// enrollAtPlatform returns the enrollment to record, for the account and
// restriction reference in plan. On a sign-in provisioning platform a
// resident without an account is recorded as awaiting sign-in, and one with
// an account gets the course via ChangeEnrollmentState.
func enrollAtPlatform(ctx context.Context, conn providers.Connector, plan database.EnrollmentPlan, user uint, course string) (providers.Enrollment, error) {
	account := plan.Account
	if sp, ok := signInProvisioning(conn); ok {
		if !plan.Linked {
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
	if !plan.Linked {
		return providers.Enrollment{}, fail("LMS account link changed; retry the enrollment")
	}
	request := providers.EnrollmentRequest{StudentID: account.ExternalUserID, CourseID: course}
	if plan.Role != "" {
		request.Options = providers.ProviderOptions{RestrictionReferenceOption: plan.Role}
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
