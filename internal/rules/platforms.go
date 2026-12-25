package rules

import (
	"context"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// CreatePlatform adds p, unless another platform has its address and
// account, which also stops a retried add from saving a second copy.
func CreatePlatform(ctx context.Context, db *database.DB, p *models.Platform) error {
	return db.InPlatforms(ctx, func(q *database.Queries) error {
		if err := refuseDuplicate(q, 0, p.BaseURL, p.AccountID); err != nil {
			return err
		}
		return q.CreatePlatform(p)
	})
}

// UpdatePlatform saves changes to p. A new baseURL is checked against the
// other platforms first; empty leaves the address alone. With clearSignIn
// its resident sign-in settings go too, as when its address changes.
func UpdatePlatform(ctx context.Context, db *database.DB, p models.Platform, baseURL string, changes map[string]any, clearSignIn bool) error {
	return db.InPlatforms(ctx, func(q *database.Queries) error {
		if baseURL != "" {
			if err := refuseDuplicate(q, p.ID, baseURL, p.AccountID); err != nil {
				return err
			}
		}
		return q.UpdatePlatform(p.ID, changes, clearSignIn)
	})
}

func refuseDuplicate(q *database.Queries, self uint, baseURL, account string) error {
	n, err := q.CountPlatformsAt(self, baseURL, account)
	if err != nil {
		return err
	}
	if n > 0 {
		return database.Refuse(database.ErrDuplicatePlatform)
	}
	return nil
}

// SaveSchool saves the facility's school at the platform. Moving a facility
// whose residents already have course access or enrollment requests there
// is refused: accounts can't leave their school (an Essential Education
// school can't be changed after an account is created).
func SaveSchool(ctx context.Context, db *database.DB, unit models.FacilityOrgUnit) error {
	return db.InScope(ctx, unit.ProviderID, unit.FacilityID, func(q *database.Queries) error {
		current, found, err := q.FacilityOrgUnit(unit.ProviderID, unit.FacilityID)
		if err != nil {
			return err
		}
		if found && current.OrgUnitID != unit.OrgUnitID {
			used, err := q.CountAssignments(database.AssignmentSel{Provider: unit.ProviderID, Facility: unit.FacilityID})
			if err != nil {
				return err
			}
			if used == 0 {
				if used, err = q.CountEnrollmentRequests(unit.ProviderID, unit.FacilityID); err != nil {
					return err
				}
			}
			if used > 0 {
				return database.Refuse(database.SchoolInUseError{School: current.OrgUnitID})
			}
		}
		return q.SaveFacilityOrgUnit(unit)
	})
}
