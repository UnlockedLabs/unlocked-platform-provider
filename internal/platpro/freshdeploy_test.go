package platpro

import (
	"net/http"
	"regexp"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/users"
)

// A fresh deployment has residents and staff but no platforms, seats, courses
// or enrollments. Every page's read must still answer with empty lists, never
// null ones, or a message for the page; nothing may fail. Optional single
// values (optionalValues) may be null.
func TestFreshDeploymentReadsReturnEmptyLists(t *testing.T) {
	f := newFixture(t)
	// Nothing configured: no platforms either.
	coreExec(t, f.owner, "DELETE FROM provider.provider_platforms")
	staff := &identity.Claims{UserID: 8, Role: users.FacilityAdmin, FacilityID: 1}
	nullValue := regexp.MustCompile(`"([a-z_]+)":null`)
	optionalValues := map[string]bool{"doc_id": true}
	for _, c := range []struct {
		who  *identity.Claims
		path string
	}{
		{central, "/api/platform-provider/status"},
		{central, "/api/platform-provider/platforms"},
		{central, "/api/platform-provider/platforms?only=oidc_enabled"},
		{central, "/api/platform-provider/oidc/clients"},
		{central, "/api/platform-provider/subscriptions"},
		{central, "/api/platform-provider/allocations"},
		{central, "/api/platform-provider/launch-configs"},
		{staff, "/api/platform-provider/institution"},
		{central, "/api/platform-provider/institution?facility_id=2"},
		{residentOne, "/api/platform-provider/my-learning"},
	} {
		w := f.raw(c.who, "GET", c.path)
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", c.path, w.Code, w.Body.String())
			continue
		}
		for _, m := range nullValue.FindAllStringSubmatch(w.Body.String(), -1) {
			if !optionalValues[m[1]] {
				t.Errorf("%s returned null %s: %s", c.path, m[1], w.Body.String())
			}
		}
	}
	// Reads about a platform that doesn't exist answer with a message.
	for _, c := range []struct {
		who  *identity.Claims
		path string
	}{
		{central, "/api/platform-provider/platforms/1"},
		{central, "/api/platform-provider/allocations/1/resident-policy"},
		{staff, "/api/platform-provider/providers/1/access"},
		{residentOne, "/api/platform-provider/providers/1/courses/1/progress"},
		{residentOne, "/api/platform-provider/providers/1/courses/1/launch"},
	} {
		code, msg, _ := f.call(c.who, "GET", c.path, nil)
		if code != http.StatusBadRequest || msg == "" {
			t.Errorf("%s: %d %q", c.path, code, msg)
		}
	}
}
