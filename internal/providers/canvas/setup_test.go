package canvas

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSetupCheckIsReadOnlyAndDoesNotClaimWriteOrSSOProof(t *testing.T) {
	const idp = "https://unlocked.test/saml"
	for _, tc := range []struct {
		name       string
		code       int
		permission bool
		tools      string
		entity     string
	}{
		{"valid", 200, true, "[]", idp},
		{"denied credential", 401, true, "[]", idp},
		{"missing permission", 200, false, "[]", idp},
		{"invite tool installed", 200, true, `[{"name":"Zoom"}]`, idp},
		{"UnlockEd's entity ID changed", 200, true, "[]", "https://old.unlocked.test/saml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" {
					t.Fatal("setup test mutated Canvas")
				}
				if r.Header.Get("Authorization") != "Bearer secret-fixture" {
					t.Error("missing credential")
				}
				switch r.URL.Path {
				case "/api/v1/accounts/1":
					w.WriteHeader(tc.code)
					_, _ = fmt.Fprint(w, `{"id":1,"workflow_state":"active"}`)
				case "/api/v1/accounts/1/courses":
					_, _ = fmt.Fprint(w, `[]`)
				case "/api/v1/accounts/1/permissions":
					_, _ = fmt.Fprintf(w, `{"manage_user_logins":true,"manage_sis":%t}`, tc.permission)
				case "/api/v1/accounts/1/external_tools":
					if r.URL.Query().Get("include_parents") != "true" {
						t.Error("parent account tools not included")
					}
					if r.URL.Query().Get("placement") == "conference_selection" {
						_, _ = fmt.Fprint(w, tc.tools)
					} else {
						_, _ = fmt.Fprint(w, `[]`)
					}
				case "/api/v1/accounts/1/authentication_providers/3":
					_, _ = fmt.Fprintf(w, `{"id":3,"auth_type":"saml","idp_entity_id":%q}`, tc.entity)
				default:
					t.Error("unexpected setup request", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			client, _ := NewClient(server.URL, "secret-fixture", "1", server.Client().Transport)
			checks := client.CheckSetup(context.Background(), "3", idp)
			raw, _ := json.Marshal(checks)
			if strings.Contains(string(raw), "secret-fixture") {
				t.Fatal("setup results leaked a credential")
			}
			failures, untested, manual := 0, 0, 0
			for _, v := range checks {
				switch v.Status {
				case "fail":
					failures++
				case "not_tested":
					untested++
				case "manual":
					manual++
				}
			}
			wantFailures := 0
			if !tc.permission || tc.tools != "[]" || tc.entity != idp {
				wantFailures = 1
			}
			if tc.code == 401 {
				if failures != 1 || calls != 1 {
					t.Fatal(checks, calls)
				}
			} else if untested != 2 || manual != 1 || failures != wantFailures {
				t.Fatal(checks)
			}
			if tc.entity != idp && !strings.Contains(string(raw), "expects UnlockEd as "+tc.entity) {
				t.Fatal("old entity ID not named", string(raw))
			}
			if tc.tools != "[]" && !strings.Contains(string(raw), "Zoom (conference)") {
				t.Fatal("installed tool not named", string(raw))
			}
		})
	}
}
