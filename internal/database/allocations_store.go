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
		return a, newNotFoundDBError(err, "facility allocation")
	}
	return a, nil
}

func validateAllocation(a models.Allocation) error {
	if a.ProviderID == 0 || a.FacilityID == 0 {
		return newBadRequestDBError(ErrPlatformAndFacility, ErrPlatformAndFacility.Error())
	}
	// A covered institution's allocation must give it seats; uncheck
	// "available" to pause an institution instead of zeroing its seats.
	if a.Quantity < 1 {
		return newBadRequestDBError(ErrSeatsNone, ErrSeatsNone.Error())
	}
	if a.Quantity > MaxSeats {
		return newBadRequestDBError(ErrSeatsTooMany, ErrSeatsTooMany.Error())
	}
	if a.Policy == "non_reusable" || a.Policy == "unverified" {
		if a.StartsAt != nil || a.EndsAt != nil {
			return newBadRequestDBError(ErrTermNotUsed, ErrTermNotUsed.Error())
		}
		return nil
	}
	if a.Policy != "term_reusable" || a.StartsAt == nil || a.EndsAt == nil || !a.EndsAt.After(a.StartsAt.Time) {
		return newBadRequestDBError(ErrTermInvalid, ErrTermInvalid.Error())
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
			return newBadRequestDBError(ErrPlatformOrFacilityMissing, ErrPlatformOrFacilityMissing.Error())
		}
		var f models.Facility
		if err := tx.First(&f, in.FacilityID).Error; err != nil {
			return refuseIfNotFound(err, ErrPlatformOrFacilityMissing, "facility")
		}
		var old models.Allocation
		err := tx.Where("provider_id=? AND facility_id=?", in.ProviderID, in.FacilityID).First(&old).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return newGetRecordsDBError(err, "allocation")
		}
		if in.SubscriptionID == nil {
			return newBadRequestDBError(ErrAgreementRequired, ErrAgreementRequired.Error())
		}
		var sub models.Subscription
		if err := tx.First(&sub, *in.SubscriptionID).Error; err != nil {
			return refuseIfNotFound(err, ErrAgreementOtherPlatform, "agreement")
		}
		if sub.ProviderID != in.ProviderID {
			return newBadRequestDBError(ErrAgreementOtherPlatform, ErrAgreementOtherPlatform.Error())
		}
		var covered int64
		if err := tx.Model(&models.SubscriptionFacility{}).Where("subscription_id=? AND facility_id=?", sub.ID, in.FacilityID).Count(&covered).Error; err != nil {
			return newGetRecordsDBError(err, "covered facilities")
		}
		if covered != 1 {
			return newBadRequestDBError(ErrFacilityNotCovered, ErrFacilityNotCovered.Error())
		}
		var allocated int64
		if err := tx.Model(&models.Allocation{}).Where("subscription_id=? AND id<>?", sub.ID, old.ID).Select("COALESCE(sum(quantity),0)").Scan(&allocated).Error; err != nil {
			return newGetRecordsDBError(err, "allocations")
		}
		if int64(in.Quantity) > int64(sub.Quantity)-allocated {
			return newBadRequestDBError(ErrAgreementExceeded, ErrAgreementExceeded.Error())
		}
		in.Policy = sub.Policy
		in.StartsAt = nil
		in.EndsAt = nil
		if in.Policy == "term_reusable" {
			in.StartsAt = sub.StartsAt
			in.EndsAt = sub.EndsAt
		}
		if err := validateAllocation(*in); err != nil {
			return err
		}
		if old.ID != 0 {
			var used int64
			if err := tx.Model(&models.Seat{}).Where("allocation_id=? AND status <> 'released'", old.ID).Count(&used).Error; err != nil {
				return newGetRecordsDBError(err, "seats")
			}
			if int64(in.Quantity) < used {
				return newBadRequestDBError(ErrAllocationBelowUsed, ErrAllocationBelowUsed.Error())
			}
			if used > 0 && ((old.SubscriptionID != nil && *old.SubscriptionID != *in.SubscriptionID) || old.Policy != "unverified" && (old.Policy != in.Policy || !models.SameDate(old.StartsAt, in.StartsAt) || !models.SameDate(old.EndsAt, in.EndsAt))) {
				return newBadRequestDBError(ErrAllocationHistoryLocked, ErrAllocationHistoryLocked.Error())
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
