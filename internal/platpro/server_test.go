package platpro

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/identity"

	"unlocked-platform-provider/internal/providers"
)

type fakeStore struct{ err error }

func (f fakeStore) SchemaVersion(context.Context) (int64, error) { return 1, f.err }

func request(t *testing.T, h http.Handler, token string, claims *identity.Claims) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", "/api/platform-provider/status", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if claims != nil {
		if err := identity.SetClaimsHeader(r, claims); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestStatusRequiresServiceTokenAndIdentity(t *testing.T) {
	registry, _ := providers.NewRegistry()
	h := Handler(Config{Token: "svc", Store: fakeStore{}, Registry: registry})
	admin := &identity.Claims{UserID: 1, Role: "system_admin"}
	for name, tc := range map[string]struct {
		token  string
		claims *identity.Claims
		want   int
	}{
		"valid":          {"svc", admin, 200},
		"no token":       {"", admin, 401},
		"wrong token":    {"other", admin, 401},
		"no identity":    {"svc", nil, 401},
		"empty identity": {"svc", &identity.Claims{}, 401},
	} {
		t.Run(name, func(t *testing.T) {
			if w := request(t, h, tc.token, tc.claims); w.Code != tc.want {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	// An unconfigured token must reject everything.
	if w := request(t, Handler(Config{Store: fakeStore{}, Registry: registry}), "", admin); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestStatusReportsConnectedWithNoProviders(t *testing.T) {
	registry, _ := providers.NewRegistry()
	w := request(t, Handler(Config{Token: "svc", Store: fakeStore{}, Registry: registry}), "svc", &identity.Claims{UserID: 2, Role: "facility_admin"})
	var body struct {
		Message string `json:"message"`
		Data    struct {
			Status        string                 `json:"status"`
			Service       string                 `json:"service"`
			SchemaVersion int64                  `json:"schema_version"`
			Providers     []providers.Descriptor `json:"providers"`
			CallerRole    string                 `json:"caller_role"`
		} `json:"data"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	if body.Data.Status != "connected" || body.Data.Service != Service || body.Data.SchemaVersion != 1 || body.Data.Providers == nil || len(body.Data.Providers) != 0 || body.Data.CallerRole != "facility_admin" {
		t.Fatalf("%+v", body.Data)
	}
}

func TestStatusReportsDatabaseFailureWithoutDetail(t *testing.T) {
	registry, _ := providers.NewRegistry()
	w := request(t, Handler(Config{Token: "svc", Store: fakeStore{err: errors.New("password authentication failed for user unlocked")}, Registry: registry}), "svc", &identity.Claims{UserID: 1})
	if w.Code != 503 || json.Valid(w.Body.Bytes()) == false || strings.Contains(w.Body.String(), "password") {
		t.Fatal(w.Code, w.Body.String())
	}
}
