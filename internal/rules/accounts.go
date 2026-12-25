package rules

import (
	"cmp"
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
// again. A mark made at another facility is left to its staff, unless
// anyFacility: the caller may act for every facility.
func UnmarkNotResident(ctx context.Context, db *database.DB, provider, facility uint, account string, anyFacility bool) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		mark, found, err := q.NonResidentMark(provider, account)
		if err != nil {
			return err
		}
		if !found {
			return database.Refuse(database.ErrNonResidentMarkAbsent)
		}
		if !anyFacility && mark.FacilityID != facility {
			return database.Refuse(database.ErrNonResidentMarkElsewhere)
		}
		_, err = q.UnmarkNotResident(provider, account)
		return err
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
			if err := lockLinkedFacilities(q, provider, facility, m.ExternalUserID, linked); err != nil {
				return err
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

// lockLinkedFacilities takes the locks of the other facilities whose
// residents share the account, since keeping one link changes theirs too,
// then checks the links are still the ones read before.
func lockLinkedFacilities(q *database.Queries, provider, facility uint, account string, linked []models.ResidentMapping) error {
	var others []uint
	for _, r := range linked {
		if r.FacilityID != 0 && r.FacilityID != facility && !slices.Contains(others, r.FacilityID) {
			others = append(others, r.FacilityID)
		}
	}
	if len(others) == 0 {
		return nil
	}
	slices.Sort(others)
	for _, f := range others {
		if err := q.LockScope(provider, f); err != nil {
			return err
		}
	}
	now, err := q.AccountMappings(provider, account)
	if err != nil {
		return err
	}
	same := func(a, b models.ResidentMapping) int { return cmp.Compare(a.UserID, b.UserID) }
	slices.SortFunc(now, same)
	before := slices.Clone(linked)
	slices.SortFunc(before, same)
	if !slices.Equal(now, before) {
		return database.Refuse(database.ErrAccountLinksChanged)
	}
	return nil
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
