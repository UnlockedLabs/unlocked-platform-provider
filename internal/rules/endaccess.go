package rules

import (
	"context"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// EndReason says why access is ending: an administrator's End access, or the
// worker's sweep for a resident core deleted or moved to another facility.
type EndReason int

const (
	EndByAdmin EndReason = iota
	EndDeleted
	EndMoved
)

// Scope is where ending access looks for the resident: at the facility for
// End access, wherever core has them now when moved, and even deleted when
// deleted, since they may have been moved first.
func (why EndReason) Scope() database.ResidentScope {
	switch why {
	case EndDeleted:
		return database.AnyFacilityOrDeleted
	case EndMoved:
		return database.AnyFacility
	}
	return database.AtFacility
}

// StartEndAccess marks the resident's seat ending and their assignments no
// longer wanted, and returns the seat's status: released or consumed when it
// was closed already. For a deleted or moved resident the worker passes
// actor 0, and the seat's last actor is kept.
func StartEndAccess(ctx context.Context, db *database.DB, provider, f, user, actor uint, why EndReason) (string, error) {
	var st models.Seat
	err := db.InScope(ctx, provider, f, func(q *database.Queries) error {
		if _, found, err := q.Resident(user, f, why.Scope()); err != nil {
			return err
		} else if !found {
			return database.Refuse(database.ErrResidentOutsideFacility)
		}
		a, found, err := q.Allocation(provider, f, false)
		if err != nil {
			return err
		}
		if !found {
			return database.NotFound("allocation")
		}
		if st, found, err = q.Seat(a.ID, user); err != nil {
			return err
		}
		if !found {
			return database.NotFound("seat")
		}
		if st.Status == "released" || st.Status == "consumed" {
			return nil
		}
		st.Status = "ending"
		if actor != 0 {
			st.ActorID = actor
		}
		st.UpdatedAt = time.Now()
		if err := q.SaveSeat(&st); err != nil {
			return err
		}
		return q.SetAssignments(database.AssignmentSel{Provider: provider, Facility: f, User: user}, "inactive", "")
	})
	return st.Status, err
}

// checkEndingAccount refuses when the resident or their account link has
// changed since ending their access began reading the platform.
func checkEndingAccount(q *database.Queries, provider, f, user uint, why EndReason, account string) error {
	if _, found, err := q.Resident(user, f, why.Scope()); err != nil {
		return err
	} else if !found {
		return database.Refuse(database.ErrEndingResidentMoved)
	}
	m, found, err := residentAccount(q, provider, user)
	if err != nil {
		return err
	}
	if found != (account != "") || found && m.ExternalUserID != account {
		return database.Refuse(database.ErrAccountLinkChanged)
	}
	return nil
}

// CheckEndAccess repeats ending access's checks before the platform changes,
// for the account the platform was read for. It returns the enrollments
// another facility wants active: Canvas courses span facilities, and an
// enrollment the resident's new facility wants isn't this facility's to end.
func CheckEndAccess(ctx context.Context, db *database.DB, provider, f, user uint, why EndReason, account string) (map[string]bool, error) {
	elsewhere := map[string]bool{}
	err := db.InScope(ctx, provider, f, func(q *database.Queries) error {
		if err := checkEndingAccount(q, provider, f, user, why, account); err != nil {
			return err
		}
		ids, err := q.ActiveEnrollmentsElsewhere(provider, f, user)
		for _, id := range ids {
			elsewhere[id] = true
		}
		return err
	})
	return elsewhere, err
}

// EndedAccess is what ending a resident's access did at the platform.
type EndedAccess struct {
	// Account is the external user ID the platform was read for, empty
	// when the resident has no account link.
	Account string
	// Closed are the enrollments now inactive at the platform.
	Closed []string
	// Complete is set when every enrollment to end was closed.
	Complete bool
	// Note is the message left on the resident's own operations at the
	// facility that closing the seat cancels.
	Note string
}

// FinishEndAccess records the enrollments ending access closed and, once all
// are, closes the seat, consumed or released by the allocation's policy,
// and returns its status. An incomplete end records only what was closed, so
// a retry finishes the rest.
func FinishEndAccess(ctx context.Context, db *database.DB, provider, f, user uint, why EndReason, ended EndedAccess) (string, error) {
	var st models.Seat
	err := db.InScope(ctx, provider, f, func(q *database.Queries) error {
		resident := database.AssignmentSel{Provider: provider, Facility: f, User: user}
		if len(ended.Closed) > 0 {
			closed := resident
			closed.EnrollmentIDs = ended.Closed
			if err := q.SetAssignments(closed, "inactive", "inactive"); err != nil {
				return err
			}
		}
		if !ended.Complete {
			return nil
		}
		if err := checkEndingAccount(q, provider, f, user, why, ended.Account); err != nil {
			return err
		}
		a, found, err := q.Allocation(provider, f, false)
		if err != nil {
			return err
		}
		if !found {
			return database.NotFound("allocation")
		}
		if st, found, err = q.Seat(a.ID, user); err != nil {
			return err
		}
		if !found {
			return database.NotFound("seat")
		}
		if st.Status == "released" || st.Status == "consumed" {
			return nil
		}
		assignments, err := q.Assignments(resident)
		if err != nil {
			return err
		}
		// With no account link and no enrollment ever confirmed, the platform
		// never enrolled the resident (an enrollment needs the link), so the
		// seat gave no access and is released whatever the allocation's
		// policy. That includes a sign-in platform's resident who never
		// signed in: the caller looked for the link first. A confirmed
		// enrollment whose link has gone needs review.
		neverEnrolled := false
		if ended.Account == "" {
			for _, row := range assignments {
				if row.Observed != "inactive" && row.Observed != database.ObservedAwaitingSignIn {
					return database.Refuse(database.ErrAccountLinkUnreconciled)
				}
			}
			neverEnrolled = true
			if err := q.SetAssignments(resident, "inactive", "inactive"); err != nil {
				return err
			}
		}
		// With an account but no enrollment ever recorded here (awaiting
		// sign-in placeholders aside), enrolling failed after the account
		// was made, so the seat gave no access. An enrollment recorded and
		// later removed on the platform, as Kolibri's suspension does, keeps
		// its row here and still used the seat.
		recordedHere := 0
		for _, row := range assignments {
			if !strings.Contains(row.EnrollmentID, ":awaiting-sign-in:") {
				recordedHere++
			}
		}
		// Courses still awaiting a first sign-in were never created at the
		// platform.
		awaiting := resident
		awaiting.Observed = database.ObservedAwaitingSignIn
		if err := q.SetAssignments(awaiting, "inactive", "inactive"); err != nil {
			return err
		}
		if ended.Account != "" && recordedHere == 0 {
			neverEnrolled = true
		}
		st.Status = "consumed"
		if a.Policy == "term_reusable" || neverEnrolled {
			st.Status = "released"
		}
		st.UpdatedAt = time.Now()
		st.EndAttempts, st.EndRetryAt, st.EndError = 0, nil, ""
		if err := q.SaveSeat(&st); err != nil {
			return err
		}
		// Every enrollment the resident had here is closed, so their own
		// suspensions and resumes have nothing left to do. One left failed
		// would keep a deleted resident's account links forever.
		if err := q.CancelResidentOperations(provider, f, user, ended.Note); err != nil {
			return err
		}
		action := "platform_access_ended_" + st.Status
		switch why {
		case EndDeleted:
			action += "_resident_deleted"
		case EndMoved:
			action += "_resident_moved"
		}
		return q.AddEvent(models.CourseEvent{ProviderID: provider, FacilityID: f, UserID: user, ActorID: st.ActorID, Action: action})
	})
	return st.Status, err
}

// maxEndRetryWait caps the wait before the sweep tries again to end the
// access of a deleted or moved resident whose last try failed.
const maxEndRetryWait = time.Hour

// NoteEndAccessFailure records on the resident's ending seat that ending
// access failed with message, for staff to see, and when the sweep tries
// again: a minute after the first failure, doubling up to an hour. A seat
// not ending (the failure came before ending began) is left alone.
func NoteEndAccessFailure(ctx context.Context, db *database.DB, provider, f, user uint, message string) error {
	return db.InScope(ctx, provider, f, func(q *database.Queries) error {
		a, found, err := q.Allocation(provider, f, false)
		if err != nil || !found {
			return err
		}
		st, found, err := q.Seat(a.ID, user)
		if err != nil || !found || st.Status != "ending" {
			return err
		}
		wait := maxEndRetryWait
		if st.EndAttempts < 6 {
			wait = time.Minute << st.EndAttempts
		}
		st.EndAttempts++
		retry := time.Now().Add(wait)
		st.EndRetryAt, st.EndError = &retry, message
		return q.SaveSeat(&st)
	})
}
