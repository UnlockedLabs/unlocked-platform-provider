package database

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// lockSubscriptions serializes subscription and allocation quantity changes.
func lockSubscriptions(tx *gorm.DB) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('platform-subscriptions',0))").Error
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
