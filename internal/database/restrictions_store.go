package database

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// recordPolicyEvent adds p, as it now is, to its history. It takes the
// caller's transaction.
func recordPolicyEvent(tx *gorm.DB, p models.ResidentPolicy) error {
	raw, e := json.Marshal(p)
	if e != nil {
		return e
	}
	return tx.Exec("INSERT INTO lms_resident_policy_events(allocation_id,revision,actor_id,policy,status,message,created_at) VALUES(?,?,?,?,?,?,?)", p.AllocationID, p.Revision, p.ActorID, string(raw), p.Status, p.Message, time.Now()).Error
}

// GetPlatformsWithVerifiedRestrictions lists the platforms with a facility
// whose restrictions are verified.
func (db *DB) GetPlatformsWithVerifiedRestrictions(ctx context.Context) ([]uint, error) {
	var providerIDs []uint
	err := db.WithContext(ctx).Table("lms_resident_policies rp").Joins("JOIN lms_allocations al ON al.id=rp.allocation_id").
		Where("rp.status='verified'").Distinct().Pluck("al.provider_id", &providerIDs).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "resident restrictions")
	}
	return providerIDs, nil
}

// MarkRestrictionsChanged sets the platform's restrictions verified before
// read back to needing attention, with msg, and records each in its history.
func (db *DB) MarkRestrictionsChanged(ctx context.Context, provider uint, read time.Time, msg string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var stale []models.ResidentPolicy
		if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("status='verified' AND verified_at < ? AND allocation_id IN (SELECT id FROM lms_allocations WHERE provider_id=?)", read, provider).Find(&stale).Error; e != nil {
			return newGetRecordsDBError(e, "resident restrictions")
		}
		for _, p := range stale {
			p.Status = "needs_attention"
			p.VerifiedAt = nil
			p.Message = msg
			p.UpdatedAt = time.Now()
			if e := tx.Save(&p).Error; e != nil {
				return newUpdateDBError(e, "resident restrictions")
			}
			if e := recordPolicyEvent(tx, p); e != nil {
				return e
			}
		}
		return nil
	})
}
