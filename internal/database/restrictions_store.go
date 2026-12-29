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
	return tx.Exec("INSERT INTO platform_resident_policy_events(allocation_id,revision,actor_id,policy,status,message,created_at) VALUES(?,?,?,?,?,?,?)", p.AllocationID, p.Revision, p.ActorID, string(raw), p.Status, p.Message, time.Now()).Error
}

// GetPlatformsWithVerifiedRestrictions lists the platforms with a facility
// whose restrictions are verified.
func (db *DB) GetPlatformsWithVerifiedRestrictions(ctx context.Context) ([]uint, error) {
	var providerIDs []uint
	err := db.WithContext(ctx).Table("platform_resident_policies rp").Joins("JOIN platform_allocations al ON al.id=rp.allocation_id").
		Where("rp.status='verified'").Distinct().Pluck("al.provider_id", &providerIDs).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "resident restrictions")
	}
	return providerIDs, nil
}

// VerifiedPoliciesBefore locks and returns the platform's restrictions
// verified before read.
func (q *Queries) VerifiedPoliciesBefore(provider uint, read time.Time) ([]models.ResidentPolicy, error) {
	var rows []models.ResidentPolicy
	if e := q.tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("status='verified' AND verified_at < ? AND allocation_id IN (SELECT id FROM platform_allocations WHERE provider_id=?)", read, provider).Find(&rows).Error; e != nil {
		return nil, newGetRecordsDBError(e, "resident restrictions")
	}
	return rows, nil
}
