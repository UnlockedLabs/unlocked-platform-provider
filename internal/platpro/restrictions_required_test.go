package platpro

import (
	"net/http"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/httpapi"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// restrictedPlatformTypes must name exactly the platform types whose
// connector applies resident restrictions.
func TestRestrictedPlatformTypesMatchConnectors(t *testing.T) {
	registry := httpapi.DefaultRegistry()
	for _, pt := range platformTypes {
		factory, ok := registry.Factory(string(pt))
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
