package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
	f.refused(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "canvas_cloud", "name": "New Canvas", "base_url": platformOrigin, "access_key": "new-secret", "state": "disabled"}, "Confirm the Canvas account before adding the platform")
	var created models.Platform
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/platforms", map[string]any{"type": "canvas_cloud", "name": "New Canvas", "base_url": " " + platformOrigin + " ", "account_id": "4", "access_key": "new-secret", "state": "disabled"}), &created)
	if created.ID == 0 || created.BaseURL != platformOrigin || created.AccountID != "4" || created.CreateUserID == nil || *created.CreateUserID != central.UserID {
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
	if code, msg, _ := f.call(central, "GET", "/api/platform-provider/platforms/"+itoa(created.ID), nil); code != http.StatusNotFound || msg != "Platform not found" {
		t.Fatalf("deleted platform: got %d %q, want 404", code, msg)
	}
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
	add := map[string]any{"type": "canvas_oss", "name": "District", "base_url": platformOrigin, "access_key": "admin-token", "state": "enabled"}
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
	f.refused(central, "POST", "/api/platform-provider/platforms/accounts", map[string]any{"type": "essential_ed", "base_url": platformOrigin}, "Only Canvas and Kolibri platforms look up their account")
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
		add := map[string]any{"type": "canvas_oss", "name": "District", "base_url": platformOrigin, "access_key": "admin-token", "state": "enabled", "account_id": "1"}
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
	// Platform 1 is Canvas account 1 at platformOrigin.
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
	// Platform 1 is Canvas account 1 at platformOrigin.
	f.canvasAccounts(`[{"id":1,"name":"Root","parent_account_id":null},{"id":9,"name":"Sub","parent_account_id":1}]`)
	dup := "A platform for this address and account already exists"
	add := map[string]any{"type": "canvas_oss", "name": "Again", "base_url": strings.ToUpper(platformOrigin[:8]) + platformOrigin[8:] + "/", "access_key": "admin-token", "account_id": "1", "state": "enabled"}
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

func TestKolibriIsAddedLikeCanvas(t *testing.T) {
	f := newFixture(t)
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
	f.fieldRefused(central, "PUT", "/api/platform-provider/subscriptions", sub, "Required for a confirmed seat policy.",
		"contract_reference", "counting_rules", "reassignment_rules", "evidence_reference", "verified_on")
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
	if err := f.db.Raw("SELECT verified_by FROM platform_subscriptions WHERE id=?", saved.ID).Row().Scan(&verifiedBy); err != nil || verifiedBy == nil {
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
	f.fieldRefused(central, "PUT", "/api/platform-provider/subscriptions", map[string]any{"provider_id": 1, "product": "Courses", "quantity": 3000000000, "policy": "unverified"}, "Purchased seats must be 1,000,000 or fewer.", "quantity")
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
	coreExec(t, f.owner, "ALTER TABLE provider.platform_launch_configs RENAME TO platform_launch_configs_gone")
	code, msg, _ := f.call(residentOne, "GET", path, nil)
	if code != http.StatusInternalServerError || msg == "Staff must finish configuring platform launch" {
		t.Fatalf("got %d %q, want a 500", code, msg)
	}
}

// TestPlatformReadFailureIsNotAUserMessage checks that a launch or progress
// read whose platform can't be read answers 500, not the 400 for a platform
// that isn't set up, and that progress doesn't answer "unavailable" for an
// account link it couldn't read.
func TestPlatformReadFailureIsNotAUserMessage(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	launch := "/api/platform-provider/providers/1/courses/5/launch"
	progress := "/api/platform-provider/providers/1/courses/5/progress"

	coreExec(t, f.owner, "ALTER TABLE provider.provider_user_mappings RENAME TO provider_user_mappings_gone")
	if code, msg, _ := f.call(residentOne, "GET", progress, nil); code != http.StatusInternalServerError {
		t.Fatalf("progress got %d %q, want a 500", code, msg)
	}
	coreExec(t, f.owner, "ALTER TABLE provider.provider_user_mappings_gone RENAME TO provider_user_mappings")

	coreExec(t, f.owner, "ALTER TABLE provider.provider_platforms RENAME COLUMN deleted_at TO deleted_at_gone")
	if code, msg, _ := f.call(residentOne, "GET", launch, nil); code != http.StatusInternalServerError || msg == "Platform sign-in is not configured" {
		t.Fatalf("launch got %d %q, want a 500", code, msg)
	}
	if code, msg, _ := f.call(residentOne, "GET", progress, nil); code != http.StatusInternalServerError || msg == "Platform unavailable" {
		t.Fatalf("progress got %d %q, want a 500", code, msg)
	}
}

// TestAddressChangeClearsSignIn checks a new address for a platform with
// resident sign-in set up is warned about first, and clears sign-in once
// confirmed.
func TestAddressChangeClearsSignIn(t *testing.T) {
	f := newFixture(t)
	// Platform 1 is Canvas account 1 at platformOrigin.
	f.canvasAccounts(`[{"id":1,"name":"Root","parent_account_id":null}]`)
	const path = "/api/platform-provider/platforms/1"
	coreExec(t, f.owner, `INSERT INTO provider.platform_saml_service_providers(provider_id,entity_id,acs_url,actor_id) VALUES (1,'https://platform.example/saml2','https://platform.example/login/saml',9)`)
	f.setPlatform(1, map[string]any{"external_auth_provider_id": "77"})
	signIn := func() (int, string, string) {
		t.Helper()
		var rows int
		var auth, base string
		_ = f.owner.QueryRow(`SELECT count(*) FROM provider.platform_saml_service_providers WHERE provider_id=1`).Scan(&rows)
		_ = f.owner.QueryRow(`SELECT external_auth_provider_id, base_url FROM provider.provider_platforms WHERE id=1`).Scan(&auth, &base)
		return rows, auth, base
	}

	// The same address written another way isn't a change.
	f.ok(central, "PATCH", path, map[string]any{"name": "Renamed", "base_url": strings.ToUpper(platformOrigin[:8]) + platformOrigin[8:] + "/"})
	if rows, auth, _ := signIn(); rows != 1 || auth != "77" {
		t.Fatal("sign-in cleared without an address change", rows, auth)
	}

	// A new one is refused with the warning, and nothing changes.
	moved := map[string]any{"base_url": "https://ee.example.org"}
	code, msg, _ := f.call(central, "PATCH", path, moved)
	want := `Changing the platform address clears resident sign-in for "Renamed". Residents can't open its courses until you enter its new SAML settings and signing certificate in Platform Setup. Get them from the platform's vendor first.`
	if code != http.StatusConflict || msg != want {
		t.Fatalf("%d %q", code, msg)
	}
	if rows, auth, base := signIn(); rows != 1 || auth != "77" || base != platformOrigin {
		t.Fatal("changed before confirming", rows, auth, base)
	}

	// Confirmed, the address is saved and sign-in cleared together.
	moved["clear_sign_in"] = true
	f.ok(central, "PATCH", path, moved)
	if rows, auth, base := signIn(); rows != 0 || auth != "" || base != "https://ee.example.org" {
		t.Fatal("not cleared", rows, auth, base)
	}
	// With nothing set up, the address changes without a warning.
	f.ok(central, "PATCH", path, map[string]any{"base_url": platformOrigin})
}
