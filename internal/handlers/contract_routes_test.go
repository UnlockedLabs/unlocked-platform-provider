package handlers

import (
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/platformprovider"
)

var levelNames = map[access]string{anyUser: "any user", admin: "admin", systemAdmin: "system admin"}

// TestCoreGateMatchesRouteTable checks core's gate (platformprovider.Routes)
// against the service's routes, so the two can't drift apart. Core lists
// every route below system admin; anything it leaves out falls to its
// system-admin-only Prefix route.
func TestCoreGateMatchesRouteTable(t *testing.T) {
	served := map[string]access{"GET " + platformprovider.Prefix + "status": anyUser}
	for _, rt := range newServer(Config{}).routeTable() {
		served[rt.pattern] = rt.level
	}
	listed := map[string]access{}
	levels := map[platformprovider.Access]access{
		platformprovider.SystemAdmin: systemAdmin,
		platformprovider.Admin:       admin,
		platformprovider.AnyUser:     anyUser,
	}
	for _, r := range platformprovider.Routes {
		level, ok := levels[r.Access]
		if !ok {
			t.Fatalf("%s: unhandled access %q", r.Pattern, r.Access)
		}
		if r.Pattern == platformprovider.Prefix {
			if level != systemAdmin {
				t.Errorf("%s: access %q, want system admin", r.Pattern, r.Access)
			}
			continue
		}
		listed[r.Pattern] = level
		got, ok := served[r.Pattern]
		switch {
		case !ok:
			t.Errorf("core lists %s, which the service doesn't serve", r.Pattern)
		case got != level:
			t.Errorf("%s: core lets %q through, the service wants %s", r.Pattern, r.Access, levelNames[got])
		}
	}
	for pattern, level := range served {
		if !strings.Contains(pattern, platformprovider.Prefix) {
			t.Errorf("%s: not under %s", pattern, platformprovider.Prefix)
		}
		if _, ok := listed[pattern]; !ok && level != systemAdmin {
			t.Errorf("%s is below system admin in the service but core doesn't list it", pattern)
		}
	}
}
