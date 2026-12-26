package database

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// GetResidentPolicy returns the allocation's resident restrictions, and
// false when none were applied.
func (db *DB) GetResidentPolicy(ctx context.Context, allocation uint) (models.ResidentPolicy, bool, error) {
	var p models.ResidentPolicy
	err := db.WithContext(ctx).First(&p, "allocation_id=?", allocation).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return p, false, nil
	}
	if err != nil {
		return p, false, newGetRecordsDBError(err, "resident restrictions")
	}
	return p, true, nil
}

// WithPolicyLock runs fn holding a lock on one allocation's resident
// restrictions, so overlapping applies reach the platform in order. Like
// WithResidentLock it holds no transaction, so fn can call the platform, and
// it doesn't block enrollments at the facility.
func (db *DB) WithPolicyLock(ctx context.Context, allocation uint, fn func() error) error {
	return db.withSessionLock(ctx, fmt.Sprintf("platform-policy/%d", allocation), fn)
}
