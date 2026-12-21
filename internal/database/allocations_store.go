package database

import (
	"context"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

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
