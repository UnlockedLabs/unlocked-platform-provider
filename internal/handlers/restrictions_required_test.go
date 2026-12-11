package handlers

import (
	"net/http"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/registry"
)

// RestrictedPlatformTypes must name exactly the platform types whose
// connector applies resident restrictions.
func TestRestrictedPlatformTypesMatchConnectors(t *testing.T) {
	reg := registry.Default()
	for _, pt := range platformTypes {
		factory, ok := reg.Factory(string(pt))
		if !ok {
			if database.RestrictedPlatformTypes[pt] {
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
		if got := providers.Supports(c, providers.OpApplyRestrictions); got != database.RestrictedPlatformTypes[pt] {
			t.Errorf("%s: connector applies restrictions = %v, RestrictedPlatformTypes says %v", pt, got, database.RestrictedPlatformTypes[pt])
		}
	}
}
