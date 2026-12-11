package database

import (
	"errors"
	"net/http"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"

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
		c, err := factory(providers.Connection{BaseURL: "https://lms.example", AccessKey: `{"username":"u","password":"p"}`, AccountID: account}, http.DefaultTransport)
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
	var refused DBError
	err := validateAllocation(models.Allocation{ProviderID: 1, FacilityID: 1, Quantity: 3000000000, Policy: "unverified"})
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest || refused.Message != "Seat quantities must be 1,000,000 or fewer" {
		t.Fatal(err)
	}
}
