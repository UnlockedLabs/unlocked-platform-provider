package handlers

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// recheckRestrictions reads, without writing, the platform-wide restriction
// settings of every platform with verified restrictions. If someone changed
// one on the platform itself, the facility's restrictions need attention
// again, which pauses enrollment and launch until they're applied again.
func (s *server) recheckRestrictions(ctx context.Context) {
	db := s.DB.WithContext(ctx)
	var providerIDs []uint
	if err := db.Table("lms_resident_policies rp").Joins("JOIN lms_allocations al ON al.id=rp.allocation_id").
		Where("rp.status='verified'").Distinct().Pluck("al.provider_id", &providerIDs).Error; err != nil {
		slog.Warn("restriction recheck: list platforms", "error", err)
		return
	}
	for _, id := range providerIDs {
		_, c, err := s.openPlatform(ctx, id, providers.OpApplyRestrictions)
		if err != nil {
			continue
		}
		drift, ok := c.(providers.RestrictionsDrift)
		if !ok {
			continue
		}
		// Restrictions verified after this read aren't judged by it.
		read := time.Now()
		changed, err := drift.RestrictionsChanged(ctx)
		if err != nil {
			slog.Warn("restriction recheck: read settings", "provider_id", id, "error", err)
			continue
		}
		if len(changed) == 0 {
			continue
		}
		msg := "These settings were changed on the platform after restrictions were verified: " + strings.Join(changed, "; ") + ". Apply resident restrictions again. New enrollment and launch are blocked."
		err = db.Transaction(func(tx *gorm.DB) error {
			var stale []models.ResidentPolicy
			if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("status='verified' AND verified_at < ? AND allocation_id IN (SELECT id FROM lms_allocations WHERE provider_id=?)", read, id).Find(&stale).Error; e != nil {
				return e
			}
			for _, p := range stale {
				p.Status = "needs_attention"
				p.VerifiedAt = nil
				p.Message = msg
				p.UpdatedAt = time.Now()
				if e := tx.Save(&p).Error; e != nil {
					return e
				}
				if e := recordPolicyEvent(tx, p); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			slog.Warn("restriction recheck: record", "provider_id", id, "error", err)
			continue
		}
		slog.Warn("platform restrictions changed outside UnlockEd; enrollment and launch paused", "provider_id", id, "changed", changed)
	}
}
