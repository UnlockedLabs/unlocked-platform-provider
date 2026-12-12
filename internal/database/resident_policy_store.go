package database

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	return db.withSessionLock(ctx, fmt.Sprintf("lms-policy/%d", allocation), fn)
}

// StartResidentPolicy saves p as the allocation's next revision, keeping the
// role already recorded, before any platform change, so an interrupted apply
// stays blocked and can be retried.
func (db *DB) StartResidentPolicy(ctx context.Context, a models.Allocation, p *models.ResidentPolicy) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, a.ProviderID, a.FacilityID); err != nil {
			return err
		}
		var old models.ResidentPolicy
		err := tx.First(&old, "allocation_id=?", a.ID).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return newGetRecordsDBError(err, "resident restrictions")
		}
		p.Revision = old.Revision + 1
		p.RoleID = old.RoleID
		if err := tx.Save(p).Error; err != nil {
			return newUpdateDBError(err, "resident restrictions")
		}
		return recordPolicyEvent(tx, *p)
	})
}

// AppliedRestrictions is what the platform reported for an apply: the
// problems found, the reference it gave (a Canvas role), and whether it
// answered at all.
type AppliedRestrictions struct {
	Issues    []string
	Reference string
	Verified  bool
}

// FinishResidentPolicy records the platform's result for p, which
// StartResidentPolicy saved, unless a newer revision was saved since. The
// message saved with it is describe's, given the result and whether
// existing enrollments need a migration to the platform's new reference.
func (db *DB) FinishResidentPolicy(ctx context.Context, a models.Allocation, p *models.ResidentPolicy, result AppliedRestrictions, describe func(result AppliedRestrictions, needsMigration bool) string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, a.ProviderID, a.FacilityID); err != nil {
			return err
		}
		var current models.ResidentPolicy
		// StartResidentPolicy saved it, and policies aren't deleted.
		if err := tx.First(&current, "allocation_id=?", a.ID).Error; err != nil {
			return internalDBError(err, "resident restrictions")
		}
		if current.Revision != p.Revision {
			return newBadRequestDBError(ErrNewerPolicyRevision, ErrNewerPolicyRevision.Error())
		}
		reference := result.Reference
		var existing int64
		if err := tx.Table("lms_course_assignments").Where("provider_id=? AND facility_id=?", a.ProviderID, a.FacilityID).Count(&existing).Error; err != nil {
			return newGetRecordsDBError(err, "course assignments")
		}
		// Restrictions carried by each enrollment (a Canvas role) reach
		// earlier enrollments only when the role is the one they already
		// have, updated in place; a different role doesn't. Platform-wide
		// ones, with no reference (Kolibri's sign-in settings), cover every
		// enrollment at once.
		needsMigration := existing > 0 && reference != "" && reference != current.RoleID
		// The role is recorded once verified: an apply that needed a
		// migration mustn't make the next one look like the same role.
		if result.Verified && len(result.Issues) == 0 && !needsMigration {
			p.RoleID = reference
			p.Status = "verified"
			now := time.Now()
			p.VerifiedAt = &now
		} else {
			p.Status = "needs_attention"
			p.VerifiedAt = nil
		}
		p.Message = describe(result, needsMigration)
		p.UpdatedAt = time.Now()
		if err := tx.Save(p).Error; err != nil {
			return newUpdateDBError(err, "resident restrictions")
		}
		return recordPolicyEvent(tx, *p)
	})
}
