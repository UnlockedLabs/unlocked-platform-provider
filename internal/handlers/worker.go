package handlers

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// Worker applies queued suspensions and resumes to the LMS and sweeps
// enforced platforms; package tasks runs it on its schedule. Run one:
// operations are claimed row by row, but the sweep re-queues one running
// longer than its lease, which a second worker could still be applying.
type Worker struct {
	s *server
}

// NewWorker returns the worker for cfg. cfg.DB must be set.
func NewWorker(cfg Config) *Worker { return &Worker{s: &server{Config: cfg}} }

// RotateSignIns replaces Kolibri sign-in passwords that are due. The worker
// runs it every few seconds, so a password is replaced soon after it's due,
// not at the next sweep.
func (w *Worker) RotateSignIns(ctx context.Context) { w.s.rotateSignIns(ctx) }

// Sweep recovers interrupted operations, withdraws courses that appeared on an
// enforced platform without a decision, and re-checks withdrawn courses for
// new LMS-side enrollments.
func (w *Worker) Sweep(ctx context.Context) {
	db := w.s.DB.WithContext(ctx)
	// Recover an interrupted worker lease, never discard a pending withdrawal.
	db.Model(&models.CourseOperation{}).Where("status='running' AND updated_at < ?", time.Now().Add(-3*time.Minute)).Updates(map[string]any{"status": "pending", "next_at": time.Now()})
	var settings []models.CourseSetting
	if db.Where("enabled=true").Find(&settings).Error != nil {
		return
	}
	for _, setting := range settings {
		p, c, err := w.s.openPlatform(ctx, setting.ProviderID, providers.OpListCourses)
		if err != nil {
			continue
		}
		options, err := w.s.facilityOptions(ctx, p, c, setting.FacilityID)
		if err != nil {
			continue
		}
		courses, err := c.ListCourses(ctx, providers.CourseQuery{Options: options})
		if err != nil {
			slog.Warn("sweep could not list courses", "provider_id", setting.ProviderID, "error", err)
			continue
		}
		for _, course := range courses {
			var count int64
			if db.Model(&models.CoursePolicy{}).Where("provider_id=? AND facility_id=? AND course_id=?", setting.ProviderID, setting.FacilityID, course.ID).Count(&count).Error == nil && count == 0 {
				_ = decide(ctx, w.s.DB, setting.ProviderID, setting.FacilityID, setting.ActorID, course.ID, "withdrawn")
			}
		}
	}
	w.s.sweepSignIns(ctx)
	w.s.refreshSPMetadata(ctx)
	w.s.sweepDeletedResidents(ctx)
	w.s.recheckRestrictions(ctx)
	// Continue detecting new LMS-side enrollments for withdrawn courses.
	var policies []models.CoursePolicy
	if db.Where("decision='withdrawn'").Find(&policies).Error != nil {
		return
	}
	for _, p := range policies {
		db.Model(&models.CourseOperation{}).Where("provider_id=? AND facility_id=? AND course_id=? AND action='suspend' AND user_id=0 AND status='confirmed' AND updated_at < ?", p.ProviderID, p.FacilityID, p.CourseID, time.Now().Add(-time.Minute)).Updates(map[string]any{"status": "pending", "attempts": 0, "next_at": time.Now()})
	}
}

// ProcessOne reports whether it claimed and applied an operation.
func (w *Worker) ProcessOne(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	db := w.s.DB.WithContext(ctx)
	var o models.CourseOperation
	if db.Where("(status='pending' OR (status='failed' AND attempts<5)) AND next_at <= ?", time.Now()).Order("id").First(&o).Error != nil {
		return false
	}
	claimed := db.Model(&models.CourseOperation{}).Where("id=? AND status=? AND attempts=?", o.ID, o.Status, o.Attempts).Updates(map[string]any{"status": "running", "attempts": o.Attempts + 1, "updated_at": time.Now()})
	if claimed.Error != nil || claimed.RowsAffected != 1 {
		return false
	}
	o.Attempts++
	unresolved, e := w.process(ctx, o)
	status, message := "confirmed", "LMS enrollment state verified"
	if e != nil {
		status = "failed"
		message = operationMessage(e)
	}
	if errors.Is(e, errSuperseded) {
		status = "cancelled"
	}
	db.Model(&models.CourseOperation{}).Where("id=? AND status='running'", o.ID).Updates(map[string]any{"status": status, "message": message, "unresolved": unresolved, "next_at": time.Now().Add(time.Duration(o.Attempts) * time.Minute), "updated_at": time.Now()})
	return true
}

// operationMessage is the message stored on a failed operation, which staff
// read. Only page messages are stored; anything else is logged.
func operationMessage(e error) string {
	var ue userError
	if errors.As(e, &ue) {
		return string(ue)
	}
	slog.Error("course access operation failed", "error", e)
	return "The operation could not be completed; retry required"
}

var errSuperseded = userError("Resume cancelled because course approval or resident access changed")

func (w *Worker) process(ctx context.Context, o models.CourseOperation) (int, error) {
	db := w.s.DB.WithContext(ctx)
	p, c, err := w.s.openPlatform(ctx, o.ProviderID, providers.OpListEnrollments)
	if err != nil {
		var ue userError
		if errors.As(err, &ue) && string(ue) == "Enabled provider not found" {
			return 0, fail("Provider is unavailable; suspension or resume is not confirmed")
		}
		return 0, err
	}
	if o.Action == "resume" {
		// Restrictions that aren't applied and verified hold a resume back
		// (retried, and shown as failed) rather than cancel it.
		if _, e := residentPolicyRole(db, o.ProviderID, o.FacilityID); e != nil {
			return 0, e
		}
		if e := stillResuming(db, o); e != nil {
			return 0, e
		}
	}
	mapping, e := mappings(db, o.ProviderID)
	if e != nil {
		return 0, fail("Resident mapping lookup failed")
	}
	options, e := w.s.facilityOptions(ctx, p, c, o.FacilityID)
	if e != nil {
		return 0, e
	}
	// On a sign-in provisioning platform, residents who have signed in since
	// the last check are linked first, so their enrollments are found below.
	sp, signIn := signInProvisioning(c)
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
			if e := db.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND observed=? AND user_id IN ?", o.ProviderID, o.FacilityID, o.CourseID, observedAwaitingSignIn, unchecked).Distinct().Pluck("user_id", &unchecked).Error; e != nil {
				return 0, fail("Course access state could not be read; retry required")
			}
		}
		if o.UserID != 0 && slices.Contains(unchecked, o.UserID) {
			return 0, fail("This resident's sign-in to the platform couldn't be checked; retry required")
		}
		if o.Action == "resume" {
			return 0, w.resumeAtSignIn(ctx, o, p, c, sp)
		}
		if mapping, e = mappings(db, o.ProviderID); e != nil {
			return 0, fail("Resident mapping lookup failed")
		}
	}
	list, e := c.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: o.CourseID, Options: options})
	if e != nil {
		return 0, providerFailed(providers.OpListEnrollments, e, "LMS enrollment lookup failed; access remains unverified")
	}
	unresolved, matched := 0, 0
	var failed error
	for _, enrollment := range list {
		if ctx.Err() != nil {
			return unresolved, fail("Operation interrupted; retry required")
		}
		m := mapping[enrollment.StudentID]
		if len(m) != 1 {
			// An unmapped or ambiguous enrollment blocks only an operation
			// it could belong to: one for the whole course, unless every
			// resident it may be is at another facility, or one for a
			// resident among its candidates.
			mine := len(m) == 0 || slices.ContainsFunc(m, func(r residentMapping) bool { return r.FacilityID == o.FacilityID })
			if o.UserID != 0 {
				mine = slices.ContainsFunc(m, func(r residentMapping) bool { return r.UserID == o.UserID })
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
			if e := stillResuming(db, o); e != nil {
				return unresolved, e
			}
		}
		db.Model(&models.CourseOperation{}).Where("id=?", o.ID).Update("updated_at", time.Now())
		if e := w.applyEnrollment(ctx, o, p, c, res, enrollment, desired); e != nil {
			// One resident's failure doesn't stop the others' changes; the
			// operation still fails, and its retry redoes only what's left.
			if errors.Is(e, errSuperseded) || ctx.Err() != nil {
				return unresolved, e
			}
			if failed == nil {
				failed = e
			}
		}
	}
	if signIn && o.Action == "suspend" {
		if e := w.s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if e := lockScope(tx, o.ProviderID, o.FacilityID); e != nil {
				return e
			}
			q := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND desired='inactive' AND observed=?", o.ProviderID, o.FacilityID, o.CourseID, observedAwaitingSignIn)
			if o.UserID != 0 {
				q = q.Where("user_id=?", o.UserID)
			}
			if len(unchecked) > 0 {
				q = q.Where("user_id NOT IN ?", unchecked)
			}
			// Never created at the platform: the resident hasn't signed in.
			return q.Updates(map[string]any{"observed": "inactive", "updated_at": time.Now()}).Error
		}); e != nil {
			return unresolved, fail("Course access state could not be saved; retry required")
		}
	}
	if o.Action == "resume" && matched == 0 {
		// A platform that removes enrollments on suspension (Kolibri) no
		// longer lists the resident's; resuming creates it again.
		sr, removes := c.(providers.SuspendRemoves)
		res, found := residentAccount(mapping, o.UserID, o.FacilityID)
		if !removes || !found {
			return unresolved, fail("Resident enrollment no longer found in this facility")
		}
		db.Model(&models.CourseOperation{}).Where("id=?", o.ID).Update("updated_at", time.Now())
		if e := w.applyEnrollment(ctx, o, p, c, res, sr.SuspendedEnrollment(res.ExternalUserID, o.CourseID), "active"); e != nil {
			return unresolved, e
		}
	}
	if failed != nil {
		return unresolved, failed
	}
	if o.Action == "suspend" && len(unchecked) > 0 {
		return unresolved, fail("Some residents' sign-in to the platform couldn't be checked, so their access isn't confirmed ended; retry required")
	}
	if unresolved > 0 {
		return unresolved, fail("Mapped enrollments processed; unmapped or ambiguous LMS enrollments remain unverified")
	}
	return 0, nil
}

// resumeAllowed reports whether a queued resume still applies: the seat,
// the course's approval at the resume's revision and the resident's access
// are unchanged. A database error is returned, so the resume is retried
// rather than cancelled.
func resumeAllowed(db *gorm.DB, o models.CourseOperation) (bool, error) {
	if problem, e := resumeSeatProblem(db, o.ProviderID, o.FacilityID, o.UserID); e != nil || problem != "" {
		return false, e
	}
	var p models.CoursePolicy
	if e := db.Where("provider_id=? AND facility_id=? AND course_id=? AND decision='approved' AND revision=?", o.ProviderID, o.FacilityID, o.CourseID, o.Revision).First(&p).Error; e != nil {
		if errors.Is(e, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, e
	}
	var n int64
	if e := db.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired='active'", o.ProviderID, o.FacilityID, o.CourseID, o.UserID).Count(&n).Error; e != nil {
		return false, e
	}
	return n > 0, nil
}

// stillResuming returns errSuperseded when a queued resume no longer
// applies, or the error that stopped resumeAllowed checking.
func stillResuming(db *gorm.DB, o models.CourseOperation) error {
	ok, e := resumeAllowed(db, o)
	if e != nil {
		return e
	}
	if !ok {
		return errSuperseded
	}
	return nil
}

// applyEnrollment serializes each remote change with policy changes. A
// withdrawal acknowledged after an in-flight resume always queues a later
// suspension, never a stale activation.
func (w *Worker) applyEnrollment(ctx context.Context, o models.CourseOperation, p models.Platform, c providers.Connector, res residentMapping, enrollment providers.Enrollment, desired string) error {
	return w.s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, o.ProviderID, o.FacilityID); e != nil {
			return fail("Could not lock course access state")
		}
		current, e := mappings(tx, o.ProviderID)
		if e != nil || len(current[enrollment.StudentID]) != 1 || current[enrollment.StudentID][0].UserID != res.UserID || current[enrollment.StudentID][0].FacilityID != o.FacilityID {
			return fail("Resident mapping changed; review and retry required")
		}
		if o.Action == "resume" {
			if e := stillResuming(tx, o); e != nil {
				return e
			}
		}
		if o.Action == "suspend" {
			var policy models.CoursePolicy
			if e := tx.Where("provider_id=? AND facility_id=? AND course_id=?", o.ProviderID, o.FacilityID, o.CourseID).First(&policy).Error; e != nil {
				return fail("Course policy could not be verified")
			}
			if policy.Decision == "approved" && policy.Revision > o.Revision {
				var n int64
				if tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=? AND desired='active'", o.ProviderID, o.FacilityID, enrollment.ID).Count(&n).Error != nil {
					return fail("Resident assignment could not be verified")
				}
				if n > 0 {
					return nil
				}
			}
		}
		row := models.CourseAssignment{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: res.UserID, EnrollmentID: enrollment.ID, Desired: desired, Observed: enrollment.State, UpdatedAt: time.Now()}
		if e := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "enrollment_id"}}, DoUpdates: clause.AssignmentColumns([]string{"desired", "observed", "updated_at"})}).Create(&row).Error; e != nil {
			return fail("Could not save enrollment request")
		}
		if enrollment.State != desired {
			if e := require(c, providers.OpChangeEnrollmentState); e != nil {
				return e
			}
			result, e := c.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: enrollment.StudentID, CourseID: o.CourseID, EnrollmentID: enrollment.ID, State: desired})
			if e != nil {
				return providerFailed(providers.OpChangeEnrollmentState, e, "LMS suspension or resume failed; retry required")
			}
			enrollment = result
		}
		if enrollment.State != desired {
			return fail("LMS enrollment state not confirmed")
		}
		if e := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=?", o.ProviderID, o.FacilityID, enrollment.ID).Updates(map[string]any{"observed": enrollment.State, "updated_at": time.Now()}).Error; e != nil {
			return fail("LMS result could not be saved; reconciliation required")
		}
		return tx.Create(&models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: res.UserID, ActorID: o.ActorID, Action: desired + "_verified"}).Error
	})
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
		return w.applyEnrollment(ctx, o, p, c, residentMapping{ExternalUserID: m.ExternalUserID, UserID: o.UserID, FacilityID: o.FacilityID}, enrollment, "active")
	}
	return w.s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, o.ProviderID, o.FacilityID); e != nil {
			return fail("Could not lock course access state")
		}
		if e := stillResuming(tx, o); e != nil {
			return e
		}
		r := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND enrollment_id=?", o.ProviderID, o.FacilityID, o.CourseID, o.UserID, awaitingEnrollmentID(o.CourseID, o.UserID)).Updates(map[string]any{"observed": observedAwaitingSignIn, "updated_at": time.Now()})
		if r.Error != nil {
			return fail("Course access state could not be saved; retry required")
		}
		if r.RowsAffected == 0 {
			return fail("Resident enrollment no longer found in this facility")
		}
		return tx.Create(&models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: o.UserID, ActorID: o.ActorID, Action: "resumed_awaiting_sign_in"}).Error
	})
}
