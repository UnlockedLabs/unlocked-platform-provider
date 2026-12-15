package rules

import (
	"context"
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
// message saved with it is describe's, given the result and whether
// existing enrollments need a migration to the platform's new reference.
func FinishResidentPolicy(ctx context.Context, db *database.DB, a models.Allocation, p *models.ResidentPolicy, result AppliedRestrictions, describe func(result AppliedRestrictions, needsMigration bool) string) error {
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
		reference := result.Reference
		existing, err := q.CountAssignments(database.AssignmentSel{Provider: a.ProviderID, Facility: a.FacilityID})
		if err != nil {
			return err
		}
		// Restrictions carried by each enrollment (a Canvas role) reach
		// earlier enrollments only when the role is the one they already
		// have, updated in place; a different role doesn't. Platform-wide
		// ones, with no reference (Kolibri's sign-in settings), cover every
		// enrollment at once.
		needsMigration := existing > 0 && reference != "" && reference != current.RoleID
		// The role is recorded once verified: an apply that needed a
		// migration mustn't make the next one look like the same role.
		if result.Verified && len(result.Issues) == 0 && !needsMigration {
			p.RoleID = reference
			p.Status = "verified"
			now := time.Now()
			p.VerifiedAt = &now
		} else {
			p.Status = "needs_attention"
			p.VerifiedAt = nil
		}
		p.Message = describe(result, needsMigration)
		p.UpdatedAt = time.Now()
		return q.SaveResidentPolicy(p)
	})
}
