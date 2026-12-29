package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// startedPlatform completes only sign-ins it started, like Essential Education.
type startedPlatform struct {
	*orgPlatform
	last *providers.SAMLStudent
}

func (s *startedPlatform) SAMLSubject(student providers.SAMLStudent) (providers.SAMLSubject, error) {
	s.last = &student
	return s.orgPlatform.SAMLSubject(student)
}

func (s *startedPlatform) SAMLLaunchURL(entityID string) (string, error) {
	return entityID + "/launch", nil
}

func signingSP(t *testing.T) saml.ServiceProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "platform"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	acs, _ := url.Parse("https://ee.example.org/saml/acs")
	return saml.ServiceProvider{EntityID: "https://ee.example.org/saml", AcsURL: *acs, Key: key, Certificate: cert, SignatureMethod: dsig.RSASHA256SignatureMethod}
}

// TestPlatformStartedLaunch checks that the sign-in the platform asks for
// carries every current course with the one chosen in UnlockEd first, and
// that the choice is used once and only while fresh.
func TestPlatformStartedLaunch(t *testing.T) {
	f, org := orgFixture(t)
	org.schools["6592"] = append(org.schools["6592"], providers.Course{ID: "MATH_ACADEMY", Name: "Math Academy"})
	started := &startedPlatform{orgPlatform: org}
	registry, err := providers.NewRegistry(
		providers.Registration{Descriptor: providers.Descriptor{ID: "canvas_oss", Name: "Test connector", Status: providers.StatusAvailable, Operations: f.remote.ops},
			Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) { return f.remote, nil }},
		providers.Registration{Descriptor: providers.Descriptor{ID: "essential_ed", Name: "Test schools", Status: providers.StatusAvailable, Operations: org.ops},
			Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) { return started, nil }},
	)
	if err != nil {
		t.Fatal(err)
	}
	platform := signingSP(t)
	var mu sync.Mutex
	published := func(sp saml.ServiceProvider) []byte {
		b, _ := xml.Marshal(sp.Metadata())
		return b
	}
	served := published(platform)
	serve := func(doc []byte) {
		mu.Lock()
		defer mu.Unlock()
		served = doc
	}
	metadataSite := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if served == nil {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(served)
	}))
	defer metadataSite.Close()
	metadataURL := metadataSite.URL + "/saml/sp/metadata.php/district"

	f.cfg.Registry = registry
	f.cfg.Transport = metadataSite.Client().Transport
	keys, err := LoadOrCreateSAMLKey(context.Background(), database.NewDB(f.db, f.cfg.Locks), testAppKey)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.SAML = keys
	f.cfg.AppURL = "https://unlocked.example"
	f.h = Handler(f.cfg)
	const spPath = "/api/platform-provider/providers/2/saml"
	settings := func(metadata string) map[string]string {
		return map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs", "metadata_url": metadata}
	}

	// Its metadata is required, and must be readable, allowed and its own.
	f.refused(central, "PUT", spPath, settings(""), "Choose Other Platform's signing certificate file")
	f.refused(central, "PUT", spPath, settings(metadataURL), errMetadataNotAllowed.Error())
	f.cfg.AllowedOrigins = append(f.cfg.AllowedOrigins, metadataSite.URL)
	f.h = Handler(f.cfg)
	f.refused(central, "PUT", spPath, settings("http://ee.example.org/metadata"), "Enter the platform's HTTPS SAML metadata URL")
	other := platform
	other.EntityID = "https://elsewhere.example/saml"
	serve(published(other))
	f.refused(central, "PUT", spPath, settings(metadataURL), `That metadata is for entity ID "https://elsewhere.example/saml", not the entity ID entered`)
	serve(published(platform))
	wrongACS := settings(metadataURL)
	wrongACS["acs_url"] = "https://ee.example.org/other-acs"
	f.refused(central, "PUT", spPath, wrongACS, "That metadata doesn't list the ACS URL entered")
	var saved struct {
		Certificates int `json:"signing_certificates"`
	}
	_ = json.Unmarshal(f.ok(central, "PUT", spPath, settings(metadataURL)), &saved)
	if saved.Certificates != 1 {
		t.Fatal(saved)
	}

	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6592"})
	for _, course := range []string{"GED_ACADEMY", "MATH_ACADEMY"} {
		f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/"+course+"/approval?facility_id=1", map[string]string{"decision": "approved"})
	}
	coreExec(t, f.owner, `INSERT INTO provider.platform_allocations(provider_id,facility_id,quantity,policy,enabled,actor_id) VALUES (2,1,5,'unverified',true,9)`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) SELECT id,101,'active',9 FROM provider.platform_allocations WHERE provider_id=2`)
	// Neither course has a platform account yet: the first sign-in makes it.
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed) VALUES
		(2,1,'GED_ACADEMY',101,'GED_ACADEMY:awaiting-sign-in:101','active','awaiting_sign_in'),
		(2,1,'MATH_ACADEMY',101,'MATH_ACADEMY:awaiting-sign-in:101','active','awaiting_sign_in')`)

	var md struct {
		XML string `json:"metadata_xml"`
	}
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/saml/metadata", nil), &md)
	if strings.Contains(md.XML, "bindings:HTTP-POST") || !strings.Contains(md.XML, "bindings:HTTP-Redirect") {
		t.Fatal(md.XML)
	}
	idpMeta := &saml.EntityDescriptor{}
	if err := xmlUnmarshal(md.XML, idpMeta); err != nil {
		t.Fatal(err)
	}
	platform.IDPMetadata = idpMeta

	// My Learning offers both courses with no launch configuration and no
	// account yet.
	ready := func(want bool) {
		t.Helper()
		var learning struct {
			Courses []map[string]any `json:"courses"`
		}
		_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &learning)
		if len(learning.Courses) != 2 || learning.Courses[0]["launch_ready"] != want || learning.Courses[1]["launch_ready"] != want {
			t.Fatal(learning.Courses)
		}
	}
	ready(true)

	rec := f.raw(residentOne, "GET", "/api/platform-provider/providers/2/courses/MATH_ACADEMY/launch")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "https://ee.example.org/saml/launch" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}

	ask := func(sp saml.ServiceProvider) *httptest.ResponseRecorder {
		t.Helper()
		req, err := sp.MakeAuthenticationRequest(sp.GetSSOBindingLocation(saml.HTTPRedirectBinding), saml.HTTPRedirectBinding, saml.HTTPPostBinding)
		if err != nil {
			t.Fatal(err)
		}
		u, err := req.Redirect("their-page", &sp)
		if err != nil {
			t.Fatal(err)
		}
		started.last = nil
		return f.raw(residentOne, "GET", u.RequestURI())
	}
	signIn := func() *providers.SAMLStudent {
		t.Helper()
		rec := ask(platform)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="RelayState" value="their-page"`) || started.last == nil {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return started.last
	}
	refusedSignIn := func(sp saml.ServiceProvider) {
		t.Helper()
		if rec := ask(sp); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != myLearningPath {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	// A request that isn't signed, or is signed with another key, is refused,
	// and the chosen course is kept for the real one.
	unsigned := platform
	unsigned.SignatureMethod = ""
	refusedSignIn(unsigned)
	impostor := signingSP(t)
	impostor.IDPMetadata = idpMeta
	refusedSignIn(impostor)
	sha1 := platform
	sha1.SignatureMethod = dsig.RSASHA1SignatureMethod
	refusedSignIn(sha1)
	// With the right key but only an expired copy of its certificate on
	// file, the request is refused too: crewjam doesn't check the dates.
	var current string
	if err := f.owner.QueryRow(`SELECT signing_certificates FROM provider.platform_saml_service_providers WHERE provider_id=2`).Scan(&current); err != nil {
		t.Fatal(err)
	}
	lapsed := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "platform"}, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, lapsed, lapsed, platform.Key.Public(), platform.Key)
	if err != nil {
		t.Fatal(err)
	}
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET signing_certificates=$1 WHERE provider_id=2`, base64.StdEncoding.EncodeToString(der))
	refusedSignIn(platform)
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET signing_certificates=$1 WHERE provider_id=2`, current)

	all := []string{"GED_ACADEMY", "MATH_ACADEMY"}
	if got := signIn(); got.Course != "MATH_ACADEMY" || !slices.Equal(got.Courses, all) {
		t.Fatal(got)
	}
	// The choice was used: a later sign-in the platform starts on its own
	// (a session that ran out) carries every course, none first.
	if got := signIn(); got.Course != "" || !slices.Equal(got.Courses, all) {
		t.Fatal(got)
	}
	// A stale choice, or one for a course the resident no longer has, is
	// ignored.
	coreExec(t, f.owner, `INSERT INTO provider.platform_saml_launches(provider_id,user_id,course_id,created_at) VALUES (2,101,'GED_ACADEMY',now()-interval '10 minutes')`)
	if got := signIn(); got.Course != "" {
		t.Fatal(got)
	}
	coreExec(t, f.owner, `UPDATE provider.platform_saml_launches SET course_id='WORK_ESSENTIALS', created_at=now()`)
	if got := signIn(); got.Course != "" {
		t.Fatal(got)
	}
	f.refused(residentOne, "GET", "/api/platform-provider/providers/2/courses/WORK_ESSENTIALS/launch", nil, "This course has not been approved and assigned to you")

	// The platform replaces its signing key: the service follows its
	// metadata when the refresh is due, and keeps the last good certificate
	// when the metadata can't be read.
	rotated := signingSP(t)
	rotated.IDPMetadata = idpMeta
	serve(published(rotated))
	s := newServer(f.cfg)
	s.refreshSPMetadata(context.Background()) // not due yet
	refusedSignIn(rotated)
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET metadata_tried_at=now()-interval '7 hours'`)
	s.refreshSPMetadata(context.Background())
	platform = rotated
	signIn()
	serve(nil)
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET metadata_tried_at=now()-interval '7 hours'`)
	s.refreshSPMetadata(context.Background())
	signIn()

	// A platform that publishes no metadata has its signing certificate
	// pasted instead. It replaces the metadata's, the refresh leaves it
	// alone, and saving again without it keeps it.
	pem := func(sp saml.ServiceProvider) string {
		return string(pemEncode(sp.Certificate.Raw))
	}
	pastedKey := signingSP(t)
	pastedKey.IDPMetadata = idpMeta
	withCert := func(cert string) map[string]string {
		in := settings("")
		in["signing_certificate"] = cert
		return in
	}
	both := withCert(pem(pastedKey))
	both["metadata_url"] = metadataURL
	f.refused(central, "PUT", spPath, both, "Enter Other Platform's SAML metadata URL or paste its signing certificate, not both")
	unreadable := "That isn't a certificate UnlockEd can read. Choose the signing certificate file (.crt or .pem) the platform sent."
	f.refused(central, "PUT", spPath, withCert("not a certificate"), unreadable)
	f.refused(central, "PUT", spPath, withCert("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----"), unreadable)
	f.refused(central, "PUT", spPath, withCert(string(pemEncode(expiredCertificate(t)))), "That signing certificate expired on "+time.Now().Add(-time.Hour).UTC().Format("January 2, 2006"))
	var view struct {
		Source       string           `json:"certificate_source"`
		Certificates []map[string]any `json:"certificates"`
		MetadataURL  string           `json:"metadata_url"`
	}
	_ = json.Unmarshal(f.ok(central, "PUT", spPath, withCert(pem(pastedKey))), &view)
	if view.Source != "pasted" || view.MetadataURL != "" || len(view.Certificates) != 1 || view.Certificates[0]["sha256"] == "" {
		t.Fatal(view)
	}
	refusedSignIn(platform)
	platform = pastedKey
	signIn()
	coreExec(t, f.owner, `UPDATE provider.platform_saml_service_providers SET metadata_tried_at=now()-interval '7 hours'`)
	serve(published(rotated))
	s.refreshSPMetadata(context.Background())
	signIn()
	_ = json.Unmarshal(f.ok(central, "PUT", spPath, settings("")), &view)
	if view.Source != "pasted" || len(view.Certificates) != 1 {
		t.Fatal(view)
	}
	signIn()

	// Without the facility's school, the course isn't offered and the launch
	// stops in UnlockEd.
	coreExec(t, f.owner, `DELETE FROM provider.platform_facility_org_units`)
	ready(false)
	f.refused(residentOne, "GET", "/api/platform-provider/providers/2/courses/MATH_ACADEMY/launch", nil, string(errNoOrgUnit))
}

func pemEncode(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func expiredCertificate(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "old"}, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}
