package platpro

import (
	"testing"
	"time"
)

// TestHistoryLocked checks the one rule save and Test setup share for an
// agreement with seat history.
func TestHistoryLocked(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)
	later := end.AddDate(0, 1, 0)
	saved := subscription{CustomerReference: "C-1", ContractReference: "K-1", Product: "GED", Policy: "term_reusable", StartsAt: &start, EndsAt: &end}
	edit := func(f func(*subscription)) subscription {
		in := saved
		f(&in)
		return in
	}
	cases := []struct {
		name   string
		in     subscription
		locked bool
	}{
		{"unchanged", saved, false},
		{"spaces only", edit(func(s *subscription) { s.CustomerReference, s.Product = " C-1 ", "GED\n" }), false},
		{"customer reference", edit(func(s *subscription) { s.CustomerReference = "C-2" }), true},
		{"contract reference", edit(func(s *subscription) { s.ContractReference = "K-2" }), true},
		{"product", edit(func(s *subscription) { s.Product = "TABE" }), true},
		{"policy", edit(func(s *subscription) { s.Policy = "non_reusable" }), true},
		{"term", edit(func(s *subscription) { s.EndsAt = &later }), true},
	}
	for _, c := range cases {
		if got := historyLocked(saved, c.in); got != c.locked {
			t.Error(c.name, got)
		}
	}
	// An unverified agreement's term and policy can still change, and a
	// reference first recorded now isn't a change.
	open := subscription{Product: "GED", Policy: "unverified"}
	if historyLocked(open, subscription{Product: "GED", CustomerReference: "C-1", Policy: "term_reusable", StartsAt: &start, EndsAt: &end}) {
		t.Error("unverified agreement locked")
	}
	if historyLocked(open, subscription{Product: "GED"}) {
		t.Error("empty policy isn't treated as unverified")
	}
}
