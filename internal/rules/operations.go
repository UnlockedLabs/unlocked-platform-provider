package rules

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// resumeAllowed reports whether a queued resume still applies: the seat,
// the course's approval at the resume's revision and the resident's access
// are unchanged. A database error is returned, so the resume is retried
// rather than cancelled.
func resumeAllowed(q *database.Queries, o models.CourseOperation) (bool, error) {
	if err := checkResumeSeat(q, o.ProviderID, o.FacilityID, o.UserID); err != nil {
		if errors.Is(err, database.ErrNoActiveSeat) || errors.Is(err, database.ErrSeatOutsideTerm) {
			return false, nil
		}
		return false, err
	}
	p, found, err := q.CoursePolicy(o.ProviderID, o.FacilityID, o.CourseID, false)
	if err != nil {
		return false, err
	}
	if !found || p.Decision != "approved" || p.Revision != o.Revision {
		return false, nil
	}
	n, err := q.CountAssignments(database.AssignmentSel{Provider: o.ProviderID, Facility: o.FacilityID, Course: o.CourseID, User: o.UserID, Desired: "active"})
	return n > 0, err
}

// stillResuming refuses with ErrSuperseded when a queued resume no longer
// applies, or the error that stopped resumeAllowed checking.
func stillResuming(q *database.Queries, o models.CourseOperation) error {
	ok, err := resumeAllowed(q, o)
	if err != nil {
		return err
	}
	if !ok {
		return database.Refuse(database.ErrSuperseded)
	}
	return nil
}

// CheckResumeStillApplies is stillResuming outside a transaction.
func CheckResumeStillApplies(ctx context.Context, db *database.DB, o models.CourseOperation) error {
	return stillResuming(db.Read(ctx), o)
}

// EnrollmentChange is one resident's enrollment an operation suspends or
// resumes: the resident and their platform account, the enrollment and its
// state as the platform listed it, and the state the operation wants.
type EnrollmentChange struct {
	User         uint
	StudentID    string
	EnrollmentID string
	Observed     string
	Desired      string
}

// PrepareEnrollmentChange checks, before the platform call, that the
// operation still applies to the enrollment and records the assignment the
// operation wants. apply is false when a later approval keeps the resident's
// access, so the platform is left as it is, or when the platform already has
// the enrollment as wanted and it's recorded so, so nothing is written.
// Platform changes are serialized with policy changes: a withdrawal
// acknowledged after an in-flight resume always queues a later suspension,
// never a stale activation.
func PrepareEnrollmentChange(ctx context.Context, db *database.DB, o models.CourseOperation, ch EnrollmentChange) (apply bool, err error) {
	err = db.InScope(ctx, o.ProviderID, o.FacilityID, func(q *database.Queries) error {
		m, err := q.AccountMappings(o.ProviderID, ch.StudentID)
		if err != nil {
			return err
		}
		if len(m) != 1 || m[0].UserID != ch.User || m[0].FacilityID != o.FacilityID {
			return database.Refuse(database.ErrMappingChanged)
		}
		enrollment := database.AssignmentSel{Provider: o.ProviderID, Facility: o.FacilityID, EnrollmentID: ch.EnrollmentID}
		switch o.Action {
		case "resume":
			if err := stillResuming(q, o); err != nil {
				return err
			}
		case "suspend":
			policy, found, err := q.CoursePolicy(o.ProviderID, o.FacilityID, o.CourseID, false)
			if err != nil {
				return err
			}
			if !found {
				return database.NotFound("course decision")
			}
			if keepsAccess, err := laterApprovalKeeps(q, policy, o, enrollment); err != nil || keepsAccess {
				return err
			}
		}
		// Already recorded as the platform has it and as wanted: nothing
		// to change, record or verify again, as on most re-checks.
		if ch.Observed == ch.Desired {
			same := enrollment
			same.Course, same.User, same.Desired, same.Observed = o.CourseID, ch.User, ch.Desired, ch.Observed
			if n, err := q.CountAssignments(same); err != nil || n > 0 {
				return err
			}
		}
		row := models.CourseAssignment{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: ch.User, EnrollmentID: ch.EnrollmentID, Desired: ch.Desired, Observed: ch.Observed, UpdatedAt: time.Now()}
		if err := q.SetAssignment(&row); err != nil {
			return err
		}
		apply = true
		return nil
	})
	return apply, err
}

// laterApprovalKeeps reports whether a suspension queued under an older
// revision of the course's decision should leave the enrollment alone: the
// course was approved again since and the resident's access is wanted.
func laterApprovalKeeps(q *database.Queries, policy models.CoursePolicy, o models.CourseOperation, enrollment database.AssignmentSel) (bool, error) {
	if policy.Decision != "approved" || policy.Revision <= o.Revision {
		return false, nil
	}
	wanted := enrollment
	wanted.Desired = "active"
	n, err := q.CountAssignments(wanted)
	return n > 0, err
}

// RecordEnrollmentChange records the enrollment's state as the platform
// now has it, after the platform call, with its verified event. When the
// platform replaced the enrollment (Canvas converting one under another
// role), the assignment moves from previousID to enrollmentID, so the old
// enrollment, concluded there, isn't left recorded as wanted. A resume
// that stopped applying while the call ran is recorded all the same, since
// the platform has made the change, as no longer wanted with a suspension
// queued to close it, and ErrSuperseded is returned.
func RecordEnrollmentChange(ctx context.Context, db *database.DB, o models.CourseOperation, user uint, previousID, enrollmentID, observed string) error {
	superseded := false
	err := db.InScope(ctx, o.ProviderID, o.FacilityID, func(q *database.Queries) error {
		if o.Action == "resume" {
			ok, err := resumeAllowed(q, o)
			if err != nil {
				return err
			}
			superseded = !ok
		}
		if previousID != enrollmentID {
			if err := replaceAssignment(q, o, user, previousID, enrollmentID); err != nil {
				return err
			}
		}
		enrollment := database.AssignmentSel{Provider: o.ProviderID, Facility: o.FacilityID, EnrollmentID: enrollmentID}
		if err := q.SetAssignments(enrollment, "", observed); err != nil {
			return err
		}
		if err := q.AddEvent(models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: user, ActorID: o.ActorID, Action: observed + "_verified"}); err != nil {
			return err
		}
		if !superseded {
			return nil
		}
		if err := q.SetAssignments(enrollment, "inactive", ""); err != nil {
			return err
		}
		return queueResidentSuspend(q, o.ProviderID, o.FacilityID, o.ActorID, user, o.CourseID)
	})
	if err != nil {
		return err
	}
	if superseded {
		return database.Refuse(database.ErrSuperseded)
	}
	return nil
}

// replaceAssignment moves the resident's assignment from enrollment previous
// to its replacement, keeping what's wanted of it. An assignment already
// recorded under the replacement is stale and goes.
func replaceAssignment(q *database.Queries, o models.CourseOperation, user uint, previous, replacement string) error {
	if err := q.DeleteAssignment(o.ProviderID, o.FacilityID, replacement); err != nil {
		return err
	}
	moved, err := q.RenameEnrollment(o.ProviderID, o.FacilityID, previous, replacement)
	if err != nil || moved {
		return err
	}
	return q.CreateAssignment(&models.CourseAssignment{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: user, EnrollmentID: replacement, Desired: "active", UpdatedAt: time.Now()})
}

// ResumeAwaitingSignIn returns a resident without a platform account to
// awaiting their first sign-in, which gives them the course again.
func ResumeAwaitingSignIn(ctx context.Context, db *database.DB, o models.CourseOperation) error {
	return db.InScope(ctx, o.ProviderID, o.FacilityID, func(q *database.Queries) error {
		if err := stillResuming(q, o); err != nil {
			return err
		}
		placeholder := database.AssignmentSel{Provider: o.ProviderID, Facility: o.FacilityID, Course: o.CourseID, User: o.UserID, EnrollmentID: database.AwaitingEnrollmentID(o.CourseID, o.UserID)}
		if n, err := q.CountAssignments(placeholder); err != nil {
			return err
		} else if n == 0 {
			return database.Refuse(database.ErrAssignmentGone)
		}
		if err := q.SetAssignments(placeholder, "", database.ObservedAwaitingSignIn); err != nil {
			return err
		}
		return q.AddEvent(models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: o.UserID, ActorID: o.ActorID, Action: "resumed_awaiting_sign_in"})
	})
}

// OperationAttempts is how many times the worker tries an operation before
// leaving it failed for staff to retry.
const OperationAttempts = 5

// operationOrder runs resumes and role moves first, as they give residents
// access, then other new work, and the sweep's re-checks of withdrawn
// courses last, so a backlog of them never holds up a resident's access.
var operationOrder = database.ClaimOrder{MaxAttempts: OperationAttempts, First: []string{"resume", "move_role"}, RechecksLast: true}

// ClaimOperation claims the next operation due, pending or failed with
// retries left. claimed is false when none is due.
func ClaimOperation(ctx context.Context, db *database.DB) (models.CourseOperation, bool, error) {
	return db.ClaimCourseOperation(ctx, operationOrder)
}

// FinishOperation records a running operation's outcome. A failure is
// tried again after a minute per attempt made, unless retry is false: then
// its remaining attempts are spent and it waits for staff.
func FinishOperation(ctx context.Context, db *database.DB, o models.CourseOperation, status, message string, unresolved int, retry bool) error {
	attempts := o.Attempts
	if !retry {
		attempts = max(attempts, OperationAttempts)
	}
	return db.FinishCourseOperation(ctx, o.ID, database.Outcome{
		Status: status, Message: message, Unresolved: unresolved,
		NextAt: time.Now().Add(time.Duration(o.Attempts) * time.Minute), Attempts: attempts,
	})
}

// RecheckWithdrawnCourses queues again, as a re-check, each withdrawn
// course's suspension at its current revision last finished before before,
// so enrollments made at the platform since are found. One that failed with
// no retries left is queued again too: it still closes the enrollments it
// can. Older revisions' suspensions are left alone: the current one covers
// the course.
func RecheckWithdrawnCourses(ctx context.Context, db *database.DB, before time.Time) error {
	q := db.Read(ctx)
	ops, err := q.WithdrawnCourseSuspensions(before)
	if err != nil {
		return err
	}
	for _, o := range ops {
		if o.Status == "confirmed" || o.Status == "failed" && o.Attempts >= OperationAttempts {
			if err := q.RequeueRecheck(o); err != nil {
				return err
			}
		}
	}
	return nil
}

// ResidentKeepsOtherAccess reports whether switching the resident's
// platform account off would take more than the operation's course: one of
// courses, those the account still has, is approved at the facility, or
// another of the resident's courses on the platform is still wanted, such
// as one awaiting their sign-in.
func ResidentKeepsOtherAccess(ctx context.Context, db *database.DB, o models.CourseOperation, user uint, courses []string) (bool, error) {
	q := db.Read(ctx)
	if len(courses) > 0 {
		n, err := q.CountApprovedCourses(o.ProviderID, o.FacilityID, courses, o.CourseID)
		if err != nil || n > 0 {
			return n > 0, err
		}
	}
	n, err := q.CountWantedAssignments(o.ProviderID, user, o.CourseID)
	return n > 0, err
}

// EndAwaitingSignIn records a suspension's assignments still awaiting first
// sign-in as inactive, except those of unchecked residents: never created at
// the platform, since the resident hasn't signed in.
func EndAwaitingSignIn(ctx context.Context, db *database.DB, o models.CourseOperation, unchecked []uint) error {
	return db.InScope(ctx, o.ProviderID, o.FacilityID, func(q *database.Queries) error {
		sel := database.AssignmentSel{Provider: o.ProviderID, Facility: o.FacilityID, User: o.UserID, Course: o.CourseID, Desired: "inactive", Observed: database.ObservedAwaitingSignIn}
		rows, err := q.Assignments(sel)
		if err != nil {
			return err
		}
		sel.EnrollmentIDs = []string{}
		for _, a := range rows {
			if !slices.Contains(unchecked, a.UserID) {
				sel.EnrollmentIDs = append(sel.EnrollmentIDs, a.EnrollmentID)
			}
		}
		if len(sel.EnrollmentIDs) == 0 {
			return nil
		}
		return q.SetAssignments(sel, "", "inactive")
	})
}
