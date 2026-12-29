package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewjam/saml"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
)

// fakeCanvasSAML answers the Canvas API calls SAML sign-in makes: the
// account's authentication providers, Canvas's SAML metadata and residents'
// logins. Like Canvas, it keeps the providers and logins on the root
// account, whichever account the platform is set up on.
type fakeCanvasSAML struct {
	mu sync.Mutex
	// account is the platform's account, and root its root account.
	account, root string
	cert          string
	providers     map[string]url.Values // id -> saved form, with auth_type
	nextID        int
	creates       int
	updates       int
	// logins is user ID -> login ID -> authentication provider ID.
	logins map[string]map[string]string
	moves  int
	// acs is where Canvas's metadata says it takes sign-ins.
	acs string
}

func newFakeCanvasSAML(t *testing.T) *fakeCanvasSAML {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "canvas"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeCanvasSAML{
		account:   "1",
		root:      "1",
		cert:      base64.StdEncoding.EncodeToString(der),
		providers: map[string]url.Values{"42": {"auth_type": {"openid_connect"}}},
		nextID:    70,
		logins:    map[string]map[string]string{"500": {"600": "42"}},
		acs:       "https://canvas.state.example/login/saml",
	}
}

func (c *fakeCanvasSAML) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	form := url.Values{}
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(raw))
	}
	answer := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	}
	providersPath := "/api/v1/accounts/" + c.root + "/authentication_providers"
	path := r.URL.Path
	switch {
	case r.Method == "GET" && path == "/api/v1/accounts/"+c.account:
		root := "null"
		if c.root != c.account {
			root = c.root
		}
		return answer(200, `{"id":`+c.account+`,"root_account_id":`+root+`,"workflow_state":"active"}`)
	case r.Method == "POST" && path == providersPath:
		c.nextID++
		c.creates++
		id := fmt.Sprint(c.nextID)
		c.providers[id] = form
		return answer(200, `{"id":`+id+`,"auth_type":"saml"}`)
	case r.Method == "GET" && path == providersPath:
		list := []map[string]any{}
		for id, saved := range c.providers {
			entity := saved.Get("idp_entity_id")
			if m := regexp.MustCompile(`entityID="([^"]+)"`).FindStringSubmatch(saved.Get("metadata")); m != nil {
				entity = m[1]
			}
			list = append(list, map[string]any{"id": json.Number(id), "auth_type": saved.Get("auth_type"), "idp_entity_id": entity})
		}
		raw, _ := json.Marshal(list)
		return answer(200, string(raw))
	case strings.HasPrefix(path, providersPath+"/"):
		id := strings.TrimPrefix(path, providersPath+"/")
		saved, ok := c.providers[id]
		if !ok {
			return answer(404, `{}`)
		}
		if r.Method == "PUT" {
			c.updates++
			c.providers[id] = form
			saved = form
		}
		entity := saved.Get("idp_entity_id")
		if m := regexp.MustCompile(`entityID="([^"]+)"`).FindStringSubmatch(saved.Get("metadata")); m != nil {
			entity = m[1]
		}
		raw, _ := json.Marshal(map[string]any{"id": json.Number(id), "auth_type": saved.Get("auth_type"), "idp_entity_id": entity})
		return answer(200, string(raw))
	case r.Method == "GET" && path == "/api/v1/accounts/"+c.account+"/courses":
		return answer(200, `[{"id":5,"name":"Carpentry","workflow_state":"available"}]`)
	case path == "/saml2":
		return answer(200, `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="http://canvas.state.example/saml2"><SPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">`+
			`<KeyDescriptor use="encryption"><KeyInfo xmlns="http://www.w3.org/2000/09/xmldsig#"><X509Data><X509Certificate>`+c.cert+`</X509Certificate></X509Data></KeyInfo></KeyDescriptor>`+
			`<KeyDescriptor use="signing"><KeyInfo xmlns="http://www.w3.org/2000/09/xmldsig#"><X509Data><X509Certificate>`+c.cert+`</X509Certificate></X509Data></KeyInfo></KeyDescriptor>`+
			`<AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="`+c.acs+`" index="0" isDefault="true"/></SPSSODescriptor></EntityDescriptor>`)
	case r.Method == "GET" && strings.HasPrefix(path, "/api/v1/users/") && strings.HasSuffix(path, "/logins"):
		user := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/users/"), "/logins")
		list := []map[string]any{}
		for id, provider := range c.logins[user] {
			list = append(list, map[string]any{"id": json.Number(id), "account_id": json.Number(c.root), "unique_id": "residentone", "authentication_provider_id": json.Number(provider)})
		}
		raw, _ := json.Marshal(list)
		return answer(200, string(raw))
	case r.Method == "PUT" && strings.HasPrefix(path, "/api/v1/accounts/"+c.root+"/logins/"):
		login := strings.TrimPrefix(path, "/api/v1/accounts/"+c.root+"/logins/")
		for _, logins := range c.logins {
			if _, ok := logins[login]; ok {
				logins[login] = form.Get("login[authentication_provider_id]")
				c.moves++
				return answer(200, `{"id":`+login+`,"account_id":`+c.root+`,"authentication_provider_id":`+logins[login]+`}`)
			}
		}
		return answer(404, `{}`)
	}
	return answer(404, `{}`)
}

// canvasSAMLFixture runs platform 1 on the real Canvas connector against
// fakeCanvasSAML, with the identity provider's key.
func canvasSAMLFixture(t *testing.T) (*fixture, *fakeCanvasSAML) {
	f := newFixture(t)
	cv := newFakeCanvasSAML(t)
	registry, err := providers.NewRegistry(providers.Registration{Descriptor: canvas.Descriptor(), Aliases: []string{"canvas_oss"}, Open: canvas.Open})
	if err != nil {
		t.Fatal(err)
	}
	keys, err := LoadOrCreateSAMLKey(context.Background(), database.NewDB(f.db, f.cfg.Locks), testAppKey)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Registry, f.cfg.Transport, f.cfg.SAML, f.cfg.AppURL = registry, cv, keys, "https://unlocked.example"
	f.h = Handler(f.cfg)
	return f, cv
}

func TestCanvasSAMLSignIn(t *testing.T) {
	f, cv := canvasSAMLFixture(t)
	const register = "/api/platform-provider/providers/1/saml/register"
	if got := f.ssoCheck(); got != "fail" {
		t.Fatal("sign-in check before setup:", got)
	}
	f.refused(warden, "POST", register, nil, "System administrator access required")
	// Canvas's settings come from setting up, never entered by hand.
	f.refused(central, "PUT", "/api/platform-provider/providers/1/saml", map[string]string{"entity_id": "http://canvas.state.example/saml2", "acs_url": "https://canvas.state.example/login/saml"},
		"Set up Demo Platform's resident sign-in with Set up resident sign-in, not by entering its SAML settings")
	f.refused(central, "POST", register, nil, "Save Demo Platform's resident browser address before setting up resident sign-in")
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://canvas.state.example"})

	// While another setup of the platform runs, a second one is refused
	// instead of adding a second provider to Canvas.
	held, err := f.owner.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.ExecContext(t.Context(), `SELECT pg_advisory_lock(hashtextextended('platform-sign-on/1',0))`); err != nil {
		t.Fatal(err)
	}
	f.refused(central, "POST", register, nil, "Resident sign-in is already being set up for this platform. Try again in a minute.")
	// Nor is a new address saved: the setup would name the old one.
	f.refused(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"base_url": "https://ee.example.org"}, "Resident sign-in is already being set up for this platform. Try again in a minute.")
	_, _ = held.ExecContext(t.Context(), `SELECT pg_advisory_unlock(hashtextextended('platform-sign-on/1',0))`)
	_ = held.Close()

	// Setting up registers UnlockEd in Canvas as a new SAML provider (the
	// OpenID Connect one, 42, is left alone) and saves Canvas's settings.
	f.setPlatform(1, map[string]any{"external_auth_provider_id": "42"})
	var sp struct {
		EntityID     string `json:"entity_id"`
		ACSURL       string `json:"acs_url"`
		Certificates int    `json:"signing_certificates"`
	}
	_ = json.Unmarshal(f.ok(central, "POST", register, nil), &sp)
	if sp.EntityID != "http://canvas.state.example/saml2" || sp.ACSURL != "https://canvas.state.example/login/saml" || sp.Certificates != 1 {
		t.Fatalf("%+v", sp)
	}
	cv.mu.Lock()
	form := cv.providers["71"]
	creates := cv.creates
	cv.mu.Unlock()
	if creates != 1 || form.Get("auth_type") != "saml" || form.Get("login_attribute") != "NameID" || form.Get("sig_alg") == "" ||
		!strings.Contains(form.Get("metadata"), base64.StdEncoding.EncodeToString(f.cfg.SAML.Certificate.Raw)) ||
		!strings.Contains(form.Get("metadata"), "https://unlocked.example/api/platform-provider/saml/sso") {
		t.Fatalf("Canvas registration %v", form)
	}
	p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), 1)
	if p.ExternalAuthProviderID != "71" {
		t.Fatal("platform keeps provider", p.ExternalAuthProviderID)
	}
	if got := f.ssoCheck(); got != "pass" {
		t.Fatal("sign-in check after setup:", got)
	}

	// An address Canvas doesn't take sign-ins at, such as a typo, is saved
	// with a warning, but Canvas isn't changed: residents' signed sign-ins
	// would go there.
	cv.mu.Lock()
	before := cv.updates
	cv.mu.Unlock()
	var warned struct {
		Warning string `json:"warning"`
	}
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://canvas.stat.example"}), &warned)
	if want := "Browser address saved, but resident sign-in couldn't be updated with it: Canvas's SAML settings send residents' sign-ins to https://canvas.state.example/login/saml, not https://canvas.stat.example/login/saml. Save the resident browser address Canvas uses, then set up resident sign-in again"; warned.Warning != want {
		t.Fatalf("warning %q, want %q", warned.Warning, want)
	}
	cv.mu.Lock()
	after := cv.updates
	cv.mu.Unlock()
	if after != before {
		t.Fatal("Canvas changed for an address it doesn't use")
	}

	// A new browser address, after Canvas moves to it, registers again: the
	// same Canvas provider is updated, and the ACS follows the address.
	cv.mu.Lock()
	cv.acs = "https://learn.state.example/login/saml"
	cv.mu.Unlock()
	var address struct {
		Origin string                     `json:"public_origin"`
		Logins *providers.SAMLLoginsBound `json:"logins"`
	}
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://learn.state.example"}), &address)
	if address.Origin != "https://learn.state.example" || address.Logins == nil {
		t.Fatalf("address save answered %+v", address)
	}
	var saved models.SAMLServiceProvider
	if err := f.db.Where("provider_id=1").First(&saved).Error; err != nil || saved.ACSURL != "https://learn.state.example/login/saml" {
		t.Fatal(saved.ACSURL, err)
	}
	cv.mu.Lock()
	creates, updates := cv.creates, cv.updates
	cv.mu.Unlock()
	if creates != 1 || updates != 1 {
		t.Fatal("creates, updates:", creates, updates)
	}

	// A registration that didn't finish saving here left its provider in
	// Canvas: setting up again finds it by UnlockEd's entity ID instead of
	// adding another.
	f.setPlatform(1, map[string]any{"external_auth_provider_id": "42"})
	f.ok(central, "POST", register, nil)
	cv.mu.Lock()
	creates, updates = cv.creates, cv.updates
	cv.mu.Unlock()
	if p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), 1); creates != 1 || updates != 2 || p.ExternalAuthProviderID != "71" {
		t.Fatal("creates, updates, provider:", creates, updates, p.ExternalAuthProviderID)
	}

	// A saved ID naming another SAML provider, such as the institution's
	// staff sign-in, isn't overwritten with UnlockEd's settings.
	cv.mu.Lock()
	cv.providers["43"] = url.Values{"auth_type": {"saml"}, "idp_entity_id": {"https://staff-sso.state.example"}}
	cv.mu.Unlock()
	f.setPlatform(1, map[string]any{"external_auth_provider_id": "43"})
	f.ok(central, "POST", register, nil)
	cv.mu.Lock()
	staff := cv.providers["43"].Get("idp_entity_id")
	creates, updates = cv.creates, cv.updates
	cv.mu.Unlock()
	if p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), 1); staff != "https://staff-sso.state.example" || creates != 1 || updates != 3 || p.ExternalAuthProviderID != "71" {
		t.Fatal("staff provider, creates, updates, provider:", staff, creates, updates, p.ExternalAuthProviderID)
	}

	// Resident One opens course 5. Their login was made for the OpenID
	// Connect provider, so it's moved to the SAML one first, and Canvas is
	// sent a signed sign-in for "residentone" that opens the course.
	f.approve("5")
	coreExec(t, f.owner, `INSERT INTO provider.platform_allocations(provider_id,facility_id,quantity,policy,enabled,actor_id) VALUES (1,1,5,'unverified',true,9)`)
	var allocation uint
	_ = f.owner.QueryRow(`SELECT id FROM provider.platform_allocations WHERE provider_id=1`).Scan(&allocation)
	f.restricted(allocation)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) VALUES (`+itoa(allocation)+`,101,'active',9)`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES (1,1,'5',101,'900','active','active')`)
	coreExec(t, f.owner, `INSERT INTO provider.provider_user_mappings(user_id,provider_platform_id,external_user_id,external_username,external_login_id) VALUES (101,1,'500','residentone','600')`)
	// Their UnlockEd username changed since the login was made; the
	// sign-in still names the login, not the new username.
	coreExec(t, f.owner, `UPDATE public.users SET username='renamedone' WHERE id=101`)
	rec := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch")
	page := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(page, `action="https://learn.state.example/login/saml"`) || !strings.Contains(page, `name="RelayState" value="/courses/5"`) {
		t.Fatalf("%d %s", rec.Code, page)
	}
	cv.mu.Lock()
	moved, moves := cv.logins["500"]["600"], cv.moves
	cv.mu.Unlock()
	if moved != "71" || moves != 1 {
		t.Fatal("login provider", moved, moves)
	}
	m := regexp.MustCompile(`name="SAMLResponse" value="([^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal(page)
	}
	raw, err := base64.StdEncoding.DecodeString(html.UnescapeString(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	idpMeta := &saml.EntityDescriptor{}
	if err := xmlUnmarshal(form.Get("metadata"), idpMeta); err != nil {
		t.Fatal(err)
	}
	acs, _ := url.Parse("https://learn.state.example/login/saml")
	sp2 := saml.ServiceProvider{EntityID: "http://canvas.state.example/saml2", AcsURL: *acs, IDPMetadata: idpMeta, AllowIDPInitiated: true}
	assertion, err := sp2.ParseXMLResponse(raw, []string{""}, *acs)
	if err != nil {
		t.Fatal(err)
	}
	if assertion.Subject.NameID.Value != "residentone" {
		t.Fatal(assertion.Subject.NameID)
	}

	// The next launch finds the login already moved.
	if rec := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch"); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	cv.mu.Lock()
	moves = cv.moves
	cv.mu.Unlock()
	if moves != 1 {
		t.Fatal("moved again:", moves)
	}

	// Once Canvas's signing certificates have all expired, Canvas's own
	// sign-ins are refused but launches from UnlockEd still work.
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET signing_certificates=$1 WHERE provider_id=1`, base64.StdEncoding.EncodeToString(expiredCertificate(t)))
	if rec := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch"); rec.Code != http.StatusOK {
		t.Fatalf("expired certificates: %d %s", rec.Code, rec.Body)
	}

	// An old link gives Resident Two the same Canvas account: neither is
	// signed in as it until staff fix the links.
	coreExec(t, f.owner, `INSERT INTO provider.provider_user_mappings(user_id,provider_platform_id,external_user_id,external_username,external_login_id) VALUES (102,1,'500','residenttwo','600')`)
	f.refused(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch", nil, "Your account on this platform is also linked to another resident. Ask staff to fix the account links.")
}

// TestCanvasLaunchWaitsForSignInSetup checks a Canvas resident is told staff
// must finish setting up sign-in, on the card and at launch, not sent to an
// OpenID Connect login.
func TestCanvasLaunchWaitsForSignInSetup(t *testing.T) {
	f, _ := canvasSAMLFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://canvas.state.example"})
	f.approve("5")
	coreExec(t, f.owner, `INSERT INTO provider.platform_allocations(provider_id,facility_id,quantity,policy,enabled,actor_id) VALUES (1,1,5,'unverified',true,9)`)
	var allocation uint
	_ = f.owner.QueryRow(`SELECT id FROM provider.platform_allocations WHERE provider_id=1`).Scan(&allocation)
	f.restricted(allocation)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) VALUES (`+itoa(allocation)+`,101,'active',9)`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES (1,1,'5',101,'900','active','active')`)
	coreExec(t, f.owner, `INSERT INTO provider.provider_user_mappings(user_id,provider_platform_id,external_user_id,external_username,external_login_id) VALUES (101,1,'500','residentone','600')`)
	f.refused(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch", nil, "Staff must finish setting up resident sign-in for this platform")
	// My Learning says so on the card instead of offering Open course.
	var learning struct {
		Courses []map[string]any `json:"courses"`
	}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &learning)
	if len(learning.Courses) != 1 || learning.Courses[0]["launch_ready"] != false {
		t.Fatal(learning.Courses)
	}
}

// TestCanvasSignInOnASubAccount checks a platform set up on a Canvas
// sub-account registers its sign-in on the root account, where Canvas keeps
// sign-in providers and logins, and a resident's login there is found and
// moved to it at launch.
func TestCanvasSignInOnASubAccount(t *testing.T) {
	f, cv := canvasSAMLFixture(t)
	cv.mu.Lock()
	cv.account = "4"
	cv.mu.Unlock()
	f.setPlatform(1, map[string]any{"account_id": "4", "external_auth_provider_id": "42"})
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://canvas.state.example"})
	f.ok(central, "POST", "/api/platform-provider/providers/1/saml/register", nil)
	cv.mu.Lock()
	creates := cv.creates
	cv.mu.Unlock()
	if p, _, _ := newServer(f.cfg).anyPlatform(t.Context(), 1); creates != 1 || p.ExternalAuthProviderID != "71" {
		t.Fatal("creates, provider:", creates, p.ExternalAuthProviderID)
	}
	if got := f.ssoCheck(); got != "pass" {
		t.Fatal("sign-in check:", got)
	}

	f.approve("5")
	coreExec(t, f.owner, `INSERT INTO provider.platform_allocations(provider_id,facility_id,quantity,policy,enabled,actor_id) VALUES (1,1,5,'unverified',true,9)`)
	var allocation uint
	_ = f.owner.QueryRow(`SELECT id FROM provider.platform_allocations WHERE provider_id=1`).Scan(&allocation)
	f.restricted(allocation)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) VALUES (`+itoa(allocation)+`,101,'active',9)`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES (1,1,'5',101,'900','active','active')`)
	coreExec(t, f.owner, `INSERT INTO provider.provider_user_mappings(user_id,provider_platform_id,external_user_id,external_username,external_login_id) VALUES (101,1,'500','residentone','600')`)
	rec := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="SAMLResponse"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	cv.mu.Lock()
	moved := cv.logins["500"]["600"]
	cv.mu.Unlock()
	if moved != "71" {
		t.Fatal("login provider", moved)
	}
}

// TestCanvasSignInSetupMovesResidentsLogins checks setting up sign-in moves
// every linked resident's login to it, so removing the sign-in it replaced
// can't remove them, and never touches a staff member's login.
func TestCanvasSignInSetupMovesResidentsLogins(t *testing.T) {
	f, cv := canvasSAMLFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://canvas.state.example"})
	cv.mu.Lock()
	cv.logins["501"] = map[string]string{"601": "42"}
	cv.logins["509"] = map[string]string{"609": "42"}
	cv.mu.Unlock()
	coreExec(t, f.owner, `INSERT INTO provider.provider_user_mappings(user_id,provider_platform_id,external_user_id,external_username,external_login_id) VALUES
		(101,1,'500','residentone','600'),
		(102,1,'501','residenttwo','601'),
		(103,1,'502','residentthree','602'),
		(9,1,'509','central','609')`)
	var got struct {
		Logins providers.SAMLLoginsBound `json:"logins"`
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/providers/1/saml/register", nil), &got)
	cv.mu.Lock()
	one, two, staff := cv.logins["500"]["600"], cv.logins["501"]["601"], cv.logins["509"]["609"]
	cv.mu.Unlock()
	// Resident Three's login isn't in Canvas, so it's left for launch to
	// report.
	if got.Logins != (providers.SAMLLoginsBound{Moved: 2, Left: 1}) || one != "71" || two != "71" || staff != "42" {
		t.Fatalf("%+v %s %s %s", got.Logins, one, two, staff)
	}

	// Setting up again finds nothing left to move.
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/providers/1/saml/register", nil), &got)
	if got.Logins != (providers.SAMLLoginsBound{Moved: 0, Left: 1}) {
		t.Fatalf("%+v", got.Logins)
	}
}

// TestDeletedPlatformReleasesItsSignIn checks a deleted platform's SAML
// settings go with it: sign-ins for it stop, and the same Canvas, added
// again, can be set up without "another platform" holding its entity ID.
func TestDeletedPlatformReleasesItsSignIn(t *testing.T) {
	f, _ := canvasSAMLFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://canvas.state.example"})
	f.ok(central, "POST", "/api/platform-provider/providers/1/saml/register", nil)
	if rec := f.raw(central, "DELETE", "/api/platform-provider/platforms/1"); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	var left int
	_ = f.owner.QueryRow(`SELECT count(*) FROM provider.platform_saml_service_providers WHERE provider_id=1`).Scan(&left)
	if left != 0 {
		t.Fatal("deleted platform keeps its SAML settings")
	}

	coreExec(t, f.owner, `INSERT INTO provider.provider_platforms(id,type,name,account_id,access_key,base_url,state,created_at,updated_at)
		SELECT 50,type,name,account_id,access_key,base_url,'enabled',now(),now() FROM provider.provider_platforms WHERE id=1`)
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 50, "public_origin": "https://canvas.state.example"})
	f.ok(central, "POST", "/api/platform-provider/providers/50/saml/register", nil)
}

// TestCanvasAddressChangeWarning checks Canvas's warning says to set up
// resident sign-in again, and comes before Canvas is asked anything.
func TestCanvasAddressChangeWarning(t *testing.T) {
	f, _ := canvasSAMLFixture(t)
	coreExec(t, f.owner, `INSERT INTO provider.platform_saml_service_providers(provider_id,entity_id,acs_url,actor_id) VALUES (1,'http://canvas.state.example/saml2','https://canvas.state.example/login/saml',9)`)
	code, msg, _ := f.call(central, "PATCH", "/api/platform-provider/platforms/1", map[string]any{"base_url": "https://ee.example.org"})
	if code != http.StatusConflict || msg != `Changing the platform address clears resident sign-in for "Demo Platform". Residents can't open its courses until you set up resident sign-in again in Platform Setup.` {
		t.Fatalf("%d %q", code, msg)
	}
}
