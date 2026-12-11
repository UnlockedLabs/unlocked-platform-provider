package database

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// MaxSeats bounds seat quantities, well inside the integer columns, so a
// mistyped number is refused rather than failing the save.
const MaxSeats = 1_000_000

// GetAllocations lists the facility allocations, for one platform when
// provider is set.
func (db *DB) GetAllocations(ctx context.Context, provider uint) ([]models.Allocation, error) {
	rows := []models.Allocation{}
	q := db.WithContext(ctx).Order("facility_id,provider_id")
	if provider != 0 {
		q = q.Where("provider_id=?", provider)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "allocations")
	}
	return rows, nil
}

func (db *DB) GetAllocationByID(ctx context.Context, id uint) (models.Allocation, error) {
	var a models.Allocation
	if err := db.WithContext(ctx).First(&a, id).Error; err != nil {
		return a, NewDBError(err, "Facility allocation not found")
	}
	return a, nil
}

func ValidateAllocation(a models.Allocation) error {
	if a.ProviderID == 0 || a.FacilityID == 0 {
		return refuse("Choose a platform and facility")
	}
	// A covered institution's allocation must give it seats; uncheck
	// "available" to pause an institution instead of zeroing its seats.
	if a.Quantity < 1 {
		return refuse("Assign at least 1 seat to this facility")
	}
	if a.Quantity > MaxSeats {
		return refuse("Seat quantities must be 1,000,000 or fewer")
	}
	if a.Policy == "non_reusable" || a.Policy == "unverified" {
		if a.StartsAt != nil || a.EndsAt != nil {
			return refuse("Non-reusable seats do not use a license term")
		}
		return nil
	}
	if a.Policy != "term_reusable" || a.StartsAt == nil || a.EndsAt == nil || !a.EndsAt.After(*a.StartsAt) {
		return refuse("Reusable seats require a valid license start and end")
	}
	return nil
}

// SaveAllocation saves a facility's allocation under the agreement that
// funds it, taking the agreement's policy and term, as long as the
// agreement's seats and the allocation's seat history allow it.
func (db *DB) SaveAllocation(ctx context.Context, in *models.Allocation, actor uint) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSubscriptions(tx); err != nil {
			return err
		}
		if err := lockScope(tx, in.ProviderID, in.FacilityID); err != nil {
			return err
		}
		if in.ProviderID == 0 {
			return refuse("Platform or facility not found")
		}
		var f models.Facility
		if err := tx.First(&f, in.FacilityID).Error; err != nil {
			return NewDBError(err, "Platform or facility not found")
		}
		var old models.Allocation
		err := tx.Where("provider_id=? AND facility_id=?", in.ProviderID, in.FacilityID).First(&old).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return newGetRecordsDBError(err, "allocation")
		}
		if in.SubscriptionID == nil {
			return refuse("Select the agreement that funds this allocation")
		}
		var sub models.Subscription
		if err := tx.First(&sub, *in.SubscriptionID).Error; err != nil {
			return NewDBError(err, "Choose an agreement for this platform")
		}
		if sub.ProviderID != in.ProviderID {
			return refuse("Choose an agreement for this platform")
		}
		var covered int64
		if err := tx.Model(&models.SubscriptionFacility{}).Where("subscription_id=? AND facility_id=?", sub.ID, in.FacilityID).Count(&covered).Error; err != nil {
			return newGetRecordsDBError(err, "covered facilities")
		}
		if covered != 1 {
			return refuse("This facility is not covered by the selected agreement")
		}
		var allocated int64
		if err := tx.Model(&models.Allocation{}).Where("subscription_id=? AND id<>?", sub.ID, old.ID).Select("COALESCE(sum(quantity),0)").Scan(&allocated).Error; err != nil {
			return newGetRecordsDBError(err, "allocations")
		}
		if int64(in.Quantity) > int64(sub.Quantity)-allocated {
			return refuse("Facility allocations would exceed the agreement's purchased quantity")
		}
		in.Policy = sub.Policy
		in.StartsAt = nil
		in.EndsAt = nil
		if in.Policy == "term_reusable" {
			in.StartsAt = sub.StartsAt
			in.EndsAt = sub.EndsAt
		}
		if err := ValidateAllocation(*in); err != nil {
			return err
		}
		if old.ID != 0 {
			var used int64
			if err := tx.Model(&models.Seat{}).Where("allocation_id=? AND status <> 'released'", old.ID).Count(&used).Error; err != nil {
				return newGetRecordsDBError(err, "seats")
			}
			if int64(in.Quantity) < used {
				return refuse("Seat quantity cannot be smaller than reserved, active and consumed seats")
			}
			if used > 0 && ((old.SubscriptionID != nil && *old.SubscriptionID != *in.SubscriptionID) || old.Policy != "unverified" && (old.Policy != in.Policy || !sameTime(old.StartsAt, in.StartsAt) || !sameTime(old.EndsAt, in.EndsAt))) {
				return refuse("This allocation already has seat history; retain its license policy and term")
			}
			in.ID = old.ID
		} else {
			in.ID = 0
		}
		in.ActorID = actor
		in.UpdatedAt = time.Now()
		if err := tx.Save(in).Error; err != nil {
			return newUpdateDBError(err, "allocation")
		}
		return nil
	})
}
