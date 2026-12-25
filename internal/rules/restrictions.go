package rules

import (
	"context"
	"fmt"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// StartResidentPolicy saves p as the allocation's next revision, keeping the
// role already recorded, before any platform change, so an interrupted apply
// stays blocked and can be retried.
func StartResidentPolicy(ctx context.Context, db *database.DB, a models.Allocation, p *models.ResidentPolicy) error {
	return db.InScope(ctx, a.ProviderID, a.FacilityID, func(q *database.Queries) error {
		old, _, err := q.ResidentPolicy(a.ID)
		if err != nil {
			return err
		}
		p.Revision = old.Revision + 1
		p.RoleID = old.RoleID
		return q.SaveResidentPolicy(p)
	})
}

// AppliedRestrictions is what the platform reported for an apply: the
// problems found, the reference it gave (a Canvas role), and whether it
// answered at all.
type AppliedRestrictions struct {
	Issues    []string
	Reference string
	Verified  bool
}

// FinishResidentPolicy records the platform's result for p, which
// StartResidentPolicy saved, unless a newer revision was saved since. The
// message saved with it is describe's, given the result and how many
// existing enrollments are being moved to the platform's new reference.
func FinishResidentPolicy(ctx context.Context, db *database.DB, a models.Allocation, p *models.ResidentPolicy, result AppliedRestrictions, describe func(result AppliedRestrictions, moving int) string) error {
	return db.InScope(ctx, a.ProviderID, a.FacilityID, func(q *database.Queries) error {
		current, found, err := q.ResidentPolicy(a.ID)
		if err != nil {
			return err
		}
		// StartResidentPolicy saved it, and policies aren't deleted.
		if !found {
			return database.Internal("resident restrictions")
		}
		if current.Revision != p.Revision {
			return database.Refuse(database.ErrNewerPolicyRevision)
		}
		moving := 0
		if result.Verified && len(result.Issues) == 0 {
			// Restrictions carried by each enrollment (a Canvas role) reach
			// earlier enrollments only when the role is the one they
			// already have; under a new one, each active enrollment is
			// moved to it. Platform-wide ones, with no reference (Kolibri's
			// sign-in settings), cover every enrollment at once.
			if result.Reference != "" && result.Reference != current.RoleID {
				n, err := queueRoleMoves(q, database.AssignmentSel{Provider: a.ProviderID, Facility: a.FacilityID}, p.ActorID, result.Reference, "")
				if err != nil {
					return err
				}
				moving = n
			}
			p.RoleID = result.Reference
			p.Status = "verified"
			now := time.Now()
			p.VerifiedAt = &now
		} else {
			p.Status = "needs_attention"
			p.VerifiedAt = nil
		}
		p.Message = describe(result, moving)
		p.UpdatedAt = time.Now()
		return q.SaveResidentPolicy(p)
	})
}

// queueRoleMoves queues a move to role for each enrollment sel picks that is
// wanted and recorded active, and returns how many it queued. A resident
// with a move unfinished can't open courses there
// (CheckResidentRestrictions); their enrollment keeps its old, unrestricted
// role until it's moved. Each is queued once per role, or once per role and
// tag when tag isn't empty.
func queueRoleMoves(q *database.Queries, sel database.AssignmentSel, actor uint, role, tag string) (int, error) {
	sel.Desired, sel.Observed = "active", "active"
	rows, err := q.Assignments(sel)
	if err != nil {
		return 0, err
	}
	for _, a := range rows {
		key := fmt.Sprintf("%d/%d/%s/move_role/%s/%d", sel.Provider, sel.Facility, a.CourseID, role, a.UserID)
		if tag != "" {
			key += "/" + tag
		}
		o := models.CourseOperation{Key: key, ProviderID: sel.Provider, FacilityID: sel.Facility, CourseID: a.CourseID, UserID: a.UserID, Action: "move_role", ActorID: actor, Status: "pending", NextAt: time.Now(), UpdatedAt: time.Now(), CreatedAt: time.Now()}
		if err := q.QueueOperation(&o); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// CheckResidentRestrictions refuses a resident's launch while the facility's
// restrictions aren't verified, or while one of their enrollments is still
// being moved to the restriction role.
func CheckResidentRestrictions(ctx context.Context, db *database.DB, provider, facility, user uint) error {
	q := db.Read(ctx)
	if _, err := restrictionRole(q, provider, facility); err != nil {
		return err
	}
	n, err := q.CountRoleMoves(provider, facility, user)
	if err != nil {
		return err
	}
	if n > 0 {
		return database.Refuse(database.ErrRoleMovePending)
	}
	return nil
}

// MarkRestrictionsChanged sets the platform's restrictions verified before
// read back to needing attention, with msg, which pauses enrollment and
// launch until they're applied again.
func MarkRestrictionsChanged(ctx context.Context, db *database.DB, provider uint, read time.Time, msg string) error {
	return db.InTx(ctx, func(q *database.Queries) error {
		stale, err := q.VerifiedPoliciesBefore(provider, read)
		if err != nil {
			return err
		}
		for _, p := range stale {
			p.Status = "needs_attention"
			p.VerifiedAt = nil
			p.Message = msg
			p.UpdatedAt = time.Now()
			if err := q.SaveResidentPolicy(&p); err != nil {
				return err
			}
		}
		return nil
	})
}
