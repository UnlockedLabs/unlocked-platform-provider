package handlers

import (
	"context"
	"log/slog"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
)

// sweepDeletedResidents ends platform access for residents core has
// soft-deleted or moved to another facility, closing each open seat at their
// old facility as End access does. Once nothing is left to undo, a deleted
// resident's account links are removed, as Provider Platforms did, so the
// account can't be matched to them again. Failures retry next sweep.
func (s *server) sweepDeletedResidents(ctx context.Context) {
	open, err := s.store.GetDepartedSeats(ctx)
	if err != nil {
		slog.Warn("deleted or moved residents: list open seats", "error", err)
		return
	}
	for _, o := range open {
		why, what := database.EndMoved, "moved"
		if o.Deleted {
			why, what = database.EndDeleted, "deleted"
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
	removed, err := s.store.DeleteDeletedResidentsAccounts(ctx)
	if err != nil {
		slog.Warn("deleted residents: remove account links", "error", err)
		return
	}
	if removed > 0 {
		slog.Info("deleted residents' account links removed", "links", removed)
	}
}
