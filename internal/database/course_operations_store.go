package database

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// RetryCourseOperation queues a failed operation again.
func (db *DB) RetryCourseOperation(ctx context.Context, provider, facility, actor, id uint) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var o models.CourseOperation
		if err := tx.Where("id=? AND provider_id=? AND facility_id=? AND status='failed'", id, provider, facility).First(&o).Error; err != nil {
			return newNotFoundDBError(err, "failed operation")
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: o.CourseID, UserID: o.UserID, ActorID: actor, Action: "operation_retry"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		// Only while still failed: the worker may have claimed it since.
		r := tx.Model(&models.CourseOperation{}).Where("id=? AND status='failed'", o.ID).Updates(map[string]any{"status": "pending", "attempts": 0, "next_at": time.Now(), "actor_id": actor, "recheck": false})
		if r.Error != nil {
			return newUpdateDBError(r.Error, "course operation")
		}
		if r.RowsAffected == 0 {
			return newBadRequestDBError(ErrOperationRetrying, ErrOperationRetrying.Error())
		}
		return nil
	})
}
