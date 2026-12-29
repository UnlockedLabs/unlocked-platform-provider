package rules

import (
	"cmp"
	"context"
	"errors"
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
// anyFacility: the caller may act for every facility. An account with no
// mark, such as after a repeat, is left as it is.
func UnmarkNotResident(ctx context.Context, db *database.DB, provider, facility uint, account string, anyFacility bool) error {
	return db.InScope(ctx, provider, facility, func(q *database.Queries) error {
		mark, found, err := q.NonResidentMark(provider, account)
		if err != nil {
			return err
		}
		if !found {
			return nil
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
//
// Keeping one link of a shared account changes the other residents' too, so
// their facilities are locked with this one, all at once in order.
func LinkUnmatchedAccount(ctx context.Context, db *database.DB, facility uint, m *models.UserMapping, enrollments map[string][]ReviewedEnrollment) error {
	provider := m.ProviderPlatformID
	before, err := db.Read(ctx).AccountMappings(provider, m.ExternalUserID)
	if err != nil {
		return err
	}
	facilities := []uint{facility}
	for _, r := range before {
		facilities = append(facilities, r.FacilityID)
	}
	return db.InScopes(ctx, provider, facilities, func(q *database.Queries) error {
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
		case len(linked) == 1 && linked[0].UserID == m.UserID:
			return nil
		case len(linked) == 1:
			return database.Refuse(database.ErrAccountAlreadyLinked)
		case len(linked) > 1:
			if !slices.ContainsFunc(linked, func(r models.ResidentMapping) bool { return r.UserID == m.UserID }) {
				return database.Refuse(database.ErrAccountNotCandidate)
			}
			// Only the facilities read before are locked.
			if !sameLinks(linked, before) {
				return database.Refuse(database.ErrAccountLinksChanged)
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
			if _, has, err := residentAccount(q, provider, m.UserID); err != nil {
				return err
			} else if has {
				return database.Refuse(database.ErrResidentHasAccount)
			}
			// Another facility may have linked it since it was read.
			if err := linkNew(q, m); errors.Is(err, database.ErrAccountLinkedElsewhere) {
				return database.Refuse(database.ErrAccountAlreadyLinked)
			} else if err != nil {
				return err
			}
			if err := q.DeleteAccountAssignments(provider, []uint{m.UserID}); err != nil {
				return err
			}
		}
		if _, err := q.UnmarkNotResident(provider, m.ExternalUserID); err != nil {
			return err
		}
		return recordLinkedEnrollments(q, m, facility, enrollments)
	})
}

// LinkedTo reports whether the account is linked to user, an active
// resident at facility, and to no one else.
func LinkedTo(ctx context.Context, db *database.DB, provider, facility uint, account string, user uint) (bool, error) {
	q := db.Read(ctx)
	if _, found, err := q.ActiveResident(user, facility); err != nil || !found {
		return false, err
	}
	linked, err := q.AccountMappings(provider, account)
	return len(linked) == 1 && linked[0].UserID == user, err
}

// sameLinks reports whether a and b link the same residents.
func sameLinks(a, b []models.ResidentMapping) bool {
	byUser := func(x, y models.ResidentMapping) int { return cmp.Compare(x.UserID, y.UserID) }
	a, b = slices.Clone(a), slices.Clone(b)
	slices.SortFunc(a, byUser)
	slices.SortFunc(b, byUser)
	return slices.Equal(a, b)
}

// SignInAccount is the resident's account at the platform, for signing them
// in. An account also linked to another resident, which only old Provider
// Platforms links can be, is refused: both would sign in as one platform
// user. Other uses still find it, so staff can end access while they fix
// the links.
func SignInAccount(ctx context.Context, db *database.DB, provider, user uint) (models.UserMapping, bool, error) {
	q := db.Read(ctx)
	m, found, err := residentAccount(q, provider, user)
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

// ResidentAccount is the resident's account at the platform, if one is
// linked.
func ResidentAccount(ctx context.Context, db *database.DB, provider, user uint) (models.UserMapping, bool, error) {
	return residentAccount(db.Read(ctx), provider, user)
}

// residentAccount refuses a resident linked to more than one distinct
// account: which one is theirs can't be told.
func residentAccount(q *database.Queries, provider, user uint) (models.UserMapping, bool, error) {
	rows, err := q.AccountLinks(provider, user)
	if err != nil || len(rows) == 0 {
		return models.UserMapping{}, false, err
	}
	for _, r := range rows {
		if r.ExternalUserID != rows[0].ExternalUserID {
			return models.UserMapping{}, false, database.Refuse(database.ErrAccountLinkConflict)
		}
	}
	return rows[0], true, nil
}

// linkNew links a resident who has no account to m's. An account already
// linked to another resident is refused. The table has no unique
// constraints, so the caller holds the facility's lock, and linkNew the
// account's, which another facility linking it waits for. Nothing takes a
// lock after it.
func linkNew(q *database.Queries, m *models.UserMapping) error {
	if err := q.LockAccount(m.ProviderPlatformID, m.ExternalUserID); err != nil {
		return err
	}
	others, err := q.CountOtherLinks(m.ProviderPlatformID, m.ExternalUserID, m.UserID)
	if err != nil {
		return err
	}
	if others > 0 {
		return database.Refuse(database.ErrAccountLinkedElsewhere)
	}
	return q.CreateLink(m)
}

// LinkCreatedAccount links the account just created at the platform for a
// resident who had none. The caller holds the resident's lock, so no other
// enrollment created one meanwhile; one linked some other way since is
// kept, and m set to it, if it's the same account.
func LinkCreatedAccount(ctx context.Context, db *database.DB, facility uint, m *models.UserMapping) error {
	return db.InScope(ctx, m.ProviderPlatformID, facility, func(q *database.Queries) error {
		current, found, err := residentAccount(q, m.ProviderPlatformID, m.UserID)
		if err != nil {
			return err
		}
		if !found {
			return linkNew(q, m)
		}
		if current.ExternalUserID != m.ExternalUserID {
			return database.Refuse(database.ErrAccountLinkConflict)
		}
		*m = current
		return nil
	})
}

// LinkSignedInAccount links m, the account the resident's first sign-in
// created, unless one is linked by now, rekeys their placeholder
// assignments to it, and returns the linked account.
func LinkSignedInAccount(ctx context.Context, db *database.DB, facility uint, m models.UserMapping, enrollmentID func(course string) string) (models.UserMapping, error) {
	err := db.InScope(ctx, m.ProviderPlatformID, facility, func(q *database.Queries) error {
		current, linked, err := residentAccount(q, m.ProviderPlatformID, m.UserID)
		if err != nil {
			return err
		}
		if linked {
			m = current
		} else if err := linkNew(q, &m); err != nil {
			return err
		}
		return q.RekeyAwaiting(m.ProviderPlatformID, m.UserID, enrollmentID)
	})
	return m, err
}

// RemoveDeletedResidentsLinks removes the account links of residents core
// has deleted once nothing is left to undo for them at the platform: no
// seat still holding access and no course operation unfinished. It returns
// how many it removed. Each is checked and removed holding the locks of the
// facilities where the resident has work, which queuing more takes.
func RemoveDeletedResidentsLinks(ctx context.Context, db *database.DB) (int64, error) {
	links, err := db.Read(ctx).DeletedResidentsLinks()
	if err != nil {
		return 0, err
	}
	var removed int64
	for _, m := range links {
		provider, user := m.ProviderPlatformID, m.UserID
		locked, err := db.Read(ctx).ResidentWorkFacilities(provider, user)
		if err != nil {
			return removed, err
		}
		gone := false
		err = db.InScopes(ctx, provider, locked, func(q *database.Queries) error {
			// Work at a facility not locked is left for the next sweep.
			now, err := q.ResidentWorkFacilities(provider, user)
			if err != nil || !isSubset(now, locked) {
				return err
			}
			seats, err := q.CountOpenSeats(provider, user)
			if err != nil || seats > 0 {
				return err
			}
			ops, err := q.CountUnfinishedOperations(provider, user)
			if err != nil || ops > 0 {
				return err
			}
			gone = true
			return q.DeleteLink(m.ID)
		})
		if err != nil {
			return removed, err
		}
		if gone {
			removed++
		}
	}
	return removed, nil
}

func isSubset(a, b []uint) bool {
	return !slices.ContainsFunc(a, func(x uint) bool { return !slices.Contains(b, x) })
}
