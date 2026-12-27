package rules

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/registry"
)

// restrictedPlatformTypes must name exactly the platform types whose
// connector applies resident restrictions.
func TestRestrictedPlatformTypesMatchConnectors(t *testing.T) {
	reg := registry.Default()
	// The types Platform Setup offers.
	types := []providerplatforms.ProviderType{
		providerplatforms.CanvasOSS, providerplatforms.CanvasCloud, providerplatforms.Kolibri,
		providerplatforms.Brightspace, providerplatforms.EssentialEd,
	}
	for _, pt := range types {
		factory, ok := reg.Factory(string(pt))
		if !ok {
			if restrictedPlatformTypes[pt] {
				t.Errorf("%s is listed as restricted but has no connector", pt)
			}
			continue
		}
		account := "1"
		if pt == providerplatforms.Kolibri {
			account = "0123456789abcdef0123456789abcdef"
		}
		c, err := factory(providers.Connection{BaseURL: "https://platform.example", AccessKey: `{"username":"u","password":"p"}`, AccountID: account}, http.DefaultTransport)
		if err != nil || c == nil {
			t.Fatalf("%s: open connector: %v", pt, err)
		}
		if got := providers.Supports(c, providers.OpApplyRestrictions); got != restrictedPlatformTypes[pt] {
			t.Errorf("%s: connector applies restrictions = %v, restrictedPlatformTypes says %v", pt, got, restrictedPlatformTypes[pt])
		}
	}
}

// TestHugeSeatQuantityIsRefused checks a seat count past what the tables
// hold is a clear refusal, not a failed save.
func TestHugeSeatQuantityIsRefused(t *testing.T) {
	var refused database.DBError
	err := validateAllocation(models.Allocation{ProviderID: 1, FacilityID: 1, Quantity: 3000000000, Policy: "unverified"})
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest || !errors.Is(err, database.ErrSeatsTooMany) {
		t.Fatal(err)
	}
}

// TestAllocationTermFollowsItsPolicy checks validateAllocation holds the
// seat-term rule on its own: only term_reusable seats have a term, and it
// must end after it starts.
func TestAllocationTermFollowsItsPolicy(t *testing.T) {
	start := models.DateOf(time.Now())
	end := models.DateOf(start.AddDate(0, 0, 1))
	for _, c := range []struct {
		policy     string
		start, end *models.Date
		want       error
	}{
		{"unverified", nil, nil, nil},
		{"non_reusable", nil, nil, nil},
		{"term_reusable", &start, &end, nil},
		{"unverified", &start, nil, database.ErrTermNotUsed},
		{"non_reusable", nil, &end, database.ErrTermNotUsed},
		{"term_reusable", nil, &end, database.ErrTermInvalid},
		{"term_reusable", &start, nil, database.ErrTermInvalid},
		{"term_reusable", &end, &start, database.ErrTermInvalid},
		{"term_reusable", &start, &start, database.ErrTermInvalid},
		{"seasonal", nil, nil, database.ErrTermInvalid},
	} {
		err := validateAllocation(models.Allocation{ProviderID: 1, FacilityID: 1, Quantity: 1, Policy: c.policy, StartsAt: c.start, EndsAt: c.end})
		if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s %v-%v: got %v, want %v", c.policy, c.start, c.end, err, c.want)
		}
	}
}
