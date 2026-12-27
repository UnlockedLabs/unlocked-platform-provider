package rules

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// SaveCourseDecision records an approval or withdrawal. Withdrawal marks the
// course's assignments inactive and queues a suspension.
func SaveCourseDecision(ctx context.Context, db *database.DB, provider, facility, actor uint, course, decision string) error {
	if decision != "approved" && decision != "withdrawn" {
		return database.Refuse(database.ErrInvalidDecision)
	}
	return saveCourseDecision(ctx, db, provider, facility, actor, course, decision, false)
}

// WithdrawUndecidedCourse withdraws a course found on an enforced platform,
// as SaveCourseDecision does, but only while it has no decision: one saved
// since the caller looked, such as an approval, is kept.
func WithdrawUndecidedCourse(ctx context.Context, db *database.DB, provider, facility, actor uint, course string) error {
	return saveCourseDecision(ctx, db, provider, facility, actor, course, "withdrawn", true)
}

func saveCourseDecision(ctx context.Context, db *database.DB, provider, facility, actor uint, course, decision string, onlyIfNone bool) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		p, found, err := q.CoursePolicy(provider, facility, course, true)
		if err != nil {
			return err
		}
		if found && (p.Decision == decision || onlyIfNone) {
			return nil
		}
		p = models.CoursePolicy{ProviderID: provider, FacilityID: facility, CourseID: course, Decision: decision, ActorID: actor, Revision: p.Revision + 1, UpdatedAt: time.Now()}
		if err := q.SaveCoursePolicy(&p); err != nil {
			return err
		}
		if err := q.AddEvent(models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: course, ActorID: actor, Action: decision}); err != nil {
			return err
		}
		if decision != "withdrawn" {
			return nil
		}
		if err := q.SetAssignments(database.AssignmentSel{Provider: provider, Facility: facility, Course: course}, "inactive", ""); err != nil {
			return err
		}
		return queueCourseSuspend(q, p, actor)
	})
}

// queueCourseSuspend queues suspending everyone in the withdrawn course, once
// per revision of its decision.
func queueCourseSuspend(q *database.Queries, p models.CoursePolicy, actor uint) error {
	return q.QueueOperation(&models.CourseOperation{Key: database.OperationKey(p, "suspend", 0), ProviderID: p.ProviderID, FacilityID: p.FacilityID, CourseID: p.CourseID, Action: "suspend", Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()})
}

// ResumeCourseAccess queues reactivation of a resident's confirmed-suspended
// enrollment.
func ResumeCourseAccess(ctx context.Context, db *database.DB, provider, facility, actor, user uint, course string) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		if _, err := restrictionRole(q, provider, facility); err != nil {
			return err
		}
		if err := checkResumeSeat(q, provider, facility, user); err != nil {
			return err
		}
		p, found, err := q.CoursePolicy(provider, facility, course, true)
		if err != nil {
			return err
		}
		if !found || p.Decision != "approved" {
			return database.Refuse(database.ErrCourseNotApproved)
		}
		if _, found, err := q.Resident(user, facility, database.AtFacility); err != nil {
			return err
		} else if !found {
			return database.Refuse(database.ErrResidentOutsideFacility)
		}
		mine := database.AssignmentSel{Provider: provider, Facility: facility, Course: course, User: user}
		suspended := mine
		suspended.Observed = "inactive"
		if n, err := q.CountAssignments(suspended); err != nil {
			return err
		} else if n == 0 {
			return database.Refuse(database.ErrNoSuspendedEnrollment)
		}
		if err := q.SetAssignments(mine, "active", ""); err != nil {
			return err
		}
		if err := q.AddEvent(models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, ActorID: actor, Action: "resume_requested"}); err != nil {
			return err
		}
		// A resume after a later suspension needs a fresh durable request.
		return q.CreateOperation(&models.CourseOperation{Key: fmt.Sprintf("resume/%d/%d", user, time.Now().UnixNano()), ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, Action: "resume", Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()})
	})
}

// RetryCourseOperation queues a failed operation again.
func RetryCourseOperation(ctx context.Context, db *database.DB, provider, facility, actor, id uint) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		o, found, err := q.FailedOperation(provider, facility, id)
		if err != nil {
			return err
		}
		if !found {
			return database.NotFound("failed operation")
		}
		if err := q.AddEvent(models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: o.CourseID, UserID: o.UserID, ActorID: actor, Action: "operation_retry"}); err != nil {
			return err
		}
		// Only while still failed: the worker may have claimed it since.
		if requeued, err := q.RequeueFailedOperation(o.ID, actor); err != nil {
			return err
		} else if !requeued {
			return database.Refuse(database.ErrOperationRetrying)
		}
		return nil
	})
}

// DismissCourseOperation stops a failed operation for one resident that
// staff have given up on. note says why on its row; the platform is left as
// it is, and so is the record of it, unless another operation of the same
// kind is queued: a dismissed resume returns the resident's course to
// suspended, so it can be resumed again, and a dismissed suspension to
// wanted, so it can be enrolled or suspended again. A dismissed move to the
// restriction role ends the resident's access to that course instead, since
// the enrollment it couldn't move is unrestricted; launch waits until it's
// closed. A course-wide suspension can't be dismissed: the sweep re-checks a
// withdrawn course only through it.
func DismissCourseOperation(ctx context.Context, db *database.DB, provider, facility, actor, id uint, note string) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		o, found, err := q.FailedOperation(provider, facility, id)
		if err != nil {
			return err
		}
		if !found {
			return database.NotFound("failed operation")
		}
		if o.UserID == 0 {
			return database.Refuse(database.ErrDismissCourseWide)
		}
		if err := q.AddEvent(models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: o.CourseID, UserID: o.UserID, ActorID: actor, Action: "operation_dismissed"}); err != nil {
			return err
		}
		// Only while still failed: the worker may have claimed it since.
		if cancelled, err := q.CancelFailedOperation(o.ID, actor, note); err != nil {
			return err
		} else if !cancelled {
			return database.Refuse(database.ErrOperationRetrying)
		}
		if o.Action == "move_role" {
			return closeUnmovedEnrollment(q, o, actor)
		}
		if o.Action != "resume" && o.Action != "suspend" {
			return nil
		}
		queued, err := q.CountOpenOperations(provider, facility, o.UserID, o.CourseID, o.Action, o.ID)
		if err != nil || queued > 0 {
			return err
		}
		mine := database.AssignmentSel{Provider: provider, Facility: facility, Course: o.CourseID, User: o.UserID}
		if o.Action == "resume" {
			mine.Desired, mine.Observed = "active", "inactive"
			return q.SetAssignments(mine, "inactive", "")
		}
		// The platform kept the enrollment the suspension was to close.
		mine.Desired = "inactive"
		for _, kept := range []string{"active", "invited"} {
			mine.Observed = kept
			if err := q.SetAssignments(mine, "active", ""); err != nil {
				return err
			}
		}
		// It may have been made under a restriction role replaced since
		// (RecordEnrollment refuses those), and the apply that replaced it
		// moved only the enrollments wanted active then. So it's moved to
		// the current role; one already under it is left as it is.
		policy, found, err := q.ResidentPolicyAt(provider, facility)
		if err != nil || !found || policy.Status != "verified" || policy.RoleID == "" {
			return err
		}
		mine.Desired, mine.Observed = "", ""
		_, err = queueRoleMoves(q, mine, actor, policy.RoleID, fmt.Sprintf("dismissed/%d", o.ID))
		return err
	})
}

// closeUnmovedEnrollment ends the resident's access to the course of a role
// move staff dismissed and queues closing their enrollment there. Until that
// suspension is confirmed it counts as a role move (CountRoleMoves), so the
// resident can't launch into the unrestricted enrollment meanwhile.
func closeUnmovedEnrollment(q *database.Queries, o models.CourseOperation, actor uint) error {
	mine := database.AssignmentSel{Provider: o.ProviderID, Facility: o.FacilityID, Course: o.CourseID, User: o.UserID, Desired: "active"}
	if err := q.SetAssignments(mine, "inactive", ""); err != nil {
		return err
	}
	if err := q.CancelRoleMoves(o.ProviderID, o.FacilityID, o.UserID, o.CourseID, "Dismissed with the failed move to the resident role."); err != nil {
		return err
	}
	p, _, err := q.CoursePolicy(o.ProviderID, o.FacilityID, o.CourseID, false)
	if err != nil {
		return err
	}
	return q.CreateOperation(&models.CourseOperation{Key: fmt.Sprintf("%s%d/%d", database.UnmovedKeyPrefix, o.UserID, time.Now().UnixNano()), ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: o.UserID, Action: "suspend", Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()})
}

// recordEnrollment records a resident's enrollment made at the platform
// outside UnlockEd, unless it's recorded already, and reports whether it's
// a new active one, which a verified restriction role doesn't reach until
// it's moved to it.
func recordEnrollment(q *database.Queries, provider, facility, user uint, course string, e ReviewedEnrollment) (bool, error) {
	desired := "inactive"
	if e.State == "active" {
		desired = "active"
	}
	a := models.CourseAssignment{ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, EnrollmentID: e.ID, Desired: desired, Observed: e.State, UpdatedAt: time.Now()}
	if err := q.AddAssignment(&a); err != nil {
		return false, err
	}
	return a.ID != 0 && desired == "active", nil
}

// recordLinkedEnrollments records, while enforcement is on, the enrollments
// in approved courses of an account just linked to the resident, as turning
// enforcement on records existing ones, and queues moving the active ones
// to the restriction role, if it's verified. enrollments are the account's,
// keyed by course, read from the platform before the link.
func recordLinkedEnrollments(q *database.Queries, m *models.UserMapping, facility uint, enrollments map[string][]ReviewedEnrollment) error {
	provider := m.ProviderPlatformID
	setting, err := q.CourseSetting(provider, facility)
	if err != nil || !setting.Enabled {
		return err
	}
	var recorded []string
	for _, course := range slices.Sorted(maps.Keys(enrollments)) {
		p, found, err := q.CoursePolicy(provider, facility, course, false)
		if err != nil {
			return err
		}
		if !found || p.Decision != "approved" {
			continue
		}
		for _, e := range enrollments[course] {
			if e.StudentID != m.ExternalUserID {
				continue
			}
			moves, err := recordEnrollment(q, provider, facility, m.UserID, course, e)
			if err != nil {
				return err
			}
			if moves {
				recorded = append(recorded, e.ID)
			}
		}
	}
	policy, found, err := q.ResidentPolicyAt(provider, facility)
	if err != nil || !found || policy.Status != "verified" || policy.RoleID == "" || len(recorded) == 0 {
		return err
	}
	actor := uint(0)
	if m.CreateUserID != nil {
		actor = *m.CreateUserID
	}
	// A key of their own: the resident's earlier account may have had a
	// move in the same course.
	_, err = queueRoleMoves(q, database.AssignmentSel{Provider: provider, Facility: facility, EnrollmentIDs: recorded}, actor, policy.RoleID, fmt.Sprintf("linked/%d", time.Now().UnixNano()))
	return err
}

// ReviewedCourse is a course as an enforcement review saw it: its decision
// and revision, and the platform's enrollments in it.
type ReviewedCourse struct {
	ID          string
	Decision    string
	Revision    int
	Enrollments []ReviewedEnrollment
}

type ReviewedEnrollment struct {
	ID        string
	StudentID string
	State     string
}

// EnableEnforcement turns on enforcement from a review the caller read from
// the platform beforehand: unreviewed courses are withdrawn and suspended,
// and the reviewed enrollments of approved courses are recorded. A course
// decided since the review is refused.
func EnableEnforcement(ctx context.Context, db *database.DB, provider, facility, actor uint, courses []ReviewedCourse) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		before, err := q.CourseSetting(provider, facility)
		if err != nil {
			return err
		}
		if before.Enabled {
			return database.Refuse(database.ErrEnforcementEnabled)
		}
		for _, c := range courses {
			current, _, err := q.CoursePolicy(provider, facility, c.ID, false)
			if err != nil {
				return err
			}
			if current.Revision != c.Revision {
				return database.Refuse(database.ErrApprovalsChanged)
			}
			if c.Decision == "approved" {
				continue
			}
			current = models.CoursePolicy{ProviderID: provider, FacilityID: facility, CourseID: c.ID, Decision: "withdrawn", Revision: current.Revision + 1, ActorID: actor, UpdatedAt: time.Now()}
			if err := q.SaveCoursePolicy(&current); err != nil {
				return err
			}
			if err := queueCourseSuspend(q, current, actor); err != nil {
				return err
			}
		}
		mapping, err := q.ResidentMappings(provider)
		if err != nil {
			return err
		}
		// The active enrollments recorded here, which a verified role
		// doesn't reach until they're moved to it.
		recorded := []string{}
		for _, c := range courses {
			if c.Decision != "approved" {
				continue
			}
			for _, enrollment := range c.Enrollments {
				m := mapping[enrollment.StudentID]
				if len(m) != 1 || m[0].FacilityID != facility {
					continue
				}
				moves, err := recordEnrollment(q, provider, facility, m[0].UserID, c.ID, enrollment)
				if err != nil {
					return err
				}
				if moves {
					recorded = append(recorded, enrollment.ID)
				}
			}
		}
		policy, found, err := q.ResidentPolicyAt(provider, facility)
		if err != nil {
			return err
		}
		if found && policy.Status == "verified" && policy.RoleID != "" && len(recorded) > 0 {
			if _, err := queueRoleMoves(q, database.AssignmentSel{Provider: provider, Facility: facility, EnrollmentIDs: recorded}, actor, policy.RoleID, ""); err != nil {
				return err
			}
		}
		if err := q.SaveCourseSetting(&models.CourseSetting{ProviderID: provider, FacilityID: facility, Enabled: true, ActorID: actor, UpdatedAt: time.Now()}); err != nil {
			return err
		}
		return q.AddEvent(models.CourseEvent{ProviderID: provider, FacilityID: facility, ActorID: actor, Action: "enforcement_enabled"})
	})
}
