package handlers

import (
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// TestHistoryLocked checks the one rule save and Test setup share for an
// agreement with seat history.
func TestHistoryLocked(t *testing.T) {
	start := models.DateOf(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	end := models.DateOf(start.AddDate(1, 0, 0))
	later := models.DateOf(end.AddDate(0, 1, 0))
	saved := models.Subscription{CustomerReference: "C-1", ContractReference: "K-1", Product: "GED", Policy: "term_reusable", StartsAt: &start, EndsAt: &end}
	edit := func(f func(*models.Subscription)) models.Subscription {
		in := saved
		f(&in)
		return in
	}
	cases := []struct {
		name   string
		in     models.Subscription
		locked bool
	}{
		{"unchanged", saved, false},
		{"spaces only", edit(func(s *models.Subscription) { s.CustomerReference, s.Product = " C-1 ", "GED\n" }), false},
		{"customer reference", edit(func(s *models.Subscription) { s.CustomerReference = "C-2" }), true},
		{"contract reference", edit(func(s *models.Subscription) { s.ContractReference = "K-2" }), true},
		{"product", edit(func(s *models.Subscription) { s.Product = "TABE" }), true},
		{"policy", edit(func(s *models.Subscription) { s.Policy = "non_reusable" }), true},
		{"term", edit(func(s *models.Subscription) { s.EndsAt = &later }), true},
	}
	for _, c := range cases {
		if got := database.HistoryLocked(saved, c.in); got != c.locked {
			t.Error(c.name, got)
		}
	}
	// An unverified agreement's term and policy can still change, and a
	// reference first recorded now isn't a change.
	open := models.Subscription{Product: "GED", Policy: "unverified"}
	if database.HistoryLocked(open, models.Subscription{Product: "GED", CustomerReference: "C-1", Policy: "term_reusable", StartsAt: &start, EndsAt: &end}) {
		t.Error("unverified agreement locked")
	}
	if database.HistoryLocked(open, models.Subscription{Product: "GED"}) {
		t.Error("empty policy isn't treated as unverified")
	}
}
