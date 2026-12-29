package rules

import (
	"context"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// SaveSubscription saves an agreement, validated and normalized by the
// caller, with its covered facilities, and carries its policy and term to
// its allocations. in.Allocated is set to their total.
func SaveSubscription(ctx context.Context, db *database.DB, in *models.Subscription, actor uint) error {
	return db.InSubscriptions(ctx, func(q *database.Queries) error {
		if len(in.CoveredFacilityIDs) > 0 {
			n, err := q.CountFacilities(in.CoveredFacilityIDs)
			if err != nil {
				return err
			}
			if n != int64(len(in.CoveredFacilityIDs)) {
				return database.Refuse(database.ErrCoveredFacilityGone)
			}
		}
		var old models.Subscription
		allocations := []models.Allocation{}
		if in.ID != 0 {
			var found bool
			var err error
			if old, found, err = q.Subscription(in.ID); err != nil {
				return err
			}
			if !found {
				return database.NotFound("agreement")
			}
			if old.ProviderID != in.ProviderID {
				return database.Refuse(database.ErrAgreementMoved)
			}
			if allocations, err = q.SubscriptionAllocations(in.ID); err != nil {
				return err
			}
		}
		var total int64
		for _, a := range allocations {
			if err := q.LockScope(a.ProviderID, a.FacilityID); err != nil {
				return err
			}
			total += int64(a.Quantity)
			if !slices.Contains(in.CoveredFacilityIDs, a.FacilityID) {
				return database.Refuse(database.ErrCoveredFacilityAllocated)
			}
			used, err := q.CountSeats(a.ID, true)
			if err != nil {
				return err
			}
			if used > 0 && HistoryLocked(old, *in) {
				return database.Refuse(database.ErrAgreementHistoryLocked)
			}
		}
		if total > int64(in.Quantity) {
			return database.Refuse(database.ErrAgreementBelowAllocated)
		}
		in.ActorID = actor
		in.UpdatedAt = time.Now()
		if in.Policy != "unverified" {
			in.VerifiedBy = &actor
		} else {
			in.VerifiedBy = nil
		}
		if err := q.SaveSubscription(in); err != nil {
			return err
		}
		if err := q.SetCoveredFacilities(in.ID, in.CoveredFacilityIDs); err != nil {
			return err
		}
		for _, a := range allocations {
			inheritTerms(&a, *in)
			a.ActorID = actor
			a.UpdatedAt = time.Now()
			if err := q.SaveAllocation(&a); err != nil {
				return err
			}
		}
		in.Allocated = total
		return nil
	})
}

// inheritTerms gives an allocation its agreement's policy, and its term when
// the seats are reusable within it.
func inheritTerms(a *models.Allocation, sub models.Subscription) {
	a.Policy = sub.Policy
	a.StartsAt = nil
	a.EndsAt = nil
	if sub.Policy == "term_reusable" {
		a.StartsAt = sub.StartsAt
		a.EndsAt = sub.EndsAt
	}
}

// SaveAllocation saves a facility's allocation under the agreement that
// funds it, taking the agreement's policy and term, as long as the
// agreement's seats and the allocation's seat history allow it.
func SaveAllocation(ctx context.Context, db *database.DB, in *models.Allocation, actor uint) error {
	return db.InSubscriptions(ctx, func(q *database.Queries) error {
		if err := q.LockScope(in.ProviderID, in.FacilityID); err != nil {
			return err
		}
		if in.ProviderID == 0 {
			return database.Refuse(database.ErrPlatformOrFacilityMissing)
		}
		if exists, err := q.FacilityExists(in.FacilityID); err != nil {
			return err
		} else if !exists {
			return database.Refuse(database.ErrPlatformOrFacilityMissing)
		}
		old, _, err := q.Allocation(in.ProviderID, in.FacilityID, false)
		if err != nil {
			return err
		}
		if in.SubscriptionID == nil {
			return database.Refuse(database.ErrAgreementRequired)
		}
		sub, found, err := q.Subscription(*in.SubscriptionID)
		if err != nil {
			return err
		}
		if !found || sub.ProviderID != in.ProviderID {
			return database.Refuse(database.ErrAgreementOtherPlatform)
		}
		covered, err := q.SubscriptionCovers(sub.ID, in.FacilityID)
		if err != nil {
			return err
		}
		if !covered {
			return database.Refuse(database.ErrFacilityNotCovered)
		}
		allocated, err := q.AllocatedSeats(sub.ID, old.ID)
		if err != nil {
			return err
		}
		if int64(in.Quantity) > int64(sub.Quantity)-allocated {
			return database.Refuse(database.ErrAgreementExceeded)
		}
		inheritTerms(in, sub)
		if err := validateAllocation(*in); err != nil {
			return err
		}
		if old.ID != 0 {
			used, err := q.CountSeats(old.ID, false)
			if err != nil {
				return err
			}
			if int64(in.Quantity) < used {
				return database.Refuse(database.ErrAllocationBelowUsed)
			}
			if used > 0 && ((old.SubscriptionID != nil && *old.SubscriptionID != *in.SubscriptionID) || old.Policy != "unverified" && (old.Policy != in.Policy || !models.SameDate(old.StartsAt, in.StartsAt) || !models.SameDate(old.EndsAt, in.EndsAt))) {
				return database.Refuse(database.ErrAllocationHistoryLocked)
			}
			in.ID = old.ID
		} else {
			in.ID = 0
		}
		in.ActorID = actor
		in.UpdatedAt = time.Now()
		return q.SaveAllocation(in)
	})
}
