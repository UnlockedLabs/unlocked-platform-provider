package canvas

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

func TestRestrictionsReadBackTheResidentRole(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "verified permissions", true: "upstream ignored restriction"}[broken], func(t *testing.T) {
			wanted := providers.RestrictionRequest{ScopeID: "7", Restrictions: map[string]string{"discussions": "read_only", "messaging": "off", "roster": "off", "collaborations": "off", "conferences": "off", "printing": "off"}}
			permissions, _, _, _ := rolePermissions(wanted.Restrictions)
			writes := 0
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				role := map[string]any{"id": 10, "label": "UnlockEd Resident allocation 7", "base_role_type": "StudentEnrollment", "workflow_state": "active"}
				switch {
				case r.Method == "GET" && r.URL.Path == "/api/v1/accounts/1/roles":
					_ = json.NewEncoder(w).Encode([]any{})
					return
				case r.Method == "POST" && r.URL.Path == "/api/v1/accounts/1/roles":
					writes++
					_ = r.ParseForm()
					if r.Form.Get("permissions[post_to_forum][enabled]") != "false" || r.Form.Get("permissions[read_forum][enabled]") != "true" || r.Form.Get("base_role_type") != "StudentEnrollment" {
						t.Error("Wrong resident role permissions")
					}
				case r.Method == "GET" && r.URL.Path == "/api/v1/accounts/1/roles/10":
					m := map[string]any{}
					for key, enabled := range permissions {
						m[key] = map[string]bool{"enabled": enabled}
					}
					if broken {
						m["post_to_forum"] = map[string]bool{"enabled": true}
					}
					role["permissions"] = m
				default:
					t.Errorf("Unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(400)
					return
				}
				_ = json.NewEncoder(w).Encode(role)
			}))
			defer upstream.Close()
			c, e := NewClient(upstream.URL, "fixture-key", "1", upstream.Client().Transport)
			if e != nil {
				t.Fatal(e)
			}
			result, e := c.ApplyRestrictions(context.Background(), wanted)
			if broken {
				if e == nil {
					t.Fatal("Ignored permission was reported verified")
				}
			} else if e != nil || !result.Verified || result.Reference != "10" || len(result.Enforced) != 5 || len(result.Unsupported) != 1 || result.Unsupported[0] != "printing" {
				t.Fatal(result, e)
			}
			if writes != 1 {
				t.Fatal("Wrong number of role writes")
			}
		})
	}
}
