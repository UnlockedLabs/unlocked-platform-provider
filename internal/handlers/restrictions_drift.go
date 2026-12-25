package handlers

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

// recheckRestrictions reads, without writing, the platform-wide restriction
// settings of every platform with verified restrictions. If someone changed
// one on the platform itself, the facility's restrictions need attention
// again, which pauses enrollment and launch until they're applied again.
func (s *server) recheckRestrictions(ctx context.Context) {
	providerIDs, err := s.store.GetPlatformsWithVerifiedRestrictions(ctx)
	if err != nil {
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
		err = rules.MarkRestrictionsChanged(ctx, s.store, id, read, msg)
		if err != nil {
			slog.Warn("restriction recheck: record", "provider_id", id, "error", err)
			continue
		}
		slog.Warn("platform restrictions changed outside UnlockEd; enrollment and launch paused", "provider_id", id, "changed", changed)
	}
}
