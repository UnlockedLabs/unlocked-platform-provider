package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
)

func TestAccessKeyRoundTripAndPlaintextKeys(t *testing.T) {
	enc, err := encryptAccessKey("k", "canvas-token")
	if err != nil || enc == "canvas-token" {
		t.Fatal(enc, err)
	}
	if got, err := decryptAccessKey("k", enc); err != nil || got != "canvas-token" {
		t.Fatal(got, err)
	}
	if got, _ := decryptAccessKey("other", enc); got == "canvas-token" {
		t.Fatal("decrypted with the wrong key")
	}
	// A key stored in plain text doesn't decrypt and is used as stored.
	if _, err := decryptAccessKey("k", "short"); err == nil {
		t.Fatal("plain text key decrypted")
	}
}

func TestPlatformSetup(t *testing.T) {
	f := newFixture(t)
	f.refused(warden, "GET", "/api/platform-provider/platforms", nil, "System administrator access required")
	f.refused(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "canvas_oss", "name": "Plain", "base_url": "http://canvas", "state": "enabled"}, "The platform's base URL must use https")
	f.refused(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "brightspace", "name": "B", "base_url": "https://b.example.org", "state": "enabled"}, "Brightspace setup isn't available here yet.")
	f.refused(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "canvas_oss", "name": "X", "base_url": "https://x.example.org", "state": "on"}, "Choose enabled, disabled or archived")

	f.refused(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "canvas_oss", "name": "X", "base_url": "https://x.example.org", "access_key": "k", "state": "enabled"}, "This platform's address isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds it to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")
	f.refused(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "essential_ed", "name": "E", "base_url": "https://ee.example.org", "account_id": "5", "state": "enabled"}, "This platform's account ID is set from the platform, not entered")
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"account_id": "7"}, "A platform's account ID can't be changed")

	// Even a token's only account must be confirmed before saving.
	cv := f.canvasAccounts(`[{"id":4,"name":"Root","parent_account_id":null}]`)
	f.refused(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "canvas_cloud", "name": "New Canvas", "base_url": lmsOrigin, "access_key": "new-secret", "state": "disabled"}, "Confirm the Canvas account before adding the platform")
	var created models.Platform
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "canvas_cloud", "name": "New Canvas", "base_url": " " + lmsOrigin + " ", "account_id": "4", "access_key": "new-secret", "state": "disabled"}), &created)
	if created.ID == 0 || created.BaseURL != lmsOrigin || created.AccountID != "4" || created.CreateUserID == nil || *created.CreateUserID != central.UserID {
		t.Fatalf("%+v", created)
	}
	if cv.auth != "Bearer new-secret" {
		t.Fatal("lookup did not use the entered token")
	}
	var stored string
	_ = f.owner.QueryRow("SELECT access_key FROM provider.provider_platforms WHERE id=$1", created.ID).Scan(&stored)
	if stored == "new-secret" {
		t.Fatal("access key stored in plain text")
	}
	if key, err := decryptAccessKey(testAppKey, stored); err != nil || key != "new-secret" {
		t.Fatal("stored key does not decrypt with APP_KEY")
	}

	_, _, raw := f.call(central, "GET", "/api/platform-provider/platforms", nil)
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "access_key") {
		t.Fatal("access key returned:", string(raw))
	}
	var list []models.Platform
	_ = json.Unmarshal(raw, &list)
	if len(list) != 3 || list[len(list)-1].ID != created.ID {
		t.Fatalf("disabled platform should sort after enabled ones: %+v", list)
	}

	var updated models.Platform
	_ = json.Unmarshal(f.ok(central, "PATCH", "/api/platform-provider/platforms/"+itoa(created.ID), map[string]any{"state": "enabled", "access_key": "rotated", "account_id": "4"}), &updated)
	if updated.State != "enabled" || updated.Name != "New Canvas" || updated.AccountID != "4" || updated.UpdateUserID == nil {
		t.Fatalf("%+v", updated)
	}
	p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), created.ID)
	if p.AccessKey != "rotated" {
		t.Fatal("key not updated")
	}

	if code, _, _ := f.call(central, "DELETE", "/api/platform-provider/platforms/"+itoa(created.ID), nil); code != http.StatusNoContent {
		t.Fatal(code)
	}
	f.refused(central, "GET", "/api/platform-provider/platforms/"+itoa(created.ID), nil, "Platform not found")
	var deleted int
	_ = f.owner.QueryRow("SELECT count(*) FROM provider.provider_platforms WHERE id=$1 AND deleted_at IS NOT NULL", created.ID).Scan(&deleted)
	if deleted != 1 {
		t.Fatal("platform not soft-deleted")
	}
}

func TestPlainTextKeyStoredByProviderPlatformsStillWorks(t *testing.T) {
	f := newFixture(t)
	coreExec(t, f.owner, "UPDATE provider.provider_platforms SET access_key='legacy-plain' WHERE id=1")
	p, _, err := newServer(f.cfg).anyPlatform(t.Context(), 1)
	if err != nil || p.AccessKey != "legacy-plain" {
		t.Fatal(p.AccessKey, err)
	}
}

// fakeHydra is Hydra's admin API.
type fakeHydra struct {
	mu      sync.Mutex
	created int
	deleted []string
	bodies  []map[string]any // POST and PUT bodies
	puts    int
	patches map[string][]map[string]any
	clients map[string]map[string]any
	auth    string
}

func (h *fakeHydra) seen() (auth string, bodies []map[string]any, deleted []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.auth, append([]map[string]any{}, h.bodies...), append([]string{}, h.deleted...)
}

func (h *fakeHydra) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		h.auth = r.Header.Get("Authorization")
	}
	if h.clients == nil {
		h.clients = map[string]map[string]any{}
	}
	id := strings.TrimPrefix(r.URL.Path, "/admin/clients/")
	switch {
	case r.Method == "GET" && r.URL.Path == "/.well-known/openid-configuration":
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": "https://unlocked.example.org"})
	case r.Method == "POST" && r.URL.Path == "/admin/clients":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.bodies = append(h.bodies, body)
		id, secret := "client-"+itoa(uint(h.created+1)), "hydra-secret"
		if given, ok := body["client_id"].(string); ok {
			// A client registered with its own ID and secret.
			if h.clients[given] != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			id, secret = given, body["client_secret"].(string)
		}
		h.created++
		body["client_id"], body["client_secret"] = id, secret
		h.clients[id] = body
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": id, "client_name": body["client_name"], "client_secret": secret, "scope": body["scope"]})
	case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/admin/clients/"):
		if h.clients[id] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.bodies = append(h.bodies, body)
		h.puts++
		h.clients[id] = body
		_ = json.NewEncoder(w).Encode(body)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/admin/clients/"):
		if h.clients[id] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(h.clients[id])
	case r.Method == "PATCH" && strings.HasPrefix(r.URL.Path, "/admin/clients/"):
		var ops []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ops)
		if h.patches == nil {
			h.patches = map[string][]map[string]any{}
		}
		h.patches[id] = append(h.patches[id], ops...)
		if c := h.clients[id]; c != nil {
			for _, op := range ops {
				if path, _ := op["path"].(string); op["op"] == "replace" {
					c[strings.TrimPrefix(path, "/")] = op["value"]
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": id})
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/admin/clients/"):
		h.deleted = append(h.deleted, id)
		delete(h.clients, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type fakeCanvasAuth struct {
	mu   sync.Mutex
	fail bool
	// during, when set, runs while Canvas handles each request.
	during func()
	form   url.Values
	auth   string
	target string
}

func (c *fakeCanvasAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		c.form, _ = url.ParseQuery(string(raw))
	}
	c.auth = r.Header.Get("Authorization")
	c.target = r.Method + " " + r.URL.String()
	if c.during != nil {
		c.during()
	}
	if c.fail {
		return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{"errors":[]}`)), Header: http.Header{}, Request: r}, nil
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":42,"auth_type":"openid_connect"}`)), Header: http.Header{}, Request: r}, nil
}

func oidcFixture(t *testing.T) (*fixture, *fakeHydra, *fakeCanvasAuth) {
	f := newFixture(t)
	hydra := &fakeHydra{}
	srv := httptest.NewServer(hydra)
	t.Cleanup(srv.Close)
	cv := &fakeCanvasAuth{}
	f.cfg.OIDC = OIDCConfig{AppURL: "https://unlocked.example.org", HydraAdminURL: srv.URL, HydraPublicURL: srv.URL, OryToken: "ory-token"}
	f.cfg.Transport = cv
	f.h = Handler(f.cfg)
	return f, hydra, cv
}

func (f *fixture) ssoCheck() string {
	f.t.Helper()
	var out struct {
		Checks []struct{ ID, Status string } `json:"checks"`
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/subscriptions/test", map[string]any{"provider_id": 1, "policy": "unverified"}), &out)
	for _, c := range out.Checks {
		if c.ID == "sso_registration" {
			return c.Status
		}
	}
	return "missing"
}

func TestSignOnRegistration(t *testing.T) {
	f, hydra, cv := oidcFixture(t)
	if got := f.ssoCheck(); got != "fail" {
		t.Fatal("sso_registration before registering:", got)
	}
	var resp clientResponse
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true}), &resp)
	if resp.ClientID != "client-1" || resp.ClientSecret != "hydra-secret" || resp.AuthEndpoint != "https://unlocked.example.org/oauth2/auth" {
		t.Fatalf("%+v", resp)
	}
	auth, bodies, _ := hydra.seen()
	body := bodies[0]
	if auth != "Bearer ory-token" || body["token_endpoint_auth_method"] != "client_secret_post" || body["subject_type"] != "pairwise" || body["skip_consent"] != true {
		t.Fatalf("hydra request %v %v", auth, body)
	}
	if uris, _ := body["redirect_uris"].([]any); len(uris) != 1 || uris[0] != lmsOrigin+"/login/oauth2/callback" {
		t.Fatal(body["redirect_uris"])
	}
	if cv.target != "POST "+lmsOrigin+"/api/v1/accounts/1/authentication_providers" || cv.auth != "Bearer secret-key" ||
		cv.form.Get("auth_type") != "openid_connect" || cv.form.Get("client_id") != "client-1" || cv.form.Get("client_secret") != "hydra-secret" ||
		cv.form.Get("authorize_url") != "https://unlocked.example.org/oauth2/auth" || cv.form.Get("userinfo_endpoint") != "https://unlocked.example.org/userinfo" ||
		cv.form.Get("token_url") != "https://unlocked.example.org/oauth2/token" || cv.form.Get("jwks_uri") != "https://unlocked.example.org/.well-known/jwks.json" ||
		cv.form.Get("issuer") != "https://unlocked.example.org" ||
		cv.form.Get("login_attribute") != "preferred_username" {
		t.Fatalf("canvas request %s %s %v", cv.target, cv.auth, cv.form)
	}
	p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), 1)
	if p.ExternalAuthProviderID != "42" {
		t.Fatal("external auth provider ID not stored:", p.ExternalAuthProviderID)
	}
	var listed []models.Platform
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/platforms?only=oidc_enabled", nil), &listed)
	if len(listed) != 1 || listed[0].ID != 1 || listed[0].OidcID == 0 {
		t.Fatalf("%+v", listed)
	}
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true}, "Client already registered")

	// The setup check hands the stored ID to the connector.
	f.ok(central, "POST", "/api/platform-provider/subscriptions/test", map[string]any{"provider_id": 1, "policy": "unverified"})
	if f.lms.lastSetup.Options[canvas.OptionAuthenticationProviderID] != "42" {
		t.Fatal("setup check options:", f.lms.lastSetup.Options)
	}
	if got := f.ssoCheck(); got != "pass" {
		t.Fatal("sso_registration after registering:", got)
	}
}

// TestFailedCanvasRegistrationCanBeFinished checks a registration whose
// Canvas step fails keeps the client and says so, and that registering again
// finishes only the Canvas step, with the same client.
func TestFailedCanvasRegistrationCanBeFinished(t *testing.T) {
	f, _, cv := oidcFixture(t)
	cv.fail = true
	register := map[string]any{"provider_platform_id": 1, "auto_register": true}
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", register, errCanvasLoginNotRegistered.Error())
	p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), 1)
	var clients int
	_ = f.owner.QueryRow("SELECT count(*) FROM provider.oidc_clients").Scan(&clients)
	if p.ExternalAuthProviderID != "" || clients != 1 {
		t.Fatal(p.ExternalAuthProviderID, clients)
	}
	// Still failing: the same answer, and no second client.
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", register, errCanvasLoginNotRegistered.Error())
	cv.fail = false
	var resp clientResponse
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/oidc/clients", register), &resp)
	p, _, _ = newServer(f.cfg).anyPlatform(t.Context(), 1)
	_ = f.owner.QueryRow("SELECT count(*) FROM provider.oidc_clients").Scan(&clients)
	if p.ExternalAuthProviderID == "" || clients != 1 || resp.ClientID != "client-1" || cv.form.Get("client_id") != "client-1" {
		t.Fatalf("not finished: provider %q, clients %d, %+v", p.ExternalAuthProviderID, clients, resp)
	}
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", register, "Client already registered")
	// The list leaves the secret out.
	var listed []models.OIDCClient
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/oidc/clients", nil), &listed)
	if len(listed) != 1 || listed[0].ClientSecret != "" {
		t.Fatalf("client list: %+v", listed)
	}
}

// TestFinishingCanvasRegistrationHoldsNoTransaction checks Canvas is called,
// when a registration is finished, with no transaction holding the
// platform's row, and under the platform's sign-on lock.
func TestFinishingCanvasRegistrationHoldsNoTransaction(t *testing.T) {
	f, _, cv := oidcFixture(t)
	cv.fail = true
	register := map[string]any{"provider_platform_id": 1, "auto_register": true}
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", register, errCanvasLoginNotRegistered.Error())
	cv.fail = false
	var rowErr error
	signOnFree := true
	cv.during = func() {
		tx, err := f.owner.Begin()
		if err != nil {
			rowErr = err
			return
		}
		defer func() { _ = tx.Rollback() }()
		_, rowErr = tx.Exec("SELECT 1 FROM provider.provider_platforms WHERE id=1 FOR UPDATE NOWAIT")
		if err := tx.QueryRow("SELECT pg_try_advisory_lock(hashtextextended('lms-sign-on/1',0))").Scan(&signOnFree); err != nil {
			t.Error(err)
		}
		if signOnFree {
			_, _ = tx.Exec("SELECT pg_advisory_unlock(hashtextextended('lms-sign-on/1',0))")
		}
	}
	f.ok(central, "POST", "/api/platform-provider/oidc/clients", register)
	if rowErr != nil {
		t.Fatal("platform row locked during the Canvas call:", rowErr)
	}
	if signOnFree {
		t.Fatal("sign-on lock not held during the Canvas call")
	}
}

func TestCanvasRegistrationOnlyToAllowedOrigin(t *testing.T) {
	f, _, cv := oidcFixture(t)
	f.setPlatform(1, map[string]any{"base_url": "https://elsewhere.example.org"})
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true}, errCanvasLoginNotRegistered.Error())
	if cv.target != "" {
		t.Fatal("contacted a platform outside the allowed list:", cv.target)
	}
}

func TestSignOnRegistrationNeedsConfiguration(t *testing.T) {
	f := newFixture(t)
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1}, "Sign-in registration isn't configured on this service.")
	f.refused(warden, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1}, "System administrator access required")
}

func TestPlatformListPages(t *testing.T) {
	f := newFixture(t)
	f.setPlatform(1, map[string]any{"state": "archived"})
	f.ok(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "essential_ed", "name": "K", "base_url": "https://k.example.org", "state": "disabled"})
	page := func(q string) (ids []uint, meta pageMeta) {
		w := f.raw(central, "GET", "/api/platform-provider/platforms"+q)
		var out struct {
			Data []models.Platform `json:"data"`
			Meta pageMeta          `json:"meta"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		for _, p := range out.Data {
			ids = append(ids, p.ID)
		}
		return ids, out.Meta
	}
	// Enabled (2), then disabled (3), then archived (1), across pages.
	first, meta := page("?page=1&per_page=2")
	second, _ := page("?page=2&per_page=2")
	if len(first) != 2 || first[0] != 2 || first[1] != 3 || len(second) != 1 || second[0] != 1 {
		t.Fatal(first, second)
	}
	if meta != (pageMeta{CurrentPage: 1, LastPage: 2, PerPage: 2, Total: 3}) {
		t.Fatalf("%+v", meta)
	}
	if _, meta := page(""); meta.PerPage != 20 || meta.Total != 3 {
		t.Fatalf("defaults %+v", meta)
	}
	if ids, meta := page("?only=oidc_enabled"); len(ids) != 0 || meta.Total != 0 {
		t.Fatal(ids, meta)
	}
}

type fakeCanvasAccounts struct {
	mu     sync.Mutex
	status int
	body   string
	auth   string
	calls  int
}

func (c *fakeCanvasAccounts) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.auth = r.Header.Get("Authorization")
	if r.URL.Path != "/api/v1/accounts" {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: r}, nil
	}
	return &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(c.body)), Header: http.Header{}, Request: r}, nil
}

func (f *fixture) canvasAccounts(body string) *fakeCanvasAccounts {
	cv := &fakeCanvasAccounts{status: 200, body: body}
	f.cfg.Transport = cv
	f.h = Handler(f.cfg)
	return cv
}

func TestCanvasAccountChoice(t *testing.T) {
	f := newFixture(t)
	add := map[string]any{"type": "canvas_oss", "name": "District", "base_url": lmsOrigin, "access_key": "admin-token", "state": "enabled"}
	cv := f.canvasAccounts(`[{"id":1,"name":"Root","parent_account_id":null},{"id":9,"name":"Corrections","parent_account_id":1}]`)

	var accounts []canvas.Account
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/platforms/accounts", add), &accounts)
	if len(accounts) != 2 || accounts[1] != (canvas.Account{ID: "9", Name: "Corrections", ParentID: "1"}) {
		t.Fatal(accounts)
	}
	f.refused(warden, "POST", "/api/platform-provider/platforms/accounts", add, "System administrator access required")

	// Several accounts: the administrator must pick one of them.
	f.refused(central, "POST", "/api/platform-provider/platforms", add, "Confirm the Canvas account before adding the platform")
	add["account_id"] = "12"
	f.refused(central, "POST", "/api/platform-provider/platforms", add, "That account isn't one this access token administers")
	add["account_id"] = "9"
	var created models.Platform
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/platforms", add), &created)
	if created.AccountID != "9" {
		t.Fatalf("%+v", created)
	}

	// A token Canvas won't list accounts for.
	cv.mu.Lock()
	cv.status, cv.body = 401, `{"errors":[]}`
	cv.mu.Unlock()
	delete(add, "account_id")
	f.refused(central, "POST", "/api/platform-provider/platforms/accounts", add, "Canvas didn't list any accounts for this access token. Use a token from a Canvas account administrator.")
	f.refused(central, "POST", "/api/platform-provider/platforms/accounts", map[string]any{"type": "essential_ed", "base_url": lmsOrigin}, "Only Canvas and Kolibri platforms look up their account")
}

type unreachableCanvas struct{ hang bool }

func (u unreachableCanvas) RoundTrip(r *http.Request) (*http.Response, error) {
	if u.hang {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return nil, errors.New("dial tcp 10.0.0.9:443: connect: connection refused")
}

func TestUnreachableCanvasIsReportedNotSaved(t *testing.T) {
	old := accountLookupTimeout
	accountLookupTimeout = 200 * time.Millisecond
	t.Cleanup(func() { accountLookupTimeout = old })
	for _, hang := range []bool{false, true} {
		f := newFixture(t)
		f.cfg.Transport = unreachableCanvas{hang: hang}
		f.h = Handler(f.cfg)
		add := map[string]any{"type": "canvas_oss", "name": "District", "base_url": lmsOrigin, "access_key": "admin-token", "state": "enabled", "account_id": "1"}
		want := "Canvas couldn't be reached to look up the account. Check the base URL and try again."
		start := time.Now()
		f.refused(central, "POST", "/api/platform-provider/platforms/accounts", add, want)
		f.refused(central, "POST", "/api/platform-provider/platforms", add, want)
		if time.Since(start) > 2*time.Second {
			t.Fatal("lookup was not bounded")
		}
		var n int
		_ = f.owner.QueryRow("SELECT count(*) FROM provider.provider_platforms").Scan(&n)
		if n != 2 {
			t.Fatal("platform saved without reaching Canvas")
		}
	}
}

func TestEditRechecksCanvasAccount(t *testing.T) {
	f := newFixture(t)
	// Platform 1 is Canvas account 1 at lmsOrigin.
	cv := f.canvasAccounts(`[{"id":7,"name":"Other","parent_account_id":null}]`)

	f.ok(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"name": "Renamed", "state": "disabled"})
	if cv.calls != 0 {
		t.Fatal("Canvas contacted for a name change")
	}

	// A token that can't administer account 1 is refused, and nothing changes.
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"access_key": "wrong-account-token"}, "This access token doesn't administer the platform's Canvas account (1), which can't be changed. Use a token from an administrator of that account.")
	p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), 1)
	if p.AccessKey != "secret-key" || cv.auth != "Bearer wrong-account-token" {
		t.Fatal("key changed or lookup used the wrong token", p.AccessKey, cv.auth)
	}

	// An address change is checked with the stored token.
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"base_url": "https://elsewhere.example.org"}, "This platform's address isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds it to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")

	cv.mu.Lock()
	cv.body = `[{"id":1,"name":"Root","parent_account_id":null},{"id":7,"name":"Other","parent_account_id":1}]`
	cv.mu.Unlock()
	f.ok(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"access_key": "new-admin-token"})
	p, _, _ = newServer(f.cfg).anyPlatform(t.Context(), 1)
	if p.AccessKey != "new-admin-token" || p.AccountID != "1" {
		t.Fatal(p.AccessKey, p.AccountID)
	}

	// Canvas unreachable: a message, and the key stays as it was.
	old := accountLookupTimeout
	accountLookupTimeout = 200 * time.Millisecond
	t.Cleanup(func() { accountLookupTimeout = old })
	f.cfg.Transport = unreachableCanvas{hang: true}
	f.h = Handler(f.cfg)
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"access_key": "another"}, "Canvas couldn't be reached to look up the account. Check the base URL and try again.")
	p, _, _ = newServer(f.cfg).anyPlatform(t.Context(), 1)
	if p.AccessKey != "new-admin-token" {
		t.Fatal("key changed without reaching Canvas")
	}
}

func TestDuplicatePlatformsAreRefused(t *testing.T) {
	f := newFixture(t)
	// Platform 1 is Canvas account 1 at lmsOrigin.
	f.canvasAccounts(`[{"id":1,"name":"Root","parent_account_id":null},{"id":9,"name":"Sub","parent_account_id":1}]`)
	dup := "A platform for this address and account already exists"
	add := map[string]any{"type": "canvas_oss", "name": "Again", "base_url": strings.ToUpper(lmsOrigin[:8]) + lmsOrigin[8:] + "/", "access_key": "admin-token", "account_id": "1", "state": "enabled"}
	f.refused(central, "POST", "/api/platform-provider/platforms", add, dup)
	add["account_id"] = "9"
	f.ok(central, "POST", "/api/platform-provider/platforms", add)

	k := map[string]any{"type": "essential_ed", "name": "K", "base_url": "https://k.example.org", "state": "enabled"}
	f.ok(central, "POST", "/api/platform-provider/platforms", k)
	k["base_url"] = "https://K.example.org/"
	f.refused(central, "POST", "/api/platform-provider/platforms", k, dup)

	f.refused(central, "PATCH", "/api/platform-provider/platforms/2", map[string]any{"base_url": "https://k.example.org"}, dup)

	var n int
	_ = f.owner.QueryRow("SELECT count(*) FROM provider.provider_platforms").Scan(&n)
	if n != 4 {
		t.Fatal("platforms:", n)
	}
}

// TestBrowserAddressRedirects covers a Canvas browser address that differs
// from its API address. Pairwise clients need exactly one callback.
func TestBrowserAddressRedirects(t *testing.T) {
	f, hydra, _ := oidcFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "http://localhost:8087"})
	f.ok(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true})
	_, bodies, _ := hydra.seen()
	uris, _ := bodies[0]["redirect_uris"].([]any)
	if len(uris) != 1 || uris[0] != "http://localhost:8087/login/oauth2/callback" {
		t.Fatal(bodies[0]["redirect_uris"])
	}

	// A new address replaces the client's callbacks and the origins it
	// accepts; nothing is re-registered.
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://canvas.state.example"})
	hydra.mu.Lock()
	ops, created, deleted := hydra.patches["client-1"], hydra.created, len(hydra.deleted)
	cors := hydra.clients["client-1"]["allowed_cors_origins"]
	hydra.mu.Unlock()
	if created != 1 || deleted != 0 || len(ops) != 2 || ops[0]["path"] != "/redirect_uris" || ops[1]["path"] != "/allowed_cors_origins" {
		t.Fatalf("created %d deleted %d ops %v", created, deleted, ops)
	}
	if v, _ := ops[0]["value"].([]any); len(v) != 1 || v[0] != "https://canvas.state.example/login/oauth2/callback" {
		t.Fatal(ops[0]["value"])
	}
	if v, _ := cors.([]any); fmt.Sprint(v) != fmt.Sprint([]string{"https://unlocked.example.org", f.cfg.OIDC.HydraPublicURL, lmsOrigin, "https://canvas.state.example"}) {
		t.Fatal("origins:", cors)
	}
	var clients []models.OIDCClient
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/oidc/clients", nil), &clients)
	if len(clients) != 1 || clients[0].RedirectURIs != "https://canvas.state.example/login/oauth2/callback" {
		t.Fatalf("%+v", clients)
	}
}

// TestReconcileSignOn covers a production registration on a service later
// configured for development: Canvas's server-side sign-on addresses follow
// CANVAS_DEV_URL, while the browser's stays on APP_URL.
func TestReconcileSignOn(t *testing.T) {
	f, _, cv := oidcFixture(t)
	f.ok(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true})
	cfg := f.cfg
	cfg.OIDC.CanvasDevURL = "http://hydra:4444"
	ReconcileSignOn(t.Context(), cfg)
	cv.mu.Lock()
	defer cv.mu.Unlock()
	if cv.target != "PUT "+lmsOrigin+"/api/v1/accounts/1/authentication_providers/42" || cv.auth != "Bearer secret-key" {
		t.Fatal(cv.target, cv.auth)
	}
	if cv.form.Get("token_url") != "http://hydra:4444/oauth2/token" || cv.form.Get("userinfo_endpoint") != "http://hydra:4444/userinfo" ||
		cv.form.Get("jwks_uri") != "http://hydra:4444/.well-known/jwks.json" || cv.form.Get("issuer") != "https://unlocked.example.org" ||
		cv.form.Get("authorize_url") != "https://unlocked.example.org/oauth2/auth" {
		t.Fatal(cv.form)
	}
}

// TestReconcileRetries covers the service starting before the LMS.
func TestReconcileRetries(t *testing.T) {
	f, _, cv := oidcFixture(t)
	f.ok(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true})
	cfg := f.cfg
	cfg.OIDC.CanvasDevURL = "http://hydra:4444"
	saved := reconcileRetry
	reconcileRetry = 50 * time.Millisecond
	t.Cleanup(func() { reconcileRetry = saved })
	cv.mu.Lock()
	cv.fail = true
	cv.mu.Unlock()
	done := make(chan struct{})
	go func() { ReconcileSignOn(t.Context(), cfg); close(done) }()
	time.Sleep(120 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("reconcile stopped while Canvas was failing")
	default:
	}
	cv.mu.Lock()
	cv.fail = false
	cv.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile did not finish once Canvas answered")
	}
	cv.mu.Lock()
	defer cv.mu.Unlock()
	if cv.form.Get("token_url") != "http://hydra:4444/oauth2/token" {
		t.Fatal(cv.form)
	}
}

func TestKolibriIsAddedLikeCanvas(t *testing.T) {
	f, _, _ := oidcFixture(t)
	f.cfg.Transport = fakeKolibriFacilities{}
	f.cfg.AllowedOrigins = append(f.cfg.AllowedOrigins, "https://kolibri.example.org")
	f.h = Handler(f.cfg)
	const main, other = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	login := `{"username":"svc","password":"pw"}`
	add := map[string]any{"type": "kolibri", "name": "Kolibri", "base_url": "https://kolibri.example.org", "access_key": login, "state": "enabled"}

	var found []accountChoice
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/platforms/accounts", add), &found)
	if len(found) != 1 || found[0].ID != main || found[0].Name != "Main" {
		t.Fatal("must list only the facility the login administers", found)
	}
	bad := map[string]any{"type": "kolibri", "base_url": "https://kolibri.example.org", "access_key": `{"username":"svc","password":"wrong"}`}
	f.refused(central, "POST", "/api/platform-provider/platforms/accounts", bad, "Kolibri didn't accept this username and password as an administrator of any facility. Use a facility admin account.")
	f.refused(central, "POST", "/api/platform-provider/platforms", add, "Confirm the Kolibri facility before adding the platform")
	add["account_id"] = other
	f.refused(central, "POST", "/api/platform-provider/platforms", add, "That facility isn't one this Kolibri login administers")
	add["account_id"] = main
	var p models.Platform
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/platforms", add), &p)
	if p.ID == 0 || p.AccountID != main || p.Type != providerplatforms.Kolibri {
		t.Fatal(p)
	}
	id := itoa(p.ID)
	f.refused(central, "PATCH", "/api/platform-provider/platforms/"+id, map[string]any{"access_key": `{"username":"svc","password":"wrong"}`}, "Kolibri didn't accept this username and password as an administrator of any facility. Use a facility admin account.")
	f.ok(central, "PATCH", "/api/platform-provider/platforms/"+id, map[string]any{"name": "Kolibri Library", "access_key": `{"username":"svc","password":"rotated"}`})
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": p.ID}, "Kolibri doesn't use OpenID Connect sign-on: UnlockEd signs residents in when they open a class.")
	if rec := f.raw(central, "DELETE", "/api/platform-provider/platforms/"+id); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
}

// fakeKolibriFacilities administers facility "aaaa…" and not "bbbb…".
type fakeKolibriFacilities struct{}

func (fakeKolibriFacilities) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := func(code int, body string, header http.Header) (*http.Response, error) {
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: header, Request: r}, nil
	}
	const main, other = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/public/v1/facility/":
		return resp(200, `[{"id":"`+main+`","name":"Main"},{"id":"`+other+`","name":"Other"}]`, nil)
	case r.Method == "GET" && r.URL.Path == "/api/auth/session/":
		return resp(405, "", http.Header{"Set-Cookie": {"kolibri_csrftoken=tok; Path=/"}})
	case r.Method == "POST" && r.URL.Path == "/api/auth/session/":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get("X-CSRFToken") != "tok" || body["username"] != "svc" || (body["password"] != "pw" && body["password"] != "rotated") || body["facility"] != main {
			return resp(400, `[{"id":"INVALID_CREDENTIALS"}]`, nil)
		}
		return resp(200, `{"user_id":"cccccccccccccccccccccccccccccccc","kind":["admin"],"facility_id":"`+main+`"}`, http.Header{"Set-Cookie": {"kolibri=s; Path=/"}})
	}
	return resp(404, "", nil)
}

func TestSignOnClientsCarryOnlyTheDeploymentsAddresses(t *testing.T) {
	s := &server{Config: Config{OIDC: OIDCConfig{AppURL: "https://unlocked.state.example", HydraAdminURL: "http://hydra:4445"}}}
	p := models.Platform{Type: providerplatforms.CanvasCloud, BaseURL: "https://state.instructure.com"}
	body := s.hydraClientBody(p, "https://State.Instructure.com/", []string{"https://state.instructure.com/login/oauth2/callback"})
	got, _ := body["allowed_cors_origins"].([]string)
	want := []string{"https://unlocked.state.example", "https://state.instructure.com"}
	if !slices.Equal(got, want) {
		t.Fatalf("allowed_cors_origins %v, want %v", got, want)
	}
	// In development UnlockEd is on 127.0.0.1, so its origin is too.
	s.OIDC.AppURL, s.OIDC.HydraPublicURL = "http://127.0.0.1", "http://hydra:4444"
	got, _ = s.hydraClientBody(p, "http://localhost:8087", nil)["allowed_cors_origins"].([]string)
	want = []string{"http://127.0.0.1", "http://hydra:4444", "https://state.instructure.com", "http://localhost:8087"}
	if !slices.Equal(got, want) {
		t.Fatalf("development: %v, want %v", got, want)
	}
}

// TestVerifiedAgreementNeedsItsDetails checks a confirmed seat policy without
// the details it requires is refused with the fields named, by save and by
// Test setup alike, and that a saved one records who verified it.
func TestVerifiedAgreementNeedsItsDetails(t *testing.T) {
	f := newFixture(t)
	sub := map[string]any{
		"provider_id": 1, "product": "Courses", "quantity": 3, "policy": "non_reusable",
		"vendor_confirmed": true, "starts_at": day(-30), "ends_at": day(300), "covered_facility_ids": []uint{1},
		"customer_reference": "CUST-1",
	}
	f.refused(central, "PUT", "/api/platform-provider/subscriptions", sub,
		"A confirmed seat policy needs its agreement details. Fill in: Contract or order number, Vendor counting rules, Vendor reassignment rules, Contract evidence, Vendor rules verified on")
	var out struct {
		FieldErrors map[string]string `json:"field_errors"`
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/subscriptions/test", sub), &out)
	for _, key := range []string{"contract_reference", "counting_rules", "reassignment_rules", "evidence_reference", "verified_on"} {
		if out.FieldErrors[key] != "Required for a confirmed seat policy." {
			t.Error(key, out.FieldErrors)
		}
	}
	if _, flagged := out.FieldErrors["customer_reference"]; flagged {
		t.Error("filled field flagged")
	}
	// Seat reuse not confirmed needs none of them.
	f.ok(central, "PUT", "/api/platform-provider/subscriptions", map[string]any{"provider_id": 1, "product": "Courses", "quantity": 3, "policy": "unverified"})
	for k, v := range map[string]any{"contract_reference": "PO-1", "counting_rules": "one per resident", "reassignment_rules": "per term", "evidence_reference": "signed order", "verified_on": day(-1)} {
		sub[k] = v
	}
	var saved models.Subscription
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/subscriptions", sub), &saved)
	if saved.VerifiedBy == nil || *saved.VerifiedBy != central.UserID || !saved.VendorConfirmed {
		t.Fatalf("verified agreement saved as %+v", saved)
	}
	var verifiedBy *int64
	if err := f.db.Raw("SELECT verified_by FROM lms_subscriptions WHERE id=?", saved.ID).Row().Scan(&verifiedBy); err != nil || verifiedBy == nil {
		t.Fatal("verified_by not stored:", verifiedBy, err)
	}
	// Going back to unverified clears the confirmation.
	sub["id"], sub["policy"] = saved.ID, "unverified"
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/subscriptions", sub), &saved)
	if saved.VerifiedBy != nil || saved.VendorConfirmed {
		t.Fatalf("unverified agreement saved as %+v", saved)
	}
}

// TestSetupCheckReadsTheFormAsSaveDoes checks Test setup treats an empty
// policy and padded text as save does, so it doesn't flag a form save takes.
func TestSetupCheckReadsTheFormAsSaveDoes(t *testing.T) {
	f := newFixture(t)
	form := map[string]any{"provider_id": 1, "product": strings.Repeat(" ", 10) + "Courses", "quantity": 1, "renewal_notes": strings.Repeat("x", 4000) + "  "}
	var out struct {
		FieldErrors map[string]string `json:"field_errors"`
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/subscriptions/test", form), &out)
	if len(out.FieldErrors) != 0 {
		t.Fatal(out.FieldErrors)
	}
	f.ok(central, "PUT", "/api/platform-provider/subscriptions", form)
}

// TestHugeSeatQuantityIsRefused checks a seat count past what the tables
// hold is a clear refusal, not a failed save. database's own test covers an
// allocation's.
func TestHugeSeatQuantityIsRefused(t *testing.T) {
	f := newFixture(t)
	f.refused(central, "PUT", "/api/platform-provider/subscriptions", map[string]any{"provider_id": 1, "product": "Courses", "quantity": 3000000000, "policy": "unverified"}, "Choose a platform and a seat quantity from 0 to 1,000,000")
}

// TestFailedLaunchShowsAPage checks Open course, which the browser opens as
// a page, gets a readable page when the launch can't go ahead, and a page's
// own request still gets JSON.
func TestFailedLaunchShowsAPage(t *testing.T) {
	f := newFixture(t)
	path := "/api/platform-provider/providers/1/courses/5/launch"
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer svc")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	if err := identity.SetClaimsHeader(req, residentOne); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	body := w.Body.String()
	if w.Code != 400 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(body, "<p>Apply resident restrictions for this facility on Platform Setup before enrolling residents or opening courses</p>") || !strings.Contains(body, `href="/learning-platforms/my-learning"`) {
		t.Fatalf("%d %s %s", w.Code, w.Header().Get("Content-Type"), body)
	}
	f.refused(residentOne, "GET", path, nil, "Apply resident restrictions for this facility on Platform Setup before enrolling residents or opening courses")
}

// TestDatabaseFailureIsNotAUserMessage checks a launch whose launch settings
// can't be read answers 500, not the 400 for settings that aren't saved.
func TestDatabaseFailureIsNotAUserMessage(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	path := "/api/platform-provider/providers/1/courses/5/launch"
	f.refused(residentOne, "GET", path, nil, "Staff must finish configuring platform launch")
	coreExec(t, f.owner, "ALTER TABLE provider.lms_launch_configs RENAME TO lms_launch_configs_gone")
	code, msg, _ := f.call(residentOne, "GET", path, nil)
	if code != http.StatusInternalServerError || msg == "Staff must finish configuring platform launch" {
		t.Fatalf("got %d %q, want a 500", code, msg)
	}
}
