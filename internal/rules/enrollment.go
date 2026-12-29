// Package rules decides what may happen to residents' access: seats, terms,
// approvals, restrictions, suspensions and resumes. The database package
// runs the queries, under the locks it takes; each rule here reads with
// them, decides, and writes the result in the same transaction.
package rules

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// enrollmentGate is every check an enrollment repeats under the scope lock:
// active resident, approved course, enabled allocation with a current
// subscription and term, verified restrictions, and a seat, which it reserves
// when the resident has none.
func enrollmentGate(q *database.Queries, provider, f, user, actor uint, course string) (models.Resident, models.Seat, error) {
	var st models.Seat
	res, found, err := q.ActiveResident(user, f)
	if err != nil {
		return res, st, err
	}
	if !found {
		return res, st, database.NotFound("active resident")
	}
	policy, found, err := q.CoursePolicy(provider, f, course, false)
	if err != nil {
		return res, st, err
	}
	if !found || policy.Decision != "approved" {
		return res, st, database.Refuse(database.ErrCourseNotApproved)
	}
	a, found, err := q.Allocation(provider, f, true)
	if err != nil {
		return res, st, err
	}
	if !found {
		return res, st, database.Refuse(database.ErrAllocationRequired)
	}
	if _, err := restrictionRole(q, provider, f); err != nil {
		return res, st, err
	}
	today, err := facilityToday(q, f)
	if err != nil {
		return res, st, err
	}
	if err := checkSubscription(q, a, today); err != nil {
		return res, st, err
	}
	if a.StartsAt != nil && !models.InTerm(a.StartsAt, a.EndsAt, today) {
		return res, st, database.Refuse(database.ErrLicenseTermInactive)
	}
	if st, _, err = q.Seat(a.ID, res.ID); err != nil {
		return res, st, err
	}
	if st.Status == "ending" {
		return res, st, database.Refuse(database.ErrSeatEnding)
	}
	// A consumed seat (one resident per seat) stays this resident's and stays
	// counted, so enrolling them again reopens it without using another.
	if st.Status == "consumed" {
		st.Status = "reserved"
		st.ActorID = actor
		st.UpdatedAt = time.Now()
		if err := q.SaveSeat(&st); err != nil {
			return res, st, err
		}
	}
	if st.ID == 0 || st.Status == "released" {
		used, err := q.CountSeats(a.ID, false)
		if err != nil {
			return res, st, err
		}
		if used >= int64(a.Quantity) {
			return res, st, database.Refuse(database.ErrNoSeatsLeft)
		}
		st.AllocationID = a.ID
		st.UserID = res.ID
		st.Status = "reserved"
		st.ActorID = actor
		st.UpdatedAt = time.Now()
		if err := q.SaveSeat(&st); err != nil {
			return res, st, err
		}
	}
	return res, st, nil
}

// latestAssignment is the resident's newest assignment to the course, a
// zero one when they have none.
func latestAssignment(q *database.Queries, provider, f, user uint, course string) (models.CourseAssignment, error) {
	rows, err := q.Assignments(database.AssignmentSel{Provider: provider, Facility: f, User: user, Course: course})
	if err != nil || len(rows) == 0 {
		return models.CourseAssignment{}, err
	}
	return rows[0], nil
}

// enrollmentBlocked refuses an enrollment while the resident's earlier
// access to the course is still closing. A withdrawal still running or
// failed doesn't block: it's from an older approval than the one the
// course has now, and it skips residents whose access is wanted again.
func enrollmentBlocked(q *database.Queries, provider, f, user uint, course string) error {
	existing, err := latestAssignment(q, provider, f, user, course)
	if err != nil {
		return err
	}
	if existing.ID != 0 && existing.Desired != "active" && existing.Observed != "inactive" {
		return database.Refuse(database.ErrEarlierAccessClosing)
	}
	return nil
}

// ReserveEnrollmentSeat checks an enrollment can go ahead and reserves the
// resident's seat. It returns the seat's status before, so a failed
// enrollment can give the seat back.
func ReserveEnrollmentSeat(ctx context.Context, db *database.DB, provider, f, user, actor uint, course string) (string, error) {
	var prior string
	err := db.InScope(ctx, provider, f, func(q *database.Queries) error {
		// Refusals the platform step would make are made before a seat is
		// reserved.
		if err := enrollmentBlocked(q, provider, f, user, course); err != nil {
			return err
		}
		var err error
		if prior, err = q.SeatStatus(provider, f, user); err != nil {
			return err
		}
		_, _, err = enrollmentGate(q, provider, f, user, actor, course)
		return err
	})
	return prior, err
}

// GiveBackSeat returns the seat a failed enrollment reserved to the status it
// had before (a consumed seat stays consumed), unless the resident has
// access through another course by now. A seat that was already reserved may
// be another request's, so it's left alone.
func GiveBackSeat(ctx context.Context, db *database.DB, provider, f, user uint, prior string) error {
	if prior == "active" || prior == "reserved" {
		return nil
	}
	back := "released"
	if prior == "consumed" {
		back = "consumed"
	}
	return db.InScope(ctx, provider, f, func(q *database.Queries) error {
		active, err := q.CountAssignments(database.AssignmentSel{Provider: provider, Facility: f, User: user, Desired: "active"})
		if err != nil || active > 0 {
			return err
		}
		return q.SetReservedSeatStatus(provider, f, user, back)
	})
}

// EnrollmentPlan is what an enrollment's platform call needs: the
// resident's latest assignment to the course, their account, and the
// restriction reference to enroll under.
type EnrollmentPlan struct {
	Existing models.CourseAssignment
	Account  models.UserMapping
	Linked   bool
	Role     string
}

// PrepareEnrollment repeats the enrollment's checks just before the platform
// call and reads what the call needs.
func PrepareEnrollment(ctx context.Context, db *database.DB, provider, f, user, actor uint, course string) (EnrollmentPlan, error) {
	var plan EnrollmentPlan
	err := db.InScope(ctx, provider, f, func(q *database.Queries) error {
		if _, _, err := enrollmentGate(q, provider, f, user, actor, course); err != nil {
			return err
		}
		if err := enrollmentBlocked(q, provider, f, user, course); err != nil {
			return err
		}
		var err error
		if plan.Existing, err = latestAssignment(q, provider, f, user, course); err != nil {
			return err
		}
		if plan.Account, plan.Linked, err = residentAccount(q, provider, user); err != nil {
			return err
		}
		plan.Role, err = restrictionRole(q, provider, f)
		return err
	})
	return plan, err
}

// RecordEnrollment records the enrollment the platform made for req, under
// the restriction role the call used: the assignment, the active seat and
// the request's success with message. When the enrollment's checks now
// refuse, because something changed while the platform call ran (the
// course withdrawn, access ended, the allocation or term, the resident, or
// the restriction role), the enrollment is recorded all the same, as no
// longer wanted, a suspension is queued to close it, and the refusal is
// returned wrapped in database.ErrEnrolledThenRefused.
func RecordEnrollment(ctx context.Context, db *database.DB, req *models.EnrollmentRequest, actor uint, role, enrollmentID, observed, message string) error {
	provider, f, user, course := req.ProviderID, req.FacilityID, req.UserID, req.CourseID
	var refused database.DBError
	err := db.InScope(ctx, provider, f, func(q *database.Queries) error {
		var st models.Seat
		// A savepoint, so a refusal undoes only the checks' own changes.
		err := q.Savepoint(func(q *database.Queries) error {
			var err error
			if _, st, err = enrollmentGate(q, provider, f, user, actor, course); err != nil {
				return err
			}
			if err := enrollmentBlocked(q, provider, f, user, course); err != nil {
				return err
			}
			// Restrictions applied while the call ran may have verified
			// another role; this enrollment has the old one.
			current, err := restrictionRole(q, provider, f)
			if err != nil {
				return err
			}
			if current != role {
				return database.Refuse(database.ErrRestrictionsChanged)
			}
			return nil
		})
		desired := "active"
		if err != nil {
			if !errors.As(err, &refused) || refused.Status >= http.StatusInternalServerError {
				return err
			}
			desired = "inactive"
		}
		// One assignment per resident and course: an earlier one under
		// another enrollment ID (a placeholder awaiting first sign-in, or a
		// Canvas enrollment replaced since) is superseded.
		if err := q.DeleteOtherAssignments(provider, f, user, course, enrollmentID); err != nil {
			return err
		}
		assignment := models.CourseAssignment{ProviderID: provider, FacilityID: f, CourseID: course, UserID: user, EnrollmentID: enrollmentID, Desired: desired, Observed: observed, UpdatedAt: time.Now()}
		if err := q.RecordAssignment(&assignment); err != nil {
			return err
		}
		if desired != "active" {
			return queueResidentSuspend(q, provider, f, actor, user, course)
		}
		st.Status = "active"
		st.UpdatedAt = time.Now()
		if err := q.SaveSeat(&st); err != nil {
			return err
		}
		req.Status = "succeeded"
		req.Message = message
		req.EnrollmentID = enrollmentID
		req.ActorID = actor
		req.UpdatedAt = time.Now()
		return q.SaveEnrollmentRequest(req)
	})
	if err != nil {
		return err
	}
	if refused.InternalErr != nil {
		return fmt.Errorf("%w: %w", database.ErrEnrolledThenRefused, refused)
	}
	return nil
}

// queueResidentSuspend queues closing one resident's enrollment in the
// course, made at the platform while a check came to refuse it. A withdrawn
// course's own suspension already covers everyone in it. Each gets a key of
// its own, as a resume does: an earlier one may have finished already.
func queueResidentSuspend(q *database.Queries, provider, facility, actor, user uint, course string) error {
	p, _, err := q.CoursePolicy(provider, facility, course, false)
	if err != nil {
		return err
	}
	if p.Decision == "withdrawn" {
		return nil
	}
	return q.CreateOperation(&models.CourseOperation{Key: fmt.Sprintf("suspend/%d/%d", user, time.Now().UnixNano()), ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, Action: "suspend", Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()})
}
