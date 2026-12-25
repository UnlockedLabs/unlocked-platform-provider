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
func LinkUnmatchedAccount(ctx context.Context, db *database.DB, facility uint, m *models.UserMapping, enrollments map[string][]ReviewedEnrollment) error {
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
		case len(linked) == 1 && linked[0].UserID == m.UserID:
			return nil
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
// how many it removed.
func RemoveDeletedResidentsLinks(ctx context.Context, db *database.DB) (int64, error) {
	q := db.Read(ctx)
	links, err := q.DeletedResidentsLinks()
	if err != nil {
		return 0, err
	}
	var removed int64
	for _, m := range links {
		seats, err := q.CountOpenSeats(m.ProviderPlatformID, m.UserID)
		if err != nil {
			return removed, err
		}
		ops, err := q.CountUnfinishedOperations(m.ProviderPlatformID, m.UserID)
		if err != nil {
			return removed, err
		}
		if seats > 0 || ops > 0 {
			continue
		}
		if err := q.DeleteLink(m.ID); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
