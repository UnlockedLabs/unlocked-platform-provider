package handlers

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

// Worker applies queued suspensions and resumes to the platform and sweeps
// enforced platforms; package tasks runs it on its schedule. Run one:
// operations are claimed row by row, but the sweep re-queues one running
// longer than its lease, which a second worker could still be applying.
type Worker struct {
	s *server
	// rosters are the rosters re-checks read lately (courseEnrollments).
	mu      sync.Mutex
	rosters map[[2]uint]readRoster
}

type readRoster struct {
	at   time.Time
	list map[string][]providers.Enrollment
}

// rosterReuse is how long a re-check of a withdrawn course reuses a roster
// another re-check read.
const rosterReuse = 5 * time.Minute

// NewWorker returns the worker for cfg. cfg.DB must be set.
func NewWorker(cfg Config) *Worker { return &Worker{s: newServer(cfg)} }

// logUnexpected logs a sweep error that isn't one for the page.
func logUnexpected(msg string, setting models.CourseSetting, err error) {
	if _, _, ok := pageMessage(err); !ok {
		slog.Warn(msg, "provider_id", setting.ProviderID, "facility_id", setting.FacilityID, "error", err)
	}
}

// CheckPlatforms runs the connection tests that are due: a platform's soon
// after its settings are saved, and each enabled platform's daily.
func (w *Worker) CheckPlatforms(ctx context.Context) {
	w.s.runDueChecks(ctx, platformChecksPerTick)
}

// Sweep recovers interrupted operations, withdraws courses that appeared on an
// enforced platform without a decision, and re-checks withdrawn courses for
// new platform-side enrollments.
func (w *Worker) Sweep(ctx context.Context) {
	// Recover an interrupted worker lease, never discard a pending withdrawal.
	if err := w.s.store.RequeueStaleOperations(ctx, time.Now().Add(-3*time.Minute)); err != nil {
		slog.Warn("sweep could not recover interrupted operations", "error", err)
	}
	settings, err := w.s.store.GetEnabledCourseSettings(ctx)
	if err != nil {
		slog.Warn("sweep could not list enforced platforms", "error", err)
		return
	}
	for _, setting := range settings {
		// A platform switched off or not set up for the facility is
		// skipped quietly; anything else is logged.
		p, c, err := w.s.openPlatform(ctx, setting.ProviderID, providers.OpListCourses)
		if err != nil {
			logUnexpected("sweep could not open platform", setting, err)
			continue
		}
		options, err := w.s.facilityOptions(ctx, p, c, setting.FacilityID)
		if err != nil {
			logUnexpected("sweep could not read facility settings", setting, err)
			continue
		}
		courses, err := c.ListCourses(ctx, providers.CourseQuery{Options: options})
		if err != nil {
			slog.Warn("sweep could not list courses", "provider_id", setting.ProviderID, "error", err)
			continue
		}
		for _, course := range courses {
			decided, err := w.s.store.CourseHasDecision(ctx, setting.ProviderID, setting.FacilityID, course.ID)
			if err != nil {
				slog.Warn("sweep could not read a course decision", "provider_id", setting.ProviderID, "facility_id", setting.FacilityID, "course_id", course.ID, "error", err)
				continue
			}
			if decided {
				continue
			}
			// Checked again under the lock: an approval saved since stays.
			if err := rules.WithdrawUndecidedCourse(ctx, w.s.store, setting.ProviderID, setting.FacilityID, setting.ActorID, course.ID); err != nil {
				slog.Warn("sweep could not withdraw an undecided course", "provider_id", setting.ProviderID, "facility_id", setting.FacilityID, "course_id", course.ID, "error", err)
			}
		}
	}
	w.s.sweepSignIns(ctx)
	w.s.refreshSPMetadata(ctx)
	w.s.recheckRestrictions(ctx)
	// Continue detecting new platform-side enrollments for withdrawn courses, each
	// at most once an interval.
	every := w.s.WithdrawnRecheck
	if every <= 0 {
		every = DefaultWithdrawnRecheck
	}
	if err := rules.RecheckWithdrawnCourses(ctx, w.s.store, time.Now().Add(-every)); err != nil {
		slog.Warn("sweep could not re-check withdrawn courses", "error", err)
	}
}

// EndDepartedAccess ends platform access for residents core deleted or
// moved to another facility (sweepDeletedResidents).
func (w *Worker) EndDepartedAccess(ctx context.Context) {
	w.s.sweepDeletedResidents(ctx)
}

// ProcessOne reports whether it claimed and applied an operation.
func (w *Worker) ProcessOne(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	o, claimed, err := rules.ClaimOperation(ctx, w.s.store)
	if err != nil {
		slog.Warn("worker could not claim an operation", "error", err)
	}
	if !claimed {
		return false
	}
	unresolved, e := w.process(ctx, o)
	status, message := "confirmed", "Platform enrollment state verified"
	if e != nil {
		status = "failed"
		message = operationMessage(e)
	}
	if errors.Is(e, database.ErrSuperseded) {
		status = "cancelled"
	}
	// The platform's refusal stands until someone changes the account, so
	// the operation fails once and waits for staff.
	retry := !errors.Is(e, providers.ErrPlatformRefusedWithdrawal)
	if err := rules.FinishOperation(ctx, w.s.store, o, status, message, unresolved, retry); err != nil {
		slog.Error("worker could not record an operation's outcome", "operation_id", o.ID, "status", status, "error", err)
	}
	return true
}

// courseEnrollments lists o's course. On a platform that lists a course by
// reading every student (providers.EnrollmentRoster), a re-check of a
// withdrawn course reuses the facility's roster read in the last few
// minutes, so re-checking all of them reads each student once. Anything
// else reads the platform now.
func (w *Worker) courseEnrollments(ctx context.Context, o models.CourseOperation, c providers.Connector, options providers.ProviderOptions) ([]providers.Enrollment, error) {
	r, ok := c.(providers.EnrollmentRoster)
	if !ok || !o.Recheck {
		return c.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: o.CourseID, Options: options})
	}
	key := [2]uint{o.ProviderID, o.FacilityID}
	w.mu.Lock()
	read, found := w.rosters[key]
	w.mu.Unlock()
	if !found || time.Since(read.at) > rosterReuse {
		list, e := r.RosterEnrollments(ctx, providers.EnrollmentQuery{Options: options})
		if e != nil {
			return nil, e
		}
		read = readRoster{at: time.Now(), list: list}
		w.mu.Lock()
		if w.rosters == nil {
			w.rosters = map[[2]uint]readRoster{}
		}
		w.rosters[key] = read
		w.mu.Unlock()
	}
	return append([]providers.Enrollment{}, read.list[o.CourseID]...), nil
}

// operationMessage is the message stored on a failed operation, which staff
// read. Only page messages are stored; anything else is logged.
func operationMessage(e error) string {
	if msg, _, ok := pageMessage(e); ok {
		return msg
	}
	slog.Error("course access operation failed", "error", e)
	return "The operation could not be completed; retry required"
}

// touch renews o's lease before a platform change.
func (w *Worker) touch(ctx context.Context, o models.CourseOperation) {
	if err := w.s.store.TouchCourseOperation(ctx, o.ID); err != nil {
		slog.Warn("worker could not renew an operation's lease", "operation_id", o.ID, "error", err)
	}
}

func (w *Worker) process(ctx context.Context, o models.CourseOperation) (int, error) {
	p, c, err := w.s.openPlatform(ctx, o.ProviderID, providers.OpListEnrollments)
	if err != nil {
		var ue userError
		if errors.As(err, &ue) && string(ue) == "Enabled provider not found" {
			return 0, fail("Provider is unavailable; suspension or resume is not confirmed")
		}
		return 0, err
	}
	if o.Action == "move_role" {
		return 0, w.moveRole(ctx, o, c)
	}
	if o.Action == "resume" {
		// Restrictions that aren't applied and verified hold a resume back
		// (retried, and shown as failed) rather than cancel it.
		if _, e := rules.RestrictionRole(ctx, w.s.store, o.ProviderID, o.FacilityID); e != nil {
			return 0, e
		}
		if e := rules.CheckResumeStillApplies(ctx, w.s.store, o); e != nil {
			return 0, e
		}
	}
	mapping, e := w.s.store.GetResidentMappings(ctx, o.ProviderID)
	if e != nil {
		return 0, e
	}
	options, e := w.s.facilityOptions(ctx, p, c, o.FacilityID)
	if e != nil {
		return 0, e
	}
	// On a sign-in provisioning platform, residents who have signed in since
	// the last check are linked first, so their enrollments are found below.
	sp, signIn := c.(providers.SignInProvisioning)
	// Residents whose first sign-in couldn't be checked: they may have
	// signed in and have access, so they're left as awaiting and the
	// operation is retried.
	var unchecked []uint
	if signIn {
		if unchecked, e = w.s.confirmSignIns(ctx, p, c, o.FacilityID); e != nil {
			return 0, e
		}
		// Only those waiting on this course concern this operation.
		if len(unchecked) > 0 {
			if unchecked, e = w.s.store.GetAwaitingSignInForCourse(ctx, o, unchecked); e != nil {
				return 0, e
			}
		}
		if o.UserID != 0 && slices.Contains(unchecked, o.UserID) {
			return 0, fail("This resident's sign-in to the platform couldn't be checked; retry required")
		}
		if o.Action == "resume" {
			return 0, w.resumeAtSignIn(ctx, o, p, c, sp)
		}
		if mapping, e = w.s.store.GetResidentMappings(ctx, o.ProviderID); e != nil {
			return 0, e
		}
	}
	list, e := w.courseEnrollments(ctx, o, c, options)
	if e != nil {
		return 0, providerFailed(providers.OpListEnrollments, e, "Platform enrollment lookup failed; access remains unverified")
	}
	// An unmapped enrollment in a course another facility approves may be
	// that facility's, so a whole-course operation here doesn't count it, as
	// enabling enforcement doesn't (see unresolvedHere).
	elsewhere := false
	if o.UserID == 0 {
		approved, e := w.s.store.GetCoursesApprovedElsewhere(ctx, o.ProviderID, o.FacilityID)
		if e != nil {
			return 0, e
		}
		elsewhere = approved[o.CourseID]
	}
	marked, e := w.s.store.GetNonResidentAccounts(ctx, o.ProviderID)
	if e != nil {
		return 0, e
	}
	unresolved, matched := 0, 0
	var failed error
	for _, enrollment := range list {
		if ctx.Err() != nil {
			return unresolved, fail("Operation interrupted; retry required")
		}
		m := mapping[enrollment.StudentID]
		if _, ok := marked[enrollment.StudentID]; ok && len(m) == 0 {
			continue
		}
		if len(m) != 1 {
			// An unmapped or ambiguous enrollment blocks only an operation
			// it could belong to: one for the whole course, by the rule
			// enabling enforcement uses, or one for a resident among its
			// candidates.
			mine := unresolvedHere(m, o.FacilityID, elsewhere)
			if o.UserID != 0 {
				mine = slices.ContainsFunc(m, func(r models.ResidentMapping) bool { return r.UserID == o.UserID })
			}
			if mine && (enrollment.State == "active" || enrollment.State == "invited") {
				unresolved++
			}
			continue
		}
		res := m[0]
		if res.FacilityID != o.FacilityID || (o.UserID != 0 && res.UserID != o.UserID) {
			continue
		}
		matched++
		desired := "inactive"
		if o.Action == "resume" {
			desired = "active"
			if e := rules.CheckResumeStillApplies(ctx, w.s.store, o); e != nil {
				return unresolved, e
			}
		}
		w.touch(ctx, o)
		if e := w.applyEnrollment(ctx, o, c, res, enrollment, desired); e != nil {
			// One resident's failure doesn't stop the others' changes; the
			// operation still fails, and its retry redoes only what's left.
			if errors.Is(e, database.ErrSuperseded) || ctx.Err() != nil {
				return unresolved, e
			}
			// A failure a retry may fix decides the outcome over a refusal.
			if failed == nil || errors.Is(failed, providers.ErrPlatformRefusedWithdrawal) {
				failed = e
			}
		}
	}
	if signIn && o.Action == "suspend" {
		if e := rules.EndAwaitingSignIn(ctx, w.s.store, o, unchecked); e != nil {
			return unresolved, e
		}
	}
	if o.Action == "resume" && matched == 0 {
		// A platform that removes enrollments on suspension (Kolibri) no
		// longer lists the resident's; resuming creates it again.
		sr, removes := c.(providers.SuspendRemoves)
		res, found := residentAccount(mapping, o.UserID, o.FacilityID)
		if !found {
			return unresolved, fail("Resident enrollment no longer found in this facility")
		}
		var suspended providers.Enrollment
		if removes {
			suspended = sr.SuspendedEnrollment(res.ExternalUserID, o.CourseID)
		} else {
			// One that keeps suspended enrollments (Canvas) no longer lists
			// one whose conversion to the resident role was cut short after
			// concluding it; resuming the recorded one finishes it.
			id, found, e := w.s.store.GetResumingEnrollmentID(ctx, o)
			if e != nil {
				return unresolved, e
			}
			if !found {
				return unresolved, fail("Resident enrollment no longer found in this facility")
			}
			suspended = providers.Enrollment{ID: id, StudentID: res.ExternalUserID, CourseID: o.CourseID, State: "inactive"}
		}
		w.touch(ctx, o)
		if e := w.applyEnrollment(ctx, o, c, res, suspended, "active"); e != nil {
			return unresolved, e
		}
	}
	if errors.Is(failed, providers.ErrPlatformRefusedWithdrawal) && o.Action == "suspend" && (len(unchecked) > 0 || unresolved > 0) {
		// A retry won't change the refusal, but the unchecked sign-ins and
		// unlinked enrollments need one; the refusal is reported again
		// once they're settled.
		failed = nil
	}
	if failed != nil {
		return unresolved, failed
	}
	if o.Action == "suspend" && len(unchecked) > 0 {
		return unresolved, fail("Some residents' sign-in to the platform couldn't be checked, so their access isn't confirmed ended; retry required")
	}
	if unresolved > 0 {
		return unresolved, fail("Mapped enrollments processed; unmapped or ambiguous platform enrollments remain unverified")
	}
	return 0, nil
}

// applyEnrollment changes one resident's enrollment to desired at the
// platform. It holds the resident's lock, not the facility's, across the
// checks, the platform call and the record of its result, so the call runs
// with no transaction open. A resume names the current restriction role; a
// platform that replaces an enrollment under another role (Canvas) returns
// the new one, which the assignment then records.
func (w *Worker) applyEnrollment(ctx context.Context, o models.CourseOperation, c providers.Connector, res models.ResidentMapping, enrollment providers.Enrollment, desired string) error {
	previous := enrollment.ID
	return w.s.store.WithResidentLock(ctx, o.ProviderID, res.UserID, func() error {
		apply, e := rules.PrepareEnrollmentChange(ctx, w.s.store, o, rules.EnrollmentChange{User: res.UserID, StudentID: enrollment.StudentID, EnrollmentID: enrollment.ID, Observed: enrollment.State, Desired: desired})
		if e != nil || !apply {
			return e
		}
		if enrollment.State != desired {
			if e := require(c, providers.OpChangeEnrollmentState); e != nil {
				return e
			}
			request := providers.EnrollmentStateRequest{StudentID: enrollment.StudentID, CourseID: o.CourseID, EnrollmentID: enrollment.ID, State: desired}
			if desired == "active" {
				role, e := rules.RestrictionRole(ctx, w.s.store, o.ProviderID, o.FacilityID)
				if e != nil {
					return e
				}
				if role != "" {
					request.Options = providers.ProviderOptions{RestrictionReferenceOption: role}
				}
			}
			if e := w.s.adoptOldAccount(ctx, c, o.ProviderID, res.UserID); e != nil {
				return e
			}
			result, e := c.ChangeEnrollmentState(ctx, request)
			if errors.Is(e, providers.ErrPlatformRefusedWithdrawal) {
				result, e = w.deactivateInstead(ctx, o, c, res.UserID, enrollment.StudentID)
			}
			if errors.Is(e, providers.ErrEnrollmentNotFound) {
				return fail("Resident enrollment no longer found in this facility")
			}
			if e != nil {
				return providerFailed(providers.OpChangeEnrollmentState, e, "Platform suspension or resume failed; retry required")
			}
			if result.ID == "" {
				return fail("Platform enrollment state not confirmed")
			}
			enrollment = result
		}
		if enrollment.State != desired {
			return fail("Platform enrollment state not confirmed")
		}
		return rules.RecordEnrollmentChange(context.WithoutCancel(ctx), w.s.store, o, res.UserID, previous, enrollment.ID, enrollment.State)
	})
}

// moveRole moves the resident's active enrollment in the operation's course
// to the facility's restriction role: the platform (Canvas) concludes the
// old enrollment, keeping its history, and enrolls them again under the
// role. An enrollment no longer wanted active, or gone from the platform,
// has nothing left to move.
func (w *Worker) moveRole(ctx context.Context, o models.CourseOperation, c providers.Connector) error {
	role, e := rules.RestrictionRole(ctx, w.s.store, o.ProviderID, o.FacilityID)
	if e != nil || role == "" {
		return e
	}
	if e := require(c, providers.OpChangeEnrollmentState); e != nil {
		return e
	}
	return w.s.store.WithResidentLock(ctx, o.ProviderID, o.UserID, func() error {
		// Read under the lock: a suspension applied since must stay.
		a, found, e := w.s.store.GetActiveAssignment(ctx, o)
		if e != nil || !found {
			return e
		}
		account, found, e := rules.ResidentAccount(ctx, w.s.store, o.ProviderID, o.UserID)
		if e != nil {
			return e
		}
		if !found {
			return fail("This resident has no linked account on the platform; fix the account link, then retry")
		}
		w.touch(ctx, o)
		request := providers.EnrollmentStateRequest{StudentID: account.ExternalUserID, CourseID: o.CourseID, EnrollmentID: a.EnrollmentID, State: "active", Options: providers.ProviderOptions{RestrictionReferenceOption: role}}
		result, e := c.ChangeEnrollmentState(ctx, request)
		if errors.Is(e, providers.ErrEnrollmentNotFound) {
			return nil
		}
		if e != nil {
			return providerFailed(providers.OpChangeEnrollmentState, e, "Moving the enrollment to the resident role failed; retry required")
		}
		if result.ID == "" || result.State != "active" {
			return fail("Platform enrollment state not confirmed")
		}
		return rules.RecordEnrollmentChange(context.WithoutCancel(ctx), w.s.store, o, o.UserID, a.EnrollmentID, result.ID, result.State)
	})
}

// deactivateInstead takes the operation's course from a resident whose
// platform refuses to remove it on its own by switching their account off,
// as End access does, when nothing else on the account is approved at the
// facility and nothing else is wanted for them there. Otherwise the refusal
// stands, since retrying won't change it.
func (w *Worker) deactivateInstead(ctx context.Context, o models.CourseOperation, c providers.Connector, user uint, student string) (providers.Enrollment, error) {
	sp, signIn := c.(providers.SignInProvisioning)
	if !signIn || !providers.Supports(c, providers.OpDeactivateStudent) {
		return providers.Enrollment{}, providers.ErrPlatformRefusedWithdrawal
	}
	rows, e := sp.StudentEnrollments(ctx, student)
	if e != nil {
		return providers.Enrollment{}, providerFailed(providers.OpListEnrollments, e, "Platform enrollment lookup failed; access remains unverified")
	}
	var others []string
	for _, r := range rows {
		if r.CourseID != o.CourseID && r.State != "inactive" {
			others = append(others, r.CourseID)
		}
	}
	keep, e := rules.ResidentKeepsOtherAccess(ctx, w.s.store, o, user, others)
	if e != nil {
		return providers.Enrollment{}, e
	}
	if keep {
		return providers.Enrollment{}, providers.ErrPlatformRefusedWithdrawal
	}
	off, e := c.DeactivateStudent(ctx, providers.StudentRef{StudentID: student})
	if e != nil {
		return providers.Enrollment{}, providerFailed(providers.OpDeactivateStudent, e, "Platform suspension or resume failed; retry required")
	}
	if !off.Confirmed {
		return providers.Enrollment{}, fail("Platform enrollment state not confirmed")
	}
	if e := w.s.store.RecordAccountDeactivated(context.WithoutCancel(ctx), o, user); e != nil {
		return providers.Enrollment{}, e
	}
	if rows, e = sp.StudentEnrollments(ctx, student); e != nil {
		return providers.Enrollment{}, providerFailed(providers.OpListEnrollments, e, "Platform enrollment lookup failed; access remains unverified")
	}
	result := providers.Enrollment{ID: sp.EnrollmentID(student, o.CourseID), StudentID: student, CourseID: o.CourseID, State: "inactive"}
	for _, r := range rows {
		if r.CourseID == o.CourseID {
			result.State = r.State
		}
	}
	return result, nil
}

// resumeAtSignIn restores a resident's course on a sign-in provisioning
// platform: through their account when they have one, else by returning the
// assignment to awaiting their first sign-in.
func (w *Worker) resumeAtSignIn(ctx context.Context, o models.CourseOperation, p models.Platform, c providers.Connector, sp providers.SignInProvisioning) error {
	m, found, e := w.s.linkSignedIn(ctx, p, sp, o.FacilityID, o.UserID)
	if e != nil {
		return e
	}
	if found {
		enrollment := providers.Enrollment{ID: sp.EnrollmentID(m.ExternalUserID, o.CourseID), StudentID: m.ExternalUserID, CourseID: o.CourseID, State: "inactive"}
		return w.applyEnrollment(ctx, o, c, models.ResidentMapping{ExternalUserID: m.ExternalUserID, UserID: o.UserID, FacilityID: o.FacilityID}, enrollment, "active")
	}
	return rules.ResumeAwaitingSignIn(ctx, w.s.store, o)
}
