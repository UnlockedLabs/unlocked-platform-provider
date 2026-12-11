package database

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// lockSubscriptions serializes subscription and allocation quantity changes.
func lockSubscriptions(tx *gorm.DB) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('lms-subscriptions',0))").Error
}

// HistoryLocked reports whether editing an agreement from saved to in
// changes what its seat history depends on: a recorded customer or contract
// reference, the product, or a verified policy and its term. Save and Test
// setup both use it, on input trimmed and defaulted as save does.
func HistoryLocked(saved, in models.Subscription) bool {
	policy := in.Policy
	if policy == "" {
		policy = "unverified"
	}
	changed := func(old, next string) bool { return old != strings.TrimSpace(next) }
	return (saved.CustomerReference != "" && changed(saved.CustomerReference, in.CustomerReference)) ||
		(saved.ContractReference != "" && changed(saved.ContractReference, in.ContractReference)) ||
		changed(saved.Product, in.Product) ||
		(saved.Policy != "unverified" && (saved.Policy != policy || !sameTime(saved.StartsAt, in.StartsAt) || !sameTime(saved.EndsAt, in.EndsAt)))
}

func sameTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

// GetSubscriptions lists the agreements, for one platform when provider is
// set, with their covered facilities and allocated seats.
func (db *DB) GetSubscriptions(ctx context.Context, provider uint) ([]models.Subscription, error) {
	tx := db.WithContext(ctx)
	rows := []models.Subscription{}
	q := tx.Order("provider_id,id")
	if provider != 0 {
		q = q.Where("provider_id=?", provider)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "agreements")
	}
	for i := range rows {
		rows[i].CoveredFacilityIDs = []uint{}
		if err := tx.Model(&models.SubscriptionFacility{}).Where("subscription_id=?", rows[i].ID).Order("facility_id").Pluck("facility_id", &rows[i].CoveredFacilityIDs).Error; err != nil {
			return nil, newGetRecordsDBError(err, "covered facilities")
		}
		if err := tx.Model(&models.Allocation{}).Where("subscription_id=?", rows[i].ID).Select("COALESCE(sum(quantity),0)").Scan(&rows[i].Allocated).Error; err != nil {
			return nil, newGetRecordsDBError(err, "allocations")
		}
	}
	return rows, nil
}

func countFacilities(tx *gorm.DB, ids []uint) (int64, error) {
	var count int64
	if err := tx.Model(&models.Facility{}).Where("id IN ?", ids).Count(&count).Error; err != nil {
		return 0, newGetRecordsDBError(err, "facilities")
	}
	return count, nil
}

// CountFacilities is how many of ids are facilities.
func (db *DB) CountFacilities(ctx context.Context, ids []uint) (int64, error) {
	return countFacilities(db.WithContext(ctx), ids)
}

// GetSubscriptionByID returns the agreement, and false when there is none.
func (db *DB) GetSubscriptionByID(ctx context.Context, id uint) (models.Subscription, bool, error) {
	var sub models.Subscription
	err := db.WithContext(ctx).First(&sub, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return sub, false, nil
	}
	if err != nil {
		return sub, false, newGetRecordsDBError(err, "agreement")
	}
	return sub, true, nil
}

func (db *DB) GetSubscriptionAllocations(ctx context.Context, subscription uint) ([]models.Allocation, error) {
	allocations := []models.Allocation{}
	if err := db.WithContext(ctx).Where("subscription_id=?", subscription).Find(&allocations).Error; err != nil {
		return nil, newGetRecordsDBError(err, "allocations")
	}
	return allocations, nil
}

// CountAllocationSeats counts the allocation's seats, released ones too.
func (db *DB) CountAllocationSeats(ctx context.Context, allocation uint) (int64, error) {
	var count int64
	if err := db.WithContext(ctx).Model(&models.Seat{}).Where("allocation_id=?", allocation).Count(&count).Error; err != nil {
		return 0, newGetRecordsDBError(err, "seats")
	}
	return count, nil
}

// SaveSubscription saves an agreement, validated and normalized by the
// caller, with its covered facilities, and carries its policy and term to
// its allocations. in.Allocated is set to their total.
func (db *DB) SaveSubscription(ctx context.Context, in *models.Subscription, actor uint) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSubscriptions(tx); err != nil {
			return err
		}
		if len(in.CoveredFacilityIDs) > 0 {
			count, err := countFacilities(tx, in.CoveredFacilityIDs)
			if err != nil {
				return err
			}
			if count != int64(len(in.CoveredFacilityIDs)) {
				return refuse("A covered facility no longer exists")
			}
		}
		var old models.Subscription
		allocations := []models.Allocation{}
		if in.ID != 0 {
			if err := tx.First(&old, in.ID).Error; err != nil {
				return NewDBError(err, "Agreement not found")
			}
			if old.ProviderID != in.ProviderID {
				return refuse("An existing agreement cannot be moved to another platform")
			}
			if err := tx.Where("subscription_id=?", in.ID).Order("facility_id,id").Find(&allocations).Error; err != nil {
				return newGetRecordsDBError(err, "allocations")
			}
		}
		var total int64
		for _, a := range allocations {
			if err := LockScope(tx, a.ProviderID, a.FacilityID); err != nil {
				return err
			}
			total += int64(a.Quantity)
			if !slices.Contains(in.CoveredFacilityIDs, a.FacilityID) {
				return refuse("Retain facilities that already have allocations under this agreement")
			}
			var used int64
			if err := tx.Model(&models.Seat{}).Where("allocation_id=?", a.ID).Count(&used).Error; err != nil {
				return newGetRecordsDBError(err, "seats")
			}
			if used > 0 && HistoryLocked(old, *in) {
				return refuse("This agreement has seat history; preserve its customer/contract references, product, verified policy and term")
			}
		}
		if total > int64(in.Quantity) {
			return refuse("Purchased quantity cannot be smaller than the total facility allocations, including disabled allocations")
		}
		in.ActorID = actor
		in.UpdatedAt = time.Now()
		if in.Policy != "unverified" {
			in.VerifiedBy = &actor
		} else {
			in.VerifiedBy = nil
		}
		if err := tx.Save(in).Error; err != nil {
			// The caller's checks mirror the table's; a gap between them is
			// the admin's input to fix, not a server error.
			if strings.Contains(err.Error(), "lms_subscriptions_check") {
				return refuse("The agreement is missing details its seat policy needs. Run Test setup to see which.")
			}
			return newUpdateDBError(err, "agreement")
		}
		if err := tx.Where("subscription_id=?", in.ID).Delete(&models.SubscriptionFacility{}).Error; err != nil {
			return newDeleteDBError(err, "covered facilities")
		}
		for _, id := range in.CoveredFacilityIDs {
			if err := tx.Create(&models.SubscriptionFacility{SubscriptionID: in.ID, FacilityID: id}).Error; err != nil {
				return newCreateDBError(err, "covered facility")
			}
		}
		for _, a := range allocations {
			a.Policy = in.Policy
			a.StartsAt = nil
			a.EndsAt = nil
			if in.Policy == "term_reusable" {
				a.StartsAt = in.StartsAt
				a.EndsAt = in.EndsAt
			}
			a.ActorID = actor
			a.UpdatedAt = time.Now()
			if err := tx.Save(&a).Error; err != nil {
				return newUpdateDBError(err, "allocation")
			}
		}
		in.Allocated = total
		return nil
	})
}

// CheckSubscription checks an allocation's subscription record as central
// office entered and attested it: scope, policy and dates. Nothing here
// validates the vendor entitlement itself. It takes the caller's
// transaction (or *gorm.DB).
func CheckSubscription(tx *gorm.DB, a models.Allocation) error {
	if a.SubscriptionID == nil {
		return nil
	}
	var sub models.Subscription
	if err := tx.First(&sub, *a.SubscriptionID).Error; err != nil {
		return NewDBError(err, "Agreement record is unavailable")
	}
	var covered int64
	if err := tx.Model(&models.SubscriptionFacility{}).Where("subscription_id=? AND facility_id=?", sub.ID, a.FacilityID).Count(&covered).Error; err != nil {
		return newGetRecordsDBError(err, "covered facilities")
	}
	if sub.ProviderID != a.ProviderID || covered != 1 || sub.Policy != a.Policy {
		return refuse("Agreement scope or policy does not match the facility allocation")
	}
	now := time.Now()
	if sub.StartsAt != nil && now.Before(*sub.StartsAt) || sub.EndsAt != nil && !now.Before(*sub.EndsAt) {
		return refuse("The configured agreement term is not active")
	}
	return nil
}
