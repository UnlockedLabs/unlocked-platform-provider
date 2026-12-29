package handlers

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/crewjam/saml"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

func (o *orgPlatform) SAMLSubject(s providers.SAMLStudent) (providers.SAMLSubject, error) {
	school := s.Options[providers.OrgUnitOption]
	if school == "" {
		return providers.SAMLSubject{}, providers.ErrOrgUnitRequired
	}
	return providers.SAMLSubject{
		NameID:       s.ExternalID + "@ee.unlockedlabs.org",
		NameIDFormat: string(saml.EmailAddressNameIDFormat),
		Attributes: []providers.SAMLAttribute{
			{Name: "first_name", Values: []string{s.FirstName}},
			{Name: "school_id", Values: []string{school}},
			{Name: "products", Values: []string{s.Course}},
		},
		RelayState: "/courses/" + s.Course,
	}, nil
}

func TestSAMLSigningKeyIsTheDeploymentsOwn(t *testing.T) {
	ctx := context.Background()
	db, locks, owner := testDB(t)

	// Instances starting together against a new database agree on one key.
	var wg sync.WaitGroup
	got := make([]SAMLConfig, 4)
	errs := make([]error, 4)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = LoadOrCreateSAMLKey(ctx, database.NewDB(db, locks), testAppKey)
		}()
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i].Key == nil || !bytes.Equal(got[i].Certificate.Raw, got[0].Certificate.Raw) {
			t.Fatal(i, errs[i])
		}
	}
	var rows int
	_ = owner.QueryRow(`SELECT count(*) FROM provider.platform_saml_signing_keys`).Scan(&rows)
	if rows != 1 {
		t.Fatal("keys stored:", rows)
	}

	again, err := LoadOrCreateSAMLKey(ctx, database.NewDB(db, locks), testAppKey)
	if err != nil || !bytes.Equal(again.Certificate.Raw, got[0].Certificate.Raw) || !publicKeysEqual(again.Key.Public(), got[0].Key.Public()) {
		t.Fatal("key changed between starts", err)
	}
	if left := time.Until(again.Certificate.NotAfter); left < 9*365*24*time.Hour {
		t.Fatal("certificate lifetime", left)
	}

	// The private key is never stored readable.
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(again.Key)
	var sealed []byte
	_ = owner.QueryRow(`SELECT sealed_private_key FROM provider.platform_saml_signing_keys`).Scan(&sealed)
	if len(sealed) == 0 || bytes.Contains(sealed, pkcs8[len(pkcs8)-64:]) {
		t.Fatal("private key stored in the clear")
	}

	// Another APP_KEY can't open it, and nothing is replaced.
	wrong, err := LoadOrCreateSAMLKey(ctx, database.NewDB(db, locks), "another-app-key")
	if err == nil || wrong.Key != nil || !strings.Contains(wrong.Problem, "APP_KEY") || !SAMLKeyUnreadable(err) {
		t.Fatal("opened with the wrong APP_KEY", wrong, err)
	}
	// Only that keeps the service starting without SAML; a database that
	// can't be read stops it.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := LoadOrCreateSAMLKey(gone, database.NewDB(db, locks), testAppKey); err == nil || SAMLKeyUnreadable(err) {
		t.Fatal("a database failure read as the wrong APP_KEY", err)
	}
	_ = owner.QueryRow(`SELECT count(*) FROM provider.platform_saml_signing_keys`).Scan(&rows)
	if rows != 1 {
		t.Fatal("a key was replaced:", rows)
	}

	// Another deployment has its own key.
	other, otherLocks, _ := testDB(t)
	theirs, err := LoadOrCreateSAMLKey(ctx, database.NewDB(other, otherLocks), testAppKey)
	if err != nil || bytes.Equal(theirs.Certificate.Raw, again.Certificate.Raw) {
		t.Fatal("two deployments share a key", err)
	}
}

func TestResidentLaunchPostsASignedAssertion(t *testing.T) {
	f, org := orgFixture(t)
	const launch = "/api/platform-provider/providers/2/courses/GED_ACADEMY/launch"

	f.refused(central, "GET", "/api/platform-provider/saml/metadata", nil, "SAML sign-in isn't configured for this UnlockEd deployment")
	f.cfg.SAML = SAMLConfig{Problem: "UnlockEd's stored SAML signing key can't be read with this deployment's APP_KEY."}
	f.h = Handler(f.cfg)
	f.refused(central, "GET", "/api/platform-provider/saml/metadata", nil, "UnlockEd's stored SAML signing key can't be read with this deployment's APP_KEY.")
	keys, err := LoadOrCreateSAMLKey(context.Background(), database.NewDB(f.db, f.cfg.Locks), testAppKey)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.SAML = keys
	f.cfg.AppURL = "https://unlocked.example"
	f.h = Handler(f.cfg)

	var md struct {
		EntityID string `json:"entity_id"`
		SSOURL   string `json:"sso_url"`
		XML      string `json:"metadata_xml"`
	}
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/saml/metadata", nil), &md)
	if md.EntityID != "https://unlocked.example/api/platform-provider/saml/metadata" || md.SSOURL != "https://unlocked.example/api/platform-provider/saml/sso" || !strings.Contains(md.XML, base64.StdEncoding.EncodeToString(keys.Certificate.Raw)) {
		t.Fatal(md)
	}
	// Copies sent to a platform stay valid until the certificate expires,
	// not crewjam's default of 48 hours.
	var desc saml.EntityDescriptor
	if err := xmlUnmarshal(md.XML, &desc); err != nil || desc.ValidUntil.Before(keys.Certificate.NotAfter.Add(-time.Minute)) || desc.ValidUntil.After(keys.Certificate.NotAfter.Add(time.Minute)) {
		t.Fatal("metadata validUntil must match the certificate's expiry", desc.ValidUntil, err)
	}
	// It lists every NameID format a connector sends.
	if f := desc.IDPSSODescriptors[0].NameIDFormats; len(f) != 2 || f[0] != saml.EmailAddressNameIDFormat || f[1] != saml.UnspecifiedNameIDFormat {
		t.Fatal("metadata NameID formats", f)
	}
	f.refused(warden, "GET", "/api/platform-provider/saml/metadata", nil, "System administrator access required")

	const sp = "/api/platform-provider/providers/2/saml"
	f.refused(warden, "PUT", sp, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"}, "System administrator access required")
	f.refused(central, "PUT", sp, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "http://ee.example.org/saml/acs"}, "Enter the platform's HTTPS assertion consumer service (ACS) URL")
	f.refused(central, "PUT", sp, map[string]string{"entity_id": "", "acs_url": "https://ee.example.org/saml/acs"}, "Enter the platform's SAML entity ID")
	f.ok(central, "PUT", sp, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.refused(central, "PUT", "/api/platform-provider/providers/1/saml", map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"}, "Another platform already uses that SAML entity ID")

	// Resident One has current, approved, seated access at a mapped facility.
	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6592"})
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "approved"})
	coreExec(t, f.owner, `INSERT INTO provider.platform_allocations(provider_id,facility_id,quantity,policy,enabled,actor_id) VALUES (2,1,5,'unverified',true,9)`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) SELECT id,101,'active',9 FROM provider.platform_allocations WHERE provider_id=2`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES (2,1,'GED_ACADEMY',101,'GED_ACADEMY:1','active','active')`)

	rec := f.raw(residentOne, "GET", launch)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	page := rec.Body.String()
	if !strings.Contains(page, `action="https://ee.example.org/saml/acs"`) || !strings.Contains(page, `name="RelayState" value="/courses/GED_ACADEMY"`) {
		t.Fatal(page)
	}

	// A course whose relay state would pass SAML's 80-byte limit is still
	// signed in to, without the relay state: the resident lands on the
	// platform's home page instead of being refused.
	long := "COURSE_" + strings.Repeat("X", 80)
	org.schools["6592"] = append(org.schools["6592"], providers.Course{ID: long, Name: "Long"})
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/"+long+"/approval?facility_id=1", map[string]string{"decision": "approved"})
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES (2,1,'`+long+`',101,'`+long+`:1','active','active')`)
	rec = f.raw(residentOne, "GET", "/api/platform-provider/providers/2/courses/"+long+"/launch")
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `name="SAMLResponse"`) || !strings.Contains(body, `name="RelayState" value=""`) {
		t.Fatalf("%d %s", rec.Code, body)
	}
	m := regexp.MustCompile(`name="SAMLResponse" value="([^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal(page)
	}
	raw, err := base64.StdEncoding.DecodeString(html.UnescapeString(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	// It doesn't carry the resident's network address.
	if bytes.Contains(raw, []byte("Address=")) || bytes.Contains(raw, []byte("SubjectLocality")) {
		t.Fatal("assertion names the client address", string(raw))
	}

	// The platform accepts it: signed by the published key, for its entity
	// ID and ACS, about Resident One.
	idpMeta := &saml.EntityDescriptor{}
	if err := xmlUnmarshal(md.XML, idpMeta); err != nil {
		t.Fatal(err)
	}
	acs, _ := url.Parse("https://ee.example.org/saml/acs")
	platform := saml.ServiceProvider{EntityID: "https://ee.example.org/saml", AcsURL: *acs, IDPMetadata: idpMeta, AllowIDPInitiated: true}
	assertion, err := platform.ParseXMLResponse(raw, []string{""}, *acs)
	if err != nil {
		t.Fatal(err)
	}
	if assertion.Subject.NameID.Value != "k-101@ee.unlockedlabs.org" {
		t.Fatal(assertion.Subject.NameID)
	}
	got := map[string]string{}
	for _, st := range assertion.AttributeStatements {
		for _, a := range st.Attributes {
			got[a.Name] = a.Values[0].Value
		}
	}
	if got["first_name"] != "Resident" || got["school_id"] != "6592" || got["products"] != "GED_ACADEMY" {
		t.Fatal(got)
	}

	// A deployment with a configured entity ID names itself by it, in its
	// metadata and as the issuer of what it signs. Its addresses don't
	// change.
	named, err := ParseSAMLEntityID("https://unlockedlabs.org/saml/idp/test")
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.SAML.EntityID = named
	f.h = Handler(f.cfg)
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/saml/metadata", nil), &md)
	idpMeta = &saml.EntityDescriptor{}
	if err := xmlUnmarshal(md.XML, idpMeta); err != nil || md.EntityID != "https://unlockedlabs.org/saml/idp/test" || idpMeta.EntityID != md.EntityID ||
		md.SSOURL != "https://unlocked.example/api/platform-provider/saml/sso" || strings.Contains(md.XML, "/saml/metadata") {
		t.Fatal(md, err)
	}
	m = regexp.MustCompile(`name="SAMLResponse" value="([^"]+)"`).FindStringSubmatch(f.raw(residentOne, "GET", launch).Body.String())
	if m == nil {
		t.Fatal("no launch with a configured entity ID")
	}
	raw, _ = base64.StdEncoding.DecodeString(html.UnescapeString(m[1]))
	platform.IDPMetadata = idpMeta
	if assertion, err = platform.ParseXMLResponse(raw, []string{""}, *acs); err != nil || assertion.Issuer.Value != "https://unlockedlabs.org/saml/idp/test" {
		t.Fatal(assertion, err)
	}
	for _, bad := range []string{"", "http://unlockedlabs.org/saml", "urn:unlockedlabs:test", "https://unlockedlabs.org/saml?x=1", "https://unlockedlabs.org/saml#x", "https://a:b@unlockedlabs.org/saml", "https://unlockedlabs.org/sa ml", "https://unlockedlabs.org/" + strings.Repeat("a", 1024)} {
		if _, err := ParseSAMLEntityID(bad); err == nil {
			t.Fatal("accepted entity ID", bad)
		}
	}
	f.cfg.SAML.EntityID = nil
	f.h = Handler(f.cfg)

	// Only the resident's own current access may be launched.
	residentTwo := *residentOne
	residentTwo.UserID = 102
	f.refused(&residentTwo, "GET", launch, nil, "This course has not been approved and assigned to you")

	f.refused(warden, "GET", launch, nil, "Resident launch only")

	// When sign-in is off, the resident isn't shown the deployment settings
	// staff are.
	f.cfg.SAML = SAMLConfig{Problem: "UnlockEd's stored SAML signing key can't be read with this deployment's APP_KEY."}
	f.h = Handler(f.cfg)
	f.refused(residentOne, "GET", launch, nil, "Sign-in to this platform isn't available right now. Ask staff to check its setup.")
	f.cfg.SAML, f.cfg.AppURL = keys, ""
	f.h = Handler(f.cfg)
	f.refused(residentOne, "GET", launch, nil, "Sign-in to this platform isn't available right now. Ask staff to check its setup.")
	f.refused(central, "GET", "/api/platform-provider/saml/metadata", nil, "SAML sign-in needs UnlockEd's public address (APP_URL)")
}

func xmlUnmarshal(s string, v any) error { return xml.Unmarshal([]byte(s), v) }

func TestPlatformStartedSignIn(t *testing.T) {
	f, _ := orgFixture(t)
	keys, err := LoadOrCreateSAMLKey(context.Background(), database.NewDB(f.db, f.cfg.Locks), testAppKey)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.SAML = keys
	f.cfg.AppURL = "https://unlocked.example"
	f.h = Handler(f.cfg)
	platform := signingSP(t)
	f.ok(central, "PUT", "/api/platform-provider/providers/2/saml", map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs", "signing_certificate": string(pemEncode(platform.Certificate.Raw))})
	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6592"})
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "approved"})
	coreExec(t, f.owner, `INSERT INTO provider.platform_allocations(provider_id,facility_id,quantity,policy,enabled,actor_id) VALUES (2,1,5,'unverified',true,9)`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) SELECT id,101,'active',9 FROM provider.platform_allocations WHERE provider_id=2`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES (2,1,'GED_ACADEMY',101,'GED_ACADEMY:1','active','active')`)

	var md struct {
		XML string `json:"metadata_xml"`
	}
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/saml/metadata", nil), &md)
	idpMeta := &saml.EntityDescriptor{}
	if err := xmlUnmarshal(md.XML, idpMeta); err != nil {
		t.Fatal(err)
	}
	acs := &platform.AcsURL
	platform.IDPMetadata = idpMeta
	request := func(sp saml.ServiceProvider) (string, string) {
		req, err := sp.MakeAuthenticationRequest(sp.GetSSOBindingLocation(saml.HTTPRedirectBinding), saml.HTTPRedirectBinding, saml.HTTPPostBinding)
		if err != nil {
			t.Fatal(err)
		}
		u, err := req.Redirect("where-learn-was", &sp)
		if err != nil {
			t.Fatal(err)
		}
		if u.Path != "/api/platform-provider/saml/sso" {
			t.Fatal("metadata sign-in address", u)
		}
		return req.ID, u.RequestURI()
	}
	sentHome := func(claims *identity.Claims, path string) {
		t.Helper()
		rec := f.raw(claims, "GET", path)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != myLearningPath {
			t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
		}
	}

	// A resident with a current course is signed in and returned to where
	// the platform asked.
	id, path := request(platform)
	rec := f.raw(residentOne, "GET", path)
	page := rec.Body.String()
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(page, `action="https://ee.example.org/saml/acs"`) || !strings.Contains(page, `name="RelayState" value="where-learn-was"`) {
		t.Fatalf("%d %s", rec.Code, page)
	}
	m := regexp.MustCompile(`name="SAMLResponse" value="([^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal(page)
	}
	raw, _ := base64.StdEncoding.DecodeString(html.UnescapeString(m[1]))
	assertion, err := platform.ParseXMLResponse(raw, []string{id}, *acs)
	if err != nil || assertion.Subject.NameID.Value != "k-101@ee.unlockedlabs.org" {
		t.Fatal(assertion, err)
	}
	// The same signed request sent again is refused.
	sentHome(residentOne, path)
	// So is any request once the platform's signing certificate is gone.
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET signing_certificates='' WHERE provider_id=2`)
	unsigned := platform
	unsigned.SignatureMethod = ""
	_, unsignedPath := request(unsigned)
	sentHome(residentOne, unsignedPath)
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET signing_certificates=$1 WHERE provider_id=2`, string(pemEncode(platform.Certificate.Raw)))

	// Everyone else ends on the Learning Platforms page, not an error.
	residentTwo := *residentOne
	residentTwo.UserID = 102
	_, path = request(platform)
	sentHome(&residentTwo, path) // no course on this platform
	// Staff are never signed in this way, even with a course row.
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) SELECT id,8,'active',9 FROM provider.platform_allocations WHERE provider_id=2`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES (2,1,'GED_ACADEMY',8,'GED_ACADEMY:8','active','active')`)
	sentHome(warden, path)
	unknown := platform
	unknown.EntityID = "https://elsewhere.example/saml"
	_, path = request(unknown)
	sentHome(residentOne, path) // a platform UnlockEd doesn't know
	sentHome(residentOne, "/api/platform-provider/saml/sso")
	sentHome(residentOne, "/api/platform-provider/saml/sso?SAMLRequest=not-a-request")

	coreExec(t, f.owner, `UPDATE provider.provider_platforms SET state='disabled' WHERE id=2`)
	_, path = request(platform)
	sentHome(residentOne, path)
}
