package handlers

import (
	"context"
	"log/slog"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// openSeatStatuses are the seat states that still hold platform access.
var openSeatStatuses = []string{"reserved", "active", "ending"}

// sweepDeletedResidents ends platform access for residents core has
// soft-deleted or moved to another facility, closing each open seat at their
// old facility as End access does. Once nothing is left to undo, a deleted
// resident's account links are removed, as Provider Platforms did, so the
// account can't be matched to them again. Failures retry next sweep.
func (s *server) sweepDeletedResidents(ctx context.Context) {
	db := s.DB.WithContext(ctx)
	var open []struct {
		ProviderID, FacilityID, UserID uint
		Deleted                        bool
	}
	if err := db.Table("lms_seat_assignments s").Select("a.provider_id,a.facility_id,s.user_id,u.deleted_at IS NOT NULL AS deleted").
		Joins("JOIN lms_allocations a ON a.id=s.allocation_id").
		Joins("JOIN users u ON u.id=s.user_id").
		Where("(u.deleted_at IS NOT NULL OR u.facility_id IS DISTINCT FROM a.facility_id) AND s.status IN ?", openSeatStatuses).
		Order("s.id").Scan(&open).Error; err != nil {
		slog.Warn("deleted or moved residents: list open seats", "error", err)
		return
	}
	for _, o := range open {
		why, what := endMoved, "moved"
		if o.Deleted {
			why, what = endDeleted, "deleted"
		}
		p, err := s.enabledPlatform(ctx, o.ProviderID)
		if err != nil {
			slog.Warn(what+" resident's platform access stays open: the platform is not enabled", "provider_id", o.ProviderID, "user_id", o.UserID)
			continue
		}
		status, err := s.endAccess(ctx, p, o.FacilityID, o.UserID, 0, why)
		if err != nil {
			slog.Warn(what+" resident's platform access not ended yet", "provider_id", o.ProviderID, "facility_id", o.FacilityID, "user_id", o.UserID, "error", err)
			continue
		}
		slog.Info(what+" resident's platform access ended", "provider_id", o.ProviderID, "facility_id", o.FacilityID, "user_id", o.UserID, "seat", status)
	}
	res := db.Where("user_id IN (SELECT id FROM users WHERE deleted_at IS NOT NULL)").
		Where("NOT EXISTS (SELECT 1 FROM lms_seat_assignments s JOIN lms_allocations a ON a.id=s.allocation_id WHERE s.user_id=provider_user_mappings.user_id AND a.provider_id=provider_user_mappings.provider_platform_id AND s.status IN ?)", openSeatStatuses).
		Where("NOT EXISTS (SELECT 1 FROM lms_course_operations o WHERE o.user_id=provider_user_mappings.user_id AND o.provider_id=provider_user_mappings.provider_platform_id AND o.status IN ?)", []string{"pending", "running", "failed"}).
		Delete(&models.UserMapping{})
	if res.Error != nil {
		slog.Warn("deleted residents: remove account links", "error", res.Error)
		return
	}
	if res.RowsAffected > 0 {
		slog.Info("deleted residents' account links removed", "links", res.RowsAffected)
	}
}
