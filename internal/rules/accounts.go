package rules

import (
	"context"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// MarkNotResident records that the platform's account isn't a resident's, so
// it stops holding back withdrawals and restrictions. An account linked to a
// resident is refused: its link decides whose it is.
func MarkNotResident(ctx context.Context, db *database.DB, provider, facility, actor uint, account string) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		linked, err := q.AccountMappings(provider, account)
		if err != nil {
			return err
		}
		if len(linked) > 0 {
			return database.Refuse(database.ErrNonResidentIsLinked)
		}
		return q.MarkNotResident(models.NonResidentAccount{ProviderID: provider, ExternalUserID: account, FacilityID: facility, ActorID: actor, CreatedAt: time.Now()})
	})
}

// UnmarkNotResident removes the account's mark, so it counts as unmatched
// again.
func UnmarkNotResident(ctx context.Context, db *database.DB, provider, facility uint, account string) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		removed, err := q.UnmarkNotResident(provider, account)
		if err != nil {
			return err
		}
		if !removed {
			return database.Refuse(database.ErrNonResidentMarkAbsent)
		}
		return nil
	})
}

// LinkUnmatchedAccount links the platform account m names to the resident
// m.UserID, an active resident at facility. An account with no link gets
// one, if the resident has no account on the platform yet. An account
// linked to several residents, which only old Provider Platforms links can
// be, keeps only m.UserID's link, if they're one of them and the others have
// no seat or course operation open on the platform: ending their access
// needs the link. Either way a mark as not a resident is removed.
//
// Residents who lose or gain an account lose their course assignments made
// for the account they had: reactivating one would give the course back to
// that account, so enrolling them again starts a new enrollment for the
// account they have now.
func LinkUnmatchedAccount(ctx context.Context, db *database.DB, facility uint, m *models.UserMapping) error {
	provider := m.ProviderPlatformID
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		if _, found, err := q.ActiveResident(m.UserID, facility); err != nil {
			return err
		} else if !found {
			return database.Refuse(database.ErrResidentNotLinkable)
		}
		linked, err := q.AccountMappings(provider, m.ExternalUserID)
		if err != nil {
			return err
		}
		switch {
		case len(linked) == 1:
			return database.Refuse(database.ErrAccountAlreadyLinked)
		case len(linked) > 1:
			if !slices.ContainsFunc(linked, func(r models.ResidentMapping) bool { return r.UserID == m.UserID }) {
				return database.Refuse(database.ErrAccountNotCandidate)
			}
			busy, err := q.CountOtherLinksInUse(provider, m.ExternalUserID, m.UserID)
			if err != nil {
				return err
			}
			if busy > 0 {
				return database.Refuse(database.ErrLinkedResidentInUse)
			}
			dropped, err := q.DeleteOtherLinks(provider, m.ExternalUserID, m.UserID)
			if err != nil {
				return err
			}
			if err := q.DeleteAccountAssignments(provider, dropped); err != nil {
				return err
			}
		default:
			if _, has, err := q.AccountFor(provider, m.UserID); err != nil {
				return err
			} else if has {
				return database.Refuse(database.ErrResidentHasAccount)
			}
			if err := q.LinkAccount(m); err != nil {
				return err
			}
			if err := q.DeleteAccountAssignments(provider, []uint{m.UserID}); err != nil {
				return err
			}
		}
		_, err = q.UnmarkNotResident(provider, m.ExternalUserID)
		return err
	})
}

// SignInAccount is the resident's account at the platform, for signing them
// in. An account also linked to another resident, which only old Provider
// Platforms links can be, is refused: both would sign in as one platform
// user. Other uses still find it, so staff can end access while they fix
// the links.
func SignInAccount(ctx context.Context, db *database.DB, provider, user uint) (models.UserMapping, bool, error) {
	q := db.Read(ctx)
	m, found, err := q.AccountFor(provider, user)
	if err != nil || !found {
		return m, found, err
	}
	shared, err := q.AccountMappings(provider, m.ExternalUserID)
	if err != nil {
		return models.UserMapping{}, false, err
	}
	for _, r := range shared {
		if r.UserID != user {
			return models.UserMapping{}, false, database.Refuse(database.ErrAccountShared)
		}
	}
	return m, true, nil
}
