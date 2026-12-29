package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/UnlockedLabs/unlocked-contracts/users"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

func (s *server) handleInstitution(w http.ResponseWriter, r *http.Request) error {
	f, e := workflowFacility(r)
	if e != nil {
		return e
	}
	ctx := r.Context()
	active, e := s.activePlatforms(ctx)
	if e != nil {
		return e
	}
	const fixInSetup = "Residents can't be enrolled until a system administrator updates it in Platform Setup."
	type platformRow struct {
		models.AllocationUse
		Name             string `json:"name"`
		Type             string `json:"type"`
		Available        int    `json:"available"`
		EnrollmentPaused bool   `json:"enrollment_paused"`
		// EnrollmentBlocked is why no resident can be enrolled on the
		// allocation, such as an agreement outside its term; empty when
		// they can.
		EnrollmentBlocked string `json:"enrollment_blocked,omitempty"`
	}
	all, e := s.store.GetFacilityAllocationsInUse(ctx, f)
	if e != nil {
		return e
	}
	today, e := rules.FacilityToday(ctx, s.store, f)
	if e != nil {
		return e
	}
	rows := []platformRow{}
	for _, use := range all {
		p, ok := active[use.ProviderID]
		if !ok {
			continue
		}
		row := platformRow{AllocationUse: use, Name: p.Name, Type: string(p.Type)}
		row.Available = row.Quantity - row.Used
		if _, err := rules.RestrictionRole(ctx, s.store, row.ProviderID, f); err != nil {
			if _, _, ok := pageMessage(err); !ok {
				return err
			}
			row.EnrollmentPaused = true
		}
		if err := rules.CheckAllocationSubscription(ctx, s.store, models.Allocation(row.AllocationFields)); err != nil {
			if _, _, ok := pageMessage(err); !ok {
				return err
			}
			row.Available = 0
			row.EnrollmentBlocked = operationMessage(err) + ". " + fixInSetup
		}
		if row.StartsAt != nil && !models.InTerm(row.StartsAt, row.EndsAt, today) {
			row.Available = 0
			row.EnrollmentBlocked = "The license term is not active. " + fixInSetup
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	in, e := s.store.GetInstitution(ctx, f)
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]any{"platforms": rows, "residents": in.Residents, "requests": in.Requests, "seats": in.Seats, "enrollments": in.Enrollments, "facility_id": f})
	return nil
}

// ensureAccount uses the resident's linked platform account or creates one through
// the connector. The caller holds the resident's lock, so the account is
// created with no transaction open, and its link is committed right after:
// an account created on the platform is never forgotten when a later step fails.
func (s *server) ensureAccount(ctx context.Context, p models.Platform, c providers.Connector, f, user, actor uint) error {
	if _, found, e := rules.ResidentAccount(ctx, s.store, p.ID, user); e != nil {
		return e
	} else if found {
		return s.adoptOldAccount(ctx, c, p.ID, user)
	}
	res, e := s.store.GetActiveResident(ctx, user, f)
	if e != nil {
		return e
	}
	if res.KratosID == nil || *res.KratosID == "" {
		return fail("Resident has no UnlockEd login identity")
	}
	if e := require(c, providers.OpCreateStudent); e != nil {
		return e
	}
	created, e := c.CreateStudent(ctx, providers.StudentRequest{
		ExternalID: *res.KratosID, UserNumber: strconv.FormatUint(uint64(res.ID), 10),
		DisplayName: strings.TrimSpace(res.NameFirst + " " + res.NameLast),
		Username:    res.Username, FirstName: res.NameFirst, LastName: res.NameLast,
		Options: platformOptions(p),
	})
	if e != nil {
		return providerFailed(providers.OpCreateStudent, e, "The resident's platform account could not be created")
	}
	if created.ID == "" {
		return fail("The platform did not return the resident's account")
	}
	m := models.UserMapping{ProviderPlatformID: p.ID, UserID: res.ID, ExternalUserID: created.ID, ExternalUsername: res.Username, CreateUserID: &actor, UpdateUserID: &actor}
	if created.LoginID != "" {
		m.ExternalLoginID = &created.LoginID
	}
	return rules.LinkCreatedAccount(context.WithoutCancel(ctx), s.store, f, &m)
}

// adoptOldAccount has the connector take over the resident's account that
// Provider Platforms linked, before the service first uses it, and then
// stores the link the way the connector reports the account, so a refused
// account is checked again next time. Only Kolibri's need it. The caller
// holds the resident's lock, so the platform call runs with no transaction
// open.
func (s *server) adoptOldAccount(ctx context.Context, c providers.Connector, provider, user uint) error {
	a, ok := c.(providers.AccountAdopter)
	if !ok {
		return nil
	}
	stored, found, e := s.store.GetOldKolibriLink(ctx, provider, user)
	if e != nil || !found {
		return e
	}
	res, e := s.store.GetResident(ctx, user)
	if e != nil {
		return e
	}
	if res.KratosID == nil || *res.KratosID == "" {
		return fail("Resident has no UnlockEd login identity")
	}
	adopted, e := a.AdoptStudent(ctx, stored, providers.StudentRequest{
		ExternalID: *res.KratosID, UserNumber: strconv.FormatUint(uint64(res.ID), 10), Username: res.Username,
	})
	if e != nil {
		return providerFailed(providers.OpCreateStudent, e, "The resident's platform account could not be taken over")
	}
	return s.store.ConvertKolibriLink(context.WithoutCancel(ctx), provider, user, adopted.ID)
}

// adoptOldAccountLocked is adoptOldAccount for a caller without the
// resident's lock. It takes the lock only for a link that still needs it.
func (s *server) adoptOldAccountLocked(ctx context.Context, c providers.Connector, provider, user uint) error {
	if _, ok := c.(providers.AccountAdopter); !ok {
		return nil
	}
	if _, found, e := s.store.GetOldKolibriLink(ctx, provider, user); e != nil || !found {
		return e
	}
	return s.store.WithResidentLock(ctx, provider, user, func() error {
		return s.adoptOldAccount(ctx, c, provider, user)
	})
}

func (s *server) handleResidentEnroll(w http.ResponseWriter, r *http.Request) error {
	p, f, c, e := s.accessScope(r)
	if e != nil {
		return e
	}
	var in struct {
		UserID   uint   `json:"user_id"`
		CourseID string `json:"course_id"`
	}
	if !decode(w, r, 2048, &in) || in.UserID == 0 || in.CourseID == "" || len(in.CourseID) > 128 {
		return fail("Select an existing resident and approved course")
	}
	ctx := r.Context()
	if _, e := s.store.GetActiveResident(ctx, in.UserID, f); e != nil {
		return e
	}
	// The request is durable before any remote change; a retry uses the same
	// resident/course key.
	req, e := s.store.CreateEnrollmentRequest(ctx, models.EnrollmentRequest{ProviderID: p.ID, FacilityID: f, UserID: in.UserID, CourseID: in.CourseID, ActorID: c.UserID, Status: "pending"})
	if e != nil {
		return e
	}
	// Enrolling again after access ended or the course was withdrawn reopens
	// the earlier enrollment; its request records this attempt.
	ended, e := s.store.HasEndedAssignment(ctx, p.ID, f, in.UserID, in.CourseID)
	if e != nil {
		return e
	}
	failed := func(e error) error {
		msg := "The enrollment could not be completed"
		if m, _, ok := pageMessage(e); ok {
			msg = m
		}
		// Recorded even when the client has gone, so it doesn't stay pending.
		if err := s.store.FailEnrollmentRequest(context.WithoutCancel(ctx), req.ID, msg, ended); err != nil {
			return err
		}
		return e
	}
	conn, e := s.enrollmentConnector(ctx, p)
	if e != nil {
		return failed(e)
	}
	e = s.store.WithResidentLock(ctx, p.ID, in.UserID, func() error {
		return s.enroll(ctx, p, conn, f, c.UserID, &req)
	})
	if e != nil {
		// Failure is visible and retryable; the recorded account link prevents
		// a duplicate platform account on retry.
		return failed(e)
	}
	writeData(w, http.StatusOK, req)
	return nil
}

// enroll reserves the resident's seat, makes sure they have an account,
// enrolls them at the platform and records it. The caller holds the
// resident's lock, so the platform calls run with no transaction open and
// each result is recorded right after.
func (s *server) enroll(ctx context.Context, p models.Platform, conn providers.Connector, f, actor uint, req *models.EnrollmentRequest) (err error) {
	user, course := req.UserID, req.CourseID
	// priorSeat is the resident's seat status before this request reserved
	// one, so a failed enrollment can give the seat back.
	priorSeat, e := rules.ReserveEnrollmentSeat(ctx, s.store, p.ID, f, user, actor, course)
	if e != nil {
		return e
	}
	// platformTouched is set once the platform may have enrolled the
	// resident; after that the seat stays held for End access to close.
	platformTouched := false
	defer func() {
		if err != nil && !platformTouched {
			s.giveBackSeat(context.WithoutCancel(ctx), p.ID, f, user, priorSeat)
		}
	}()
	// On a sign-in provisioning platform the account is the one the
	// resident's first sign-in created, if they've signed in.
	if sp, signIn := conn.(providers.SignInProvisioning); signIn {
		_, _, e = s.linkSignedIn(ctx, p, sp, f, user)
	} else {
		e = s.ensureAccount(ctx, p, conn, f, user, actor)
	}
	if e != nil {
		return e
	}
	plan, e := rules.PrepareEnrollment(ctx, s.store, p.ID, f, user, actor, course)
	if e != nil {
		return e
	}
	var result providers.Enrollment
	platformTouched = true
	if plan.Existing.ID != 0 && plan.Existing.Desired != "active" {
		result, e = reenrollAtPlatform(ctx, conn, plan, user)
	} else {
		result, e = enrollAtPlatform(ctx, conn, plan, user, course)
	}
	if e != nil {
		return e
	}
	message := "Enrollment verified on the platform"
	if result.State == database.ObservedAwaitingSignIn && result.ID == database.AwaitingEnrollmentID(course, user) {
		message = "Enrolled. The resident's platform account and course access are created the first time they open the course from UnlockEd."
	} else if result.State == database.ObservedAwaitingSignIn {
		message = "Enrolled. The platform adds this course to the resident's account the next time they open a course on it from UnlockEd."
	}
	// The platform has enrolled the resident: a client that has gone mustn't
	// lose the record. If the process stops before this, the request stays
	// pending and the seat reserved, and nothing finishes it on its own;
	// enrolling the resident again records it, reusing the reserved seat.
	return rules.RecordEnrollment(context.WithoutCancel(ctx), s.store, req, actor, plan.Role, result.ID, result.State, message)
}

// giveBackSeat returns the seat a failed enrollment reserved, as
// rules.GiveBackSeat does; a failure is logged.
func (s *server) giveBackSeat(ctx context.Context, provider, f, user uint, prior string) {
	if err := rules.GiveBackSeat(ctx, s.store, provider, f, user, prior); err != nil {
		slog.Warn("give back an unused seat", "provider_id", provider, "facility_id", f, "user_id", user, "error", err)
	}
}

// reenrollAtPlatform gives a resident back a course whose enrollment was
// suspended when their access ended or the course was withdrawn. A platform
// that keeps suspended enrollments (Canvas) reactivates the one it has, as a
// resume does, under the current restriction role: one under another role is
// replaced and the result has the new enrollment's ID. Kolibri, which removes
// them, and sign-in provisioning platforms enroll as for a first enrollment.
func reenrollAtPlatform(ctx context.Context, conn providers.Connector, plan rules.EnrollmentPlan, user uint) (providers.Enrollment, error) {
	existing := plan.Existing
	_, removes := conn.(providers.SuspendRemoves)
	_, signIn := conn.(providers.SignInProvisioning)
	if removes || signIn || existing.EnrollmentID == "" {
		return enrollAtPlatform(ctx, conn, plan, user, existing.CourseID)
	}
	if !plan.Linked {
		return providers.Enrollment{}, fail("Platform account link changed; retry the enrollment")
	}
	if e := require(conn, providers.OpChangeEnrollmentState); e != nil {
		return providers.Enrollment{}, e
	}
	request := providers.EnrollmentStateRequest{StudentID: plan.Account.ExternalUserID, CourseID: existing.CourseID, EnrollmentID: existing.EnrollmentID, State: "active"}
	if plan.Role != "" {
		request.Options = providers.ProviderOptions{RestrictionReferenceOption: plan.Role}
	}
	result, e := conn.ChangeEnrollmentState(ctx, request)
	if e != nil {
		return providers.Enrollment{}, providerFailed(providers.OpChangeEnrollmentState, e, "The platform enrollment could not be reactivated")
	}
	if result.ID == "" || result.State != "active" {
		return providers.Enrollment{}, fail("The platform did not confirm an active enrollment")
	}
	return result, nil
}

// RestrictionReferenceOption is the EnrollmentRequest and
// EnrollmentStateRequest option that carries the verified restriction
// reference (RestrictionResult.Reference) for the resident's institution, so
// the connector can enroll, or make an enrollment active, under it.
const RestrictionReferenceOption = canvas.OptionRestrictionReference

func (s *server) handleEndAccess(w http.ResponseWriter, r *http.Request) error {
	p, f, c, e := s.accessScope(r)
	if e != nil {
		return e
	}
	user, ok := pathID(r, "user")
	if !ok {
		return fail("Choose an existing resident")
	}
	status, e := s.endAccess(r.Context(), p, f, user, c.UserID, rules.EndByAdmin)
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": status})
	return nil
}

// endAccess suspends the resident's enrollments at p and closes their seat at
// f, consumed or released by the allocation's policy, and returns its status.
// For a deleted or moved resident the worker passes actor 0: the seat's last
// actor is kept, the resident is read where they now are, and the event
// records why. It holds the resident's lock, so the platform is read and
// changed with no transaction open and nothing else changes their access
// meanwhile.
func (s *server) endAccess(ctx context.Context, p models.Platform, f, user, actor uint, why rules.EndReason) (string, error) {
	var status string
	err := s.store.WithResidentLock(ctx, p.ID, user, func() error {
		var e error
		status, e = s.endAccessLocked(ctx, p, f, user, actor, why)
		return e
	})
	if err != nil {
		msg, _, ok := pageMessage(err)
		if !ok {
			msg = "Ending access could not be completed; retry required"
		}
		if e := rules.NoteEndAccessFailure(context.WithoutCancel(ctx), s.store, p.ID, f, user, msg); e != nil {
			slog.Warn("could not record an End access failure", "provider_id", p.ID, "facility_id", f, "user_id", user, "error", e)
		}
	}
	return status, err
}

func (s *server) endAccessLocked(ctx context.Context, p models.Platform, f, user, actor uint, why rules.EndReason) (string, error) {
	status, e := rules.StartEndAccess(ctx, s.store, p.ID, f, user, actor, why)
	if e != nil {
		return "", e
	}
	if status == "released" || status == "consumed" {
		return status, nil
	}
	conn, e := s.connector(p, providers.OpListCourses)
	if e != nil {
		return "", e
	}
	options, e := s.facilityOptions(ctx, p, conn, f)
	if e != nil {
		return "", e
	}
	for _, op := range []providers.Operation{providers.OpListEnrollments, providers.OpChangeEnrollmentState} {
		if e := require(conn, op); e != nil {
			return "", e
		}
	}
	// On a sign-in provisioning platform the resident may have signed in
	// since the last check; link the account their sign-in created first.
	sp, signIn := conn.(providers.SignInProvisioning)
	if signIn {
		if _, _, e := s.linkSignedInResident(ctx, p, sp, f, user, why); e != nil {
			return "", e
		}
	}
	// A reserved seat without a recorded link may have an unknown remote
	// outcome; rules.FinishEndAccess decides what a missing link means.
	account, found, e := rules.ResidentAccount(ctx, s.store, p.ID, user)
	if e != nil {
		return "", e
	}
	ended := rules.EndedAccess{Complete: true, Note: accessEndedNote}
	var failed error
	if found {
		ended.Account = account.ExternalUserID
		rows, e := residentEnrollments(ctx, conn, options, account.ExternalUserID, "Platform enrollments could not be listed; the seat remains assigned")
		if e != nil {
			return "", e
		}
		elsewhere, e := rules.CheckEndAccess(ctx, s.store, p.ID, f, user, why, account.ExternalUserID)
		if e != nil {
			return "", e
		}
		// Where the platform can switch the account off, that's one change
		// instead of one per course (Essential Education can refuse to
		// remove a course one at a time; see essentialed.Deactivate). Not
		// while another facility still wants a course on the account, even
		// one still waiting on the resident's sign-in.
		active := func(r providers.Enrollment) bool { return r.State != "inactive" }
		switchesOff := signIn && providers.Supports(conn, providers.OpDeactivateStudent)
		if switchesOff && len(elsewhere) == 0 && slices.ContainsFunc(rows, active) {
			result, e := conn.DeactivateStudent(ctx, providers.StudentRef{StudentID: account.ExternalUserID})
			if e != nil || !result.Confirmed {
				if e != nil {
					slog.Warn("platform request failed", "operation", providers.OpDeactivateStudent, "error", e)
				}
				return "", fail("Platform suspension is not confirmed; the seat remains assigned")
			}
			if rows, e = sp.StudentEnrollments(ctx, account.ExternalUserID); e != nil {
				return "", providerFailed(providers.OpListEnrollments, e, "Platform enrollments could not be listed; the seat remains assigned")
			}
		}
		for _, row := range rows {
			if elsewhere[row.ID] {
				continue
			}
			if row.State != "inactive" {
				if e := s.adoptOldAccount(ctx, conn, p.ID, user); e != nil {
					return "", e
				}
				verified, e := conn.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: row.StudentID, CourseID: row.CourseID, EnrollmentID: row.ID, State: "inactive"})
				if e != nil || verified.State != "inactive" {
					// What closed so far is recorded below, so a retry
					// finishes the rest.
					switch {
					case errors.Is(e, providers.ErrPlatformRefusedWithdrawal) && switchesOff:
						// It wasn't switched off above: another facility
						// still has a course on it.
						failed = fail(msgEndAccessRefusedElsewhere)
					case errors.Is(e, providers.ErrPlatformRefusedWithdrawal):
						failed = fail(msgEndAccessRefused)
					case e != nil:
						slog.Warn("platform request failed", "operation", providers.OpChangeEnrollmentState, "error", e)
						fallthrough
					default:
						failed = fail("Platform suspension is not confirmed; the seat remains assigned")
					}
					ended.Complete = false
					break
				}
			}
			ended.Closed = append(ended.Closed, row.ID)
		}
	}
	status, e = rules.FinishEndAccess(context.WithoutCancel(ctx), s.store, p.ID, f, user, why, ended)
	if e != nil {
		return "", e
	}
	if failed != nil {
		return "", failed
	}
	return status, nil
}

// residentEnrollments lists the account's enrollments in every course on the
// platform: from the account itself where the connector can, otherwise by
// reading each course. failed is the message if the platform can't be read.
func residentEnrollments(ctx context.Context, conn providers.Connector, options providers.ProviderOptions, account, failed string) ([]providers.Enrollment, error) {
	if l, ok := conn.(providers.StudentEnrollmentLister); ok {
		rows, e := l.StudentEnrollments(ctx, account)
		if e != nil {
			return nil, providerFailed(providers.OpListEnrollments, e, failed)
		}
		return rows, nil
	}
	courses, e := conn.ListCourses(ctx, providers.CourseQuery{Options: options})
	if e != nil {
		return nil, providerFailed(providers.OpListCourses, e, failed)
	}
	var rows []providers.Enrollment
	for _, course := range courses {
		list, e := conn.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: course.ID, Options: options})
		if e != nil {
			return nil, providerFailed(providers.OpListEnrollments, e, failed)
		}
		for _, row := range list {
			if row.StudentID == account {
				row.CourseID = course.ID
				rows = append(rows, row)
			}
		}
	}
	return rows, nil
}

func (s *server) handleMyLearning(w http.ResponseWriter, r *http.Request) error {
	c := callerClaims(r)
	if c.Role != users.Student {
		return fail("Resident access only")
	}
	ctx := r.Context()
	active, e := s.activePlatforms(ctx)
	if e != nil {
		return e
	}
	type entry struct {
		ProviderID   uint   `json:"provider_id"`
		Platform     string `json:"platform"`
		CourseID     string `json:"course_id"`
		EnrollmentID string `json:"enrollment_id"`
		LaunchReady  bool   `json:"launch_ready"`
		// SignInLaunch: the launch signs the resident in with a form post
		// (providers.PasswordSignIn), so the opening page sends the
		// window on to the course afterwards.
		SignInLaunch       bool   `json:"sign_in_launch"`
		RestrictionMessage string `json:"restriction_message,omitempty"`
		CourseName         string `json:"course_name"`
	}
	today, e := rules.FacilityToday(ctx, s.store, c.FacilityID)
	if e != nil {
		return e
	}
	all, e := rules.MyLearningCourses(ctx, s.store, c.UserID, c.FacilityID, today)
	if e != nil {
		return e
	}
	// Residents sign in to a SAML platform through UnlockEd itself: it needs
	// no launch configuration, and its account may not exist until then.
	samlList, e := s.store.GetSAMLServiceProviders(ctx)
	if e != nil {
		return e
	}
	samlProviders := map[uint]models.SAMLServiceProvider{}
	for _, sp := range samlList {
		samlProviders[sp.ProviderID] = sp
	}
	rows := []entry{}
	for _, course := range all {
		p, ok := active[course.ProviderID]
		if !ok {
			continue
		}
		row := entry{ProviderID: course.ProviderID, Platform: p.Name, CourseID: course.CourseID, EnrollmentID: course.EnrollmentID, LaunchReady: course.LaunchReady}
		if sp, ok := samlProviders[row.ProviderID]; ok {
			row.LaunchReady = s.samlReady(ctx, p, sp, c.FacilityID) == nil
		} else if row.LaunchReady {
			c, err := s.connector(p, providers.OpLaunchStudent)
			if err != nil {
				row.LaunchReady = false
			} else {
				_, row.SignInLaunch = c.(providers.PasswordSignIn)
			}
		}
		if _, err := rules.RestrictionRole(ctx, s.store, row.ProviderID, c.FacilityID); err != nil {
			if _, _, ok := pageMessage(err); !ok {
				return err
			}
			row.LaunchReady = false
			row.RestrictionMessage = "This platform's resident feature restrictions need attention. Launch is temporarily unavailable."
		}
		rows = append(rows, row)
	}
	catalog, err := s.approvedCatalog(ctx, c.FacilityID, active)
	if err != nil {
		return err
	}
	available := []availableCourse{}
	assigned := map[uint]map[string]bool{}
	names := map[uint]map[string]string{}
	for _, course := range catalog {
		if names[course.ProviderID] == nil {
			names[course.ProviderID] = map[string]string{}
		}
		names[course.ProviderID][course.CourseID] = course.CourseName
	}
	for i, row := range rows {
		if assigned[row.ProviderID] == nil {
			assigned[row.ProviderID] = map[string]bool{}
		}
		assigned[row.ProviderID][row.CourseID] = true
		rows[i].CourseName = names[row.ProviderID][row.CourseID]
		if rows[i].CourseName == "" {
			rows[i].CourseName = "Course " + row.CourseID
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Platform != rows[j].Platform {
			return rows[i].Platform < rows[j].Platform
		}
		return rows[i].CourseID < rows[j].CourseID
	})
	for _, course := range catalog {
		if !assigned[course.ProviderID][course.CourseID] {
			available = append(available, course)
		}
	}
	writeData(w, http.StatusOK, map[string]any{"courses": rows, "available_courses": available})
	return nil
}

// availableCourse is a course approved at the resident's institution. It
// carries no launch URL or enrollment identifier: approval permits discovery,
// and launch still requires the resident's own verified enrollment and seat.
type availableCourse struct {
	ProviderID uint   `json:"provider_id"`
	Platform   string `json:"platform"`
	CourseID   string `json:"course_id"`
	CourseName string `json:"course_name"`
}

func (s *server) approvedCatalog(ctx context.Context, facilityID uint, active map[uint]models.Platform) ([]availableCourse, error) {
	today, e := rules.FacilityToday(ctx, s.store, facilityID)
	if e != nil {
		return nil, e
	}
	all, e := rules.ApprovedCourses(ctx, s.store, facilityID, today)
	if e != nil {
		return nil, e
	}
	courses := []availableCourse{}
	saved := []reportCourse{}
	listed := []models.Platform{}
	for _, approved := range all {
		p, ok := active[approved.ProviderID]
		if !ok {
			continue
		}
		if len(listed) == 0 || listed[len(listed)-1].ID != p.ID {
			listed = append(listed, p)
		}
		course := availableCourse{ProviderID: approved.ProviderID, Platform: p.Name, CourseID: approved.CourseID}
		courses = append(courses, course)
		saved = append(saved, reportCourse{ProviderID: course.ProviderID, ID: course.CourseID, Name: "Course " + course.CourseID})
	}
	names := map[uint]map[string]string{}
	for _, course := range s.courseNames(ctx, facilityID, listed, saved) {
		if names[course.ProviderID] == nil {
			names[course.ProviderID] = map[string]string{}
		}
		names[course.ProviderID][course.ID] = course.Name
	}
	for i, course := range courses {
		courses[i].CourseName = names[course.ProviderID][course.CourseID]
	}
	sort.SliceStable(courses, func(i, j int) bool {
		if courses[i].Platform != courses[j].Platform {
			return courses[i].Platform < courses[j].Platform
		}
		if courses[i].CourseName != courses[j].CourseName {
			return courses[i].CourseName < courses[j].CourseName
		}
		if courses[i].ProviderID != courses[j].ProviderID {
			return courses[i].ProviderID < courses[j].ProviderID
		}
		return courses[i].CourseID < courses[j].CourseID
	})
	return courses, nil
}
