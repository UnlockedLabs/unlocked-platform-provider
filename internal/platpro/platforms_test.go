package platpro

import (
	"context"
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

	"unlocked-platform-provider/internal/providers/canvas"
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
	var created platform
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
	var list []platform
	_ = json.Unmarshal(raw, &list)
	if len(list) != 3 || list[len(list)-1].ID != created.ID {
		t.Fatalf("disabled platform should sort after enabled ones: %+v", list)
	}

	var updated platform
	_ = json.Unmarshal(f.ok(central, "PATCH", "/api/platform-provider/platforms/"+itoa(created.ID), map[string]any{"state": "enabled", "access_key": "rotated", "account_id": "4"}), &updated)
	if updated.State != "enabled" || updated.Name != "New Canvas" || updated.AccountID != "4" || updated.UpdateUserID == nil {
		t.Fatalf("%+v", updated)
	}
	p, _, _ := (&server{Config: f.cfg}).anyPlatform(t.Context(), created.ID)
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
	p, _, err := (&server{Config: f.cfg}).anyPlatform(t.Context(), 1)
	if err != nil || p.AccessKey != "legacy-plain" {
		t.Fatal(p.AccessKey, err)
	}
}

// fakeHydra is Hydra's admin API: it keeps clients, and records what it was
// sent.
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

// seen returns what Hydra has received so far.
func (h *fakeHydra) seen() (auth string, bodies []map[string]any, deleted []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.auth, append([]map[string]any{}, h.bodies...), append([]string{}, h.deleted...)
}

// client returns Hydra's client id, or nil.
func (h *fakeHydra) client(id string) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clients[id]
}

// wipe forgets every client, as a Hydra set up again would.
func (h *fakeHydra) wipe() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients = nil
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
			// A client registered with its own ID and secret (Kolibri's).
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

// fakeCanvasAuth answers Canvas's authentication provider API.
type fakeCanvasAuth struct {
	mu     sync.Mutex
	fail   bool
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

// ssoCheck returns the status of the setup check's sso_registration item.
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
	p, _, _ := (&server{Config: f.cfg}).anyPlatform(t.Context(), 1)
	if p.ExternalAuthProviderID != "42" {
		t.Fatal("external auth provider ID not stored:", p.ExternalAuthProviderID)
	}
	var listed []platform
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

	// Recreate replaces the Hydra client and the Canvas registration.
	var clients []oidcClient
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/oidc/clients", nil), &clients)
	if len(clients) != 1 {
		t.Fatal(clients)
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/oidc/clients/"+itoa(clients[0].ID)+"/recreate", nil), &resp)
	_, _, deleted := hydra.seen()
	if resp.ClientID != "client-2" || len(deleted) != 1 || deleted[0] != "client-1" || cv.form.Get("client_id") != "client-2" {
		t.Fatalf("%+v deleted=%v", resp, deleted)
	}
	var live int
	_ = f.owner.QueryRow("SELECT count(*) FROM provider.oidc_clients WHERE deleted_at IS NULL").Scan(&live)
	if live != 1 {
		t.Fatal("old client not removed:", live)
	}
}

func TestFailedCanvasRegistrationKeepsClient(t *testing.T) {
	f, _, cv := oidcFixture(t)
	cv.fail = true
	f.ok(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true})
	p, _, _ := (&server{Config: f.cfg}).anyPlatform(t.Context(), 1)
	var clients int
	_ = f.owner.QueryRow("SELECT count(*) FROM provider.oidc_clients").Scan(&clients)
	if p.ExternalAuthProviderID != "" || clients != 1 {
		t.Fatal(p.ExternalAuthProviderID, clients)
	}
}

func TestCanvasRegistrationOnlyToAllowedOrigin(t *testing.T) {
	f, _, cv := oidcFixture(t)
	f.setPlatform(1, map[string]any{"base_url": "https://elsewhere.example.org"})
	f.ok(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 1, "auto_register": true})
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
			Data []platform `json:"data"`
			Meta pageMeta   `json:"meta"`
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

// fakeCanvasAccounts answers GET /api/v1/accounts with a fixed body.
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

// canvasAccounts makes Canvas list body as the token's accounts.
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
	var created platform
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
	f.refused(central, "POST", "/api/platform-provider/platforms/accounts", map[string]any{"type": "essential_ed", "base_url": lmsOrigin}, "Only Canvas platforms look up their account")
}

// unreachableCanvas fails every request the way a down or hanging Canvas does.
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

	// Changes that don't touch the connection don't contact Canvas.
	f.ok(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"name": "Renamed", "state": "disabled"})
	if cv.calls != 0 {
		t.Fatal("Canvas contacted for a name change")
	}

	// A token that can't administer account 1 is refused, and nothing changes.
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"access_key": "wrong-account-token"}, "This access token doesn't administer the platform's Canvas account (1), which can't be changed. Use a token from an administrator of that account.")
	p, _, _ := (&server{Config: f.cfg}).anyPlatform(t.Context(), 1)
	if p.AccessKey != "secret-key" || cv.auth != "Bearer wrong-account-token" {
		t.Fatal("key changed or lookup used the wrong token", p.AccessKey, cv.auth)
	}

	// An address change is checked with the stored token.
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"base_url": "https://elsewhere.example.org"}, "This platform's address isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds it to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")

	// A token that does administer account 1 is saved.
	cv.mu.Lock()
	cv.body = `[{"id":1,"name":"Root","parent_account_id":null},{"id":7,"name":"Other","parent_account_id":1}]`
	cv.mu.Unlock()
	f.ok(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"access_key": "new-admin-token"})
	p, _, _ = (&server{Config: f.cfg}).anyPlatform(t.Context(), 1)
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
	p, _, _ = (&server{Config: f.cfg}).anyPlatform(t.Context(), 1)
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

	// Moving Essential Ed (platform 2) onto the other platform's address is
	// refused too.
	f.refused(central, "PATCH", "/api/platform-provider/platforms/2", map[string]any{"base_url": "https://k.example.org"}, dup)

	var n int
	_ = f.owner.QueryRow("SELECT count(*) FROM provider.provider_platforms").Scan(&n)
	if n != 4 {
		t.Fatal("platforms:", n)
	}
}

// TestBrowserAddressRedirects covers Canvas reached by browsers at an address
// other than its API address: registration uses the browser address's
// callback (one only, as pairwise clients need), and saving a new browser
// address updates the registered client in place.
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
	var clients []oidcClient
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/oidc/clients", nil), &clients)
	if len(clients) != 1 || clients[0].RedirectURIs != "https://canvas.state.example/login/oauth2/callback" {
		t.Fatalf("%+v", clients)
	}
}

// TestReconcileSignOn covers a registration made under the production
// default (Canvas's server calls to APP_URL) on a service later configured
// for development: at startup Canvas's server-side sign-on addresses follow
// CANVAS_DEV_URL, while the browser's sign-in address stays on APP_URL.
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

// TestReconcileRetries covers the service starting before the LMS: a pass
// that fails is retried until one succeeds.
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

func TestKolibriSignOnIsTheDeployments(t *testing.T) {
	f, hydra, _ := oidcFixture(t)
	f.cfg.OIDC.KolibriClientID, f.cfg.OIDC.KolibriClientSecret = "kolibri-signin", "deployment-secret"
	f.h = Handler(f.cfg)
	f.addKolibri("K", "https://k.example.org")
	managed := "Kolibri comes with this deployment. Its address, login and sign-in are set by the deployment."
	f.refused(central, "POST", "/api/platform-provider/oidc/clients", map[string]any{"provider_platform_id": 3}, managed)
	s := &server{Config: f.cfg}
	if err := s.ensureKolibriSignOn(context.Background(), platform{ID: 3, Type: providerplatforms.Kolibri, Name: "K", BaseURL: "https://k.example.org"}); err != nil {
		t.Fatal(err)
	}
	var stored []oidcClient
	f.db.Where("provider_platform_id = ?", 3).Find(&stored)
	if len(stored) != 1 || stored[0].ClientID != "kolibri-signin" || stored[0].ClientSecret != "" {
		t.Fatalf("stored %+v", stored)
	}
	f.refused(central, "POST", "/api/platform-provider/oidc/clients/"+itoa(stored[0].ID)+"/recreate", nil, managed)
	if _, _, deleted := hydra.seen(); len(deleted) != 0 {
		t.Fatal("recreate deleted the deployment's client:", deleted)
	}
	body := hydra.client("kolibri-signin")
	if body["client_secret"] != "deployment-secret" || body["subject_type"] != "public" || body["token_endpoint_auth_method"] != "client_secret_basic" {
		t.Fatalf("hydra client %v", body)
	}
	if uris, _ := body["redirect_uris"].([]any); len(uris) != 1 || uris[0] != "https://k.example.org/oidccallback/" {
		t.Fatal(body["redirect_uris"])
	}
}

func TestKolibriRedirectURIs(t *testing.T) {
	p := platform{Type: providerplatforms.Kolibri, BaseURL: "http://kolibri:8000"}
	if got := redirectURIs(p, ""); len(got) != 1 || got[0] != "http://kolibri:8000/oidccallback/" {
		t.Fatal(got)
	}
	if got := redirectURIs(p, "https://kolibri.example.org/"); len(got) != 1 || got[0] != "https://kolibri.example.org/oidccallback/" {
		t.Fatal("the browser address decides the callback:", got)
	}
}

// addKolibri stores a Kolibri platform directly; adding the deployment's
// Kolibri is tested in TestDeploymentKolibri.
func (f *fixture) addKolibri(name, base string) {
	f.t.Helper()
	p := platform{Type: providerplatforms.Kolibri, Name: name, BaseURL: base, AccountID: "0123456789abcdef0123456789abcdef", State: stateEnabled}
	if err := f.db.Create(&p).Error; err != nil {
		f.t.Fatal(err)
	}
}

// fakeKolibriFacilities answers Kolibri's facility list and session sign-in:
// the service's account administers facility "aaaa…" and not "bbbb…".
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

func TestDeploymentKolibri(t *testing.T) {
	f, hydra, _ := oidcFixture(t)
	f.cfg.Transport = fakeKolibriFacilities{}
	f.cfg.OIDC.KolibriClientID, f.cfg.OIDC.KolibriClientSecret = "kolibri-signin", "deployment-secret"
	f.cfg.AllowedOrigins = append(f.cfg.AllowedOrigins, "https://kolibri.example.org")
	f.cfg.Kolibri = KolibriDeployment{BaseURL: "https://kolibri.example.org/", BrowserURL: "https://learn.example.org", Username: "svc", Password: "nope"}
	s := &server{Config: f.cfg}
	ctx := context.Background()

	// A login Kolibri refuses adds nothing.
	if err := s.ensureKolibriOnce(ctx); err == nil || f.count("provider_platforms", "type = 'kolibri'") != 0 {
		t.Fatal("added with a refused login:", err)
	}

	f.cfg.Kolibri.Password = "pw"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal("a second pass:", err)
	}
	var list []platform
	list, err := s.loadPlatforms(f.db.Where("type = 'kolibri'"))
	if err != nil || len(list) != 1 {
		t.Fatalf("one Kolibri platform: %+v %v", list, err)
	}
	p := list[0]
	if p.Name != "Kolibri" || p.BaseURL != "https://kolibri.example.org" || p.AccountID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || p.State != stateEnabled || p.AccessKey != `{"username":"svc","password":"pw"}` || p.CreateUserID != nil {
		t.Fatalf("%+v", p)
	}
	var stored platform
	f.db.Where("id = ?", p.ID).Take(&stored)
	if strings.Contains(stored.AccessKey, "pw") {
		t.Fatal("the login is stored encrypted")
	}
	var launch launchConfig
	if err := f.db.Where("provider_id = ?", p.ID).Take(&launch).Error; err != nil || launch.PublicOrigin != "https://learn.example.org" || launch.ActorID != 9 {
		t.Fatalf("browser address %+v %v", launch, err)
	}
	var clients []oidcClient
	f.db.Where("provider_platform_id = ?", p.ID).Find(&clients)
	if len(clients) != 1 || clients[0].ClientID != "kolibri-signin" || clients[0].CreateUserID != nil {
		t.Fatalf("sign-in client %+v", clients)
	}
	_, bodies, _ := hydra.seen()
	if uris, _ := bodies[len(bodies)-1]["redirect_uris"].([]any); len(uris) != 1 || uris[0] != "https://learn.example.org/oidccallback/" {
		t.Fatal("callback on the browser address:", uris)
	}

	// A new kolibri-admin secret replaces the stored login.
	f.cfg.Kolibri.Password = "rotated"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.anyPlatform(ctx, p.ID); got.AccessKey != `{"username":"svc","password":"rotated"}` {
		t.Fatal("login not updated:", got.AccessKey)
	}

	// Administrators can rename, disable and archive it; the rest is the
	// deployment's.
	id := itoa(p.ID)
	add := map[string]any{"type": "kolibri", "name": "Another", "base_url": "https://kolibri.example.org", "access_key": `{"username":"svc","password":"pw"}`, "state": "enabled"}
	f.refused(central, "POST", "/api/platform-provider/platforms", add, "Kolibri comes with this deployment and is added to Learning Platforms automatically.")
	managed := "Kolibri comes with this deployment. Its address, login and sign-in are set by the deployment."
	f.refused(central, "PATCH", "/api/platform-provider/platforms/"+id, map[string]any{"base_url": "https://other.example.org"}, managed)
	f.refused(central, "PATCH", "/api/platform-provider/platforms/"+id, map[string]any{"access_key": `{"username":"x","password":"y"}`}, managed)
	f.refused(central, "PATCH", "/api/platform-provider/platforms/"+id, map[string]any{"type": "canvas_oss"}, managed)
	f.refused(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": p.ID, "public_origin": "https://elsewhere.example.org"}, managed)
	f.refused(central, "DELETE", "/api/platform-provider/platforms/"+id, nil, "Kolibri comes with this deployment, so it can't be deleted. Disable or archive it instead.")
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"type": "kolibri"}, "Kolibri comes with this deployment and is added to Learning Platforms automatically.")
	f.ok(central, "PATCH", "/api/platform-provider/platforms/"+id, map[string]any{"name": "Kolibri Library", "state": "disabled", "type": "kolibri", "base_url": "https://kolibri.example.org/"})
	if got, _, _ := s.anyPlatform(ctx, p.ID); got.Name != "Kolibri Library" || got.State != stateDisabled {
		t.Fatalf("%+v", got)
	}
}

func TestDeploymentKolibriSettings(t *testing.T) {
	if (KolibriDeployment{}).Configured() {
		t.Fatal("no settings, no Kolibri")
	}
	good := KolibriDeployment{BaseURL: "https://kolibri-api:8448", BrowserURL: "http://127.0.0.1:8000", Username: "svc", Password: "pw"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []KolibriDeployment{
		{BaseURL: "https://kolibri-api:8448"},
		{BaseURL: "http://kolibri:8000", BrowserURL: good.BrowserURL, Username: "svc", Password: "pw"},
		{BaseURL: "https://kolibri-api:8448/sub", BrowserURL: good.BrowserURL, Username: "svc", Password: "pw"},
		{BaseURL: good.BaseURL, BrowserURL: "http://kolibri.example.org", Username: "svc", Password: "pw"},
		// Spaces or line breaks in the username, line breaks in the password
		// (a secret file's trailing newline), a login too long to store.
		{BaseURL: good.BaseURL, BrowserURL: good.BrowserURL, Username: "svc admin", Password: "pw"},
		{BaseURL: good.BaseURL, BrowserURL: good.BrowserURL, Username: "svc\n", Password: "pw"},
		{BaseURL: good.BaseURL, BrowserURL: good.BrowserURL, Username: " svc", Password: "pw"},
		{BaseURL: good.BaseURL, BrowserURL: good.BrowserURL, Username: "svc", Password: "pw\n"},
		{BaseURL: good.BaseURL, BrowserURL: good.BrowserURL, Username: "svc", Password: strings.Repeat("p", 200)},
	} {
		if !bad.Configured() || bad.Validate() == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

// deploymentKolibriFixture is a deployment whose Kolibri the service has
// added.
func deploymentKolibriFixture(t *testing.T) (*fixture, *fakeHydra, *server, platform) {
	t.Helper()
	f, hydra, _ := oidcFixture(t)
	f.cfg.Transport = fakeKolibriFacilities{}
	f.cfg.OIDC.KolibriClientID, f.cfg.OIDC.KolibriClientSecret = "kolibri-signin", "deployment-secret"
	f.cfg.AllowedOrigins = append(f.cfg.AllowedOrigins, "https://kolibri.example.org", "https://kolibri2.example.org")
	f.cfg.Kolibri = KolibriDeployment{BaseURL: "https://kolibri.example.org", BrowserURL: "https://learn.example.org", Username: "svc", Password: "pw"}
	f.h = Handler(f.cfg)
	s := &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, err := s.loadPlatforms(f.db.Where("type = 'kolibri'"))
	if err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
	return f, hydra, s, list[0]
}

func TestDeploymentKolibriRepairsItsSignOn(t *testing.T) {
	f, hydra, s, p := deploymentKolibriFixture(t)
	ctx := context.Background()
	check := func() string {
		var clients []oidcClient
		f.db.Where("provider_platform_id = ?", p.ID).Find(&clients)
		status, _ := s.kolibriSignOnCheck(ctx, p, clients)
		return status
	}
	if got := check(); got != "pass" {
		t.Fatal("check after registering:", got)
	}

	// A rotated kolibri-signin secret reaches Hydra.
	f.cfg.OIDC.KolibriClientSecret = "rotated-secret"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if hydra.client("kolibri-signin")["client_secret"] != "rotated-secret" {
		t.Fatal("secret not replaced in Hydra")
	}

	// A Hydra set up again loses the client: the check says so, and the next
	// start registers it again.
	hydra.wipe()
	if got := check(); got != "fail" {
		t.Fatal("check with the client gone from Hydra:", got)
	}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if hydra.client("kolibri-signin") == nil || check() != "pass" {
		t.Fatal("not registered again")
	}
	if n := f.count("oidc_clients", "provider_platform_id = ?", p.ID); n != 1 {
		t.Fatal("sign-in rows:", n)
	}

	// A callback Hydra has that isn't on the browser address fails the check.
	hydra.client("kolibri-signin")["redirect_uris"] = []string{"http://kolibri:8000/oidccallback/"}
	if got := check(); got != "fail" {
		t.Fatal("check with the wrong callback:", got)
	}

	// A new kolibri-signin client ID replaces the old client.
	f.cfg.OIDC.KolibriClientID = "kolibri-signin-2"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var clients []oidcClient
	f.db.Where("provider_platform_id = ?", p.ID).Find(&clients)
	if len(clients) != 1 || clients[0].ClientID != "kolibri-signin-2" || hydra.client("kolibri-signin") != nil {
		t.Fatalf("old client kept: %+v", clients)
	}
}

func TestDeploymentKolibriFollowsTheDeployment(t *testing.T) {
	f, _, s, p := deploymentKolibriFixture(t)
	ctx := context.Background()

	// Kolibri's database replaced (its facility is gone): the service stops
	// rather than carry on with an empty Kolibri, and changes nothing.
	f.setPlatform(p.ID, map[string]any{"account_id": "dddddddddddddddddddddddddddddddd"})
	f.db.Exec("INSERT INTO provider.provider_user_mappings (user_id, provider_platform_id, external_user_id, external_username, created_at, updated_at) VALUES (101, ?, 'old-account', 'ue101', now(), now())", p.ID)
	f.db.Exec("INSERT INTO lms_course_policies (provider_id, facility_id, course_id, decision, revision, actor_id, updated_at) VALUES (?, 1, 'old-class', 'approved', 1, 9, now())", p.ID)
	err := s.ensureKolibriOnce(ctx)
	if !errors.Is(err, errKolibriSetup) || !strings.Contains(err.Error(), "Restore Kolibri's database from backup") || !strings.Contains(err.Error(), "KOLIBRI_ACCEPT_NEW_FACILITY=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") {
		t.Fatal(err)
	}
	if got, _, _ := s.anyPlatform(ctx, p.ID); got.AccountID != "dddddddddddddddddddddddddddddddd" || f.count("provider.provider_user_mappings", "provider_platform_id = ? AND deleted_at IS NULL", p.ID) != 1 {
		t.Fatal("changed without KOLIBRI_ACCEPT_NEW_FACILITY:", got.AccountID)
	}
	// Another facility named doesn't start over either.
	f.cfg.Kolibri.AcceptFacility = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); !errors.Is(err, errKolibriSetup) {
		t.Fatal(err)
	}
	// Naming the new facility starts over: the platform moves to it and what
	// pointed into the old database is cleared.
	f.cfg.Kolibri.AcceptFacility = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.anyPlatform(ctx, p.ID); got.AccountID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatal("facility not moved:", got.AccountID)
	}
	if f.count("provider.provider_user_mappings", "provider_platform_id = ? AND deleted_at IS NULL", p.ID) != 0 || f.count("lms_course_policies", "provider_id = ?", p.ID) != 0 {
		t.Fatal("old links or approvals kept")
	}
	f.cfg.Kolibri.AcceptFacility = ""
	s = &server{Config: f.cfg}

	// A new KOLIBRI_BASE_URL moves the platform; no second Kolibri is added.
	f.cfg.Kolibri.BaseURL = "https://kolibri2.example.org"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := s.loadPlatforms(f.db.Where("type = 'kolibri'"))
	if len(list) != 1 || list[0].ID != p.ID || list[0].BaseURL != "https://kolibri2.example.org" {
		t.Fatalf("%+v", list)
	}

	// Of several Kolibri platforms elsewhere, the one with the deployment's
	// sign-on is the deployment's.
	f.addKolibri("Old", "https://old.example.org")
	f.cfg.Kolibri.BaseURL = "https://kolibri.example.org"
	s = &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.anyPlatform(ctx, p.ID); got.BaseURL != "https://kolibri.example.org" {
		t.Fatal("moved the wrong platform:", got.BaseURL)
	}
	if n := f.count("provider_platforms", "type = 'kolibri'"); n != 2 {
		t.Fatal("platforms:", n)
	}
}

// An uppercase host in KOLIBRI_BASE_URL works: the platform is saved with
// the host in lower case and its address is still on the allowed list.
func TestDeploymentKolibriAddressCase(t *testing.T) {
	f, _, _ := oidcFixture(t)
	f.cfg.Transport = fakeKolibriFacilities{}
	f.cfg.AllowedOrigins = append(f.cfg.AllowedOrigins, "https://Kolibri.Example.org/")
	f.cfg.Kolibri = KolibriDeployment{BaseURL: "https://Kolibri.Example.org/", BrowserURL: "https://learn.example.org", Username: "svc", Password: "pw"}
	s := &server{Config: f.cfg}
	if err := s.ensureKolibriOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := s.loadPlatforms(f.db.Where("type = 'kolibri'"))
	if len(list) != 1 || list[0].BaseURL != "https://kolibri.example.org" {
		t.Fatalf("%+v", list)
	}
	if !s.allowedOrigin(list[0].BaseURL) {
		t.Fatal("the saved address isn't on the allowed list")
	}
}

// EnsureKolibri stops at once on a problem only someone can fix (here, a
// login Kolibri refuses), and otherwise gives up after kolibriAttempts.
func TestEnsureKolibriDoesNotTryForever(t *testing.T) {
	saved, savedAttempts := reconcileRetry, kolibriAttempts
	reconcileRetry, kolibriAttempts = 10*time.Millisecond, 3
	t.Cleanup(func() { reconcileRetry, kolibriAttempts = saved, savedAttempts })
	f, _, _ := oidcFixture(t)
	f.cfg.AllowedOrigins = append(f.cfg.AllowedOrigins, "https://kolibri.example.org")
	f.cfg.Kolibri = KolibriDeployment{BaseURL: "https://kolibri.example.org", BrowserURL: "https://learn.example.org", Username: "svc", Password: "nope"}
	// attempts runs EnsureKolibri to the end over next and counts its tries:
	// each starts by listing Kolibri's facilities.
	attempts := func(next http.RoundTripper) int {
		var mu sync.Mutex
		tries := 0
		f.cfg.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/public/v1/facility/" {
				mu.Lock()
				tries++
				mu.Unlock()
			}
			return next.RoundTrip(r)
		})
		done := make(chan struct{})
		go func() { EnsureKolibri(t.Context(), f.cfg); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("EnsureKolibri kept trying")
		}
		mu.Lock()
		defer mu.Unlock()
		return tries
	}
	if n := attempts(fakeKolibriFacilities{}); n != 1 {
		t.Fatal("tries after Kolibri refused the login:", n)
	}
	// Kolibri unreachable: tried kolibriAttempts times, then given up.
	unreachable := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") })
	if n := attempts(unreachable); n != kolibriAttempts {
		t.Fatalf("tries with Kolibri unreachable: %d, want %d", n, kolibriAttempts)
	}
	if n := f.count("provider_platforms", "type = 'kolibri'"); n != 0 {
		t.Fatal("platforms:", n)
	}
}

func TestSignOnClientsCarryOnlyTheDeploymentsAddresses(t *testing.T) {
	s := &server{Config: Config{OIDC: OIDCConfig{AppURL: "https://unlocked.state.example", HydraAdminURL: "http://hydra:4445"}}}
	p := platform{Type: providerplatforms.CanvasCloud, BaseURL: "https://state.instructure.com"}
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
