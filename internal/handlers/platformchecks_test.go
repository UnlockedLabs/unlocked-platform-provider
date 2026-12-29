package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type savedCheck struct {
	Status    string                 `json:"status"`
	Checks    []providers.SetupCheck `json:"checks"`
	Trigger   string                 `json:"trigger"`
	CheckedAt *time.Time             `json:"checked_at"`
	Pending   bool                   `json:"pending"`
}

func (f *fixture) platformCheck(id string) savedCheck {
	f.t.Helper()
	var c savedCheck
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/providers/"+id+"/checks", nil), &c)
	return c
}

// TestSavingSettingsChecksThePlatform checks a save asks the worker to test
// the platform, which it does on its next tick and saves, and that the result
// is kept until the day is out.
func TestSavingSettingsChecksThePlatform(t *testing.T) {
	f := newFixture(t)
	if c := f.platformCheck("1"); c.Status != "not_checked" || c.CheckedAt != nil || c.Pending {
		t.Fatalf("%+v", c)
	}
	f.refused(warden, "GET", "/api/platform-provider/providers/1/checks", nil, "System administrator access required")

	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://platform.state.example"})
	if c := f.platformCheck("1"); !c.Pending {
		t.Fatalf("save didn't ask for a check: %+v", c)
	}
	w := f.worker()
	w.CheckPlatforms(context.Background())
	c := f.platformCheck("1")
	if c.Pending || c.Trigger != "saved" || c.CheckedAt == nil || c.Status != "checks_passed" {
		t.Fatalf("%+v", c)
	}
	ids := []string{}
	for _, check := range c.Checks {
		ids = append(ids, check.ID)
	}
	if strings.Join(ids, ",") != "enabled,browser_origin,api" {
		t.Fatal(ids)
	}

	// Checked today: the next ticks leave it alone.
	first := *c.CheckedAt
	w.CheckPlatforms(context.Background())
	if c := f.platformCheck("1"); !c.CheckedAt.Equal(first) {
		t.Fatal("checked again within the day")
	}

	// A day later it's checked again.
	f.db.Exec("UPDATE platform_checks SET checked_at=now()-interval '25 hours'")
	w.CheckPlatforms(context.Background())
	if c := f.platformCheck("1"); c.Trigger != "daily" || !c.CheckedAt.After(first) {
		t.Fatalf("%+v", c)
	}

	// The button runs it now.
	var manual savedCheck
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/providers/1/checks", nil), &manual)
	if manual.Trigger != "manual" || manual.Status != "checks_passed" {
		t.Fatalf("%+v", manual)
	}

	// A failing check is saved as needing attention.
	f.setPlatform(1, map[string]any{"state": "disabled"})
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/providers/1/checks", nil), &manual)
	if manual.Status != "needs_attention" || manual.Checks[0].ID != "enabled" || manual.Checks[0].Status != "fail" {
		t.Fatalf("%+v", manual)
	}
}

// TestDailyChecksCoverEnabledPlatforms checks platforms never saved are
// checked too, a few per tick, and disabled ones aren't.
func TestDailyChecksCoverEnabledPlatforms(t *testing.T) {
	f, _ := orgFixture(t)
	f.setPlatform(2, map[string]any{"state": "disabled"})
	f.worker().CheckPlatforms(context.Background())
	if c := f.platformCheck("1"); c.Trigger != "daily" {
		t.Fatalf("%+v", c)
	}
	if c := f.platformCheck("2"); c.CheckedAt != nil {
		t.Fatal("disabled platform checked")
	}
}

// TestCheckReadsOnlyMappedSchools checks a platform with schools is tested
// on the schools its facilities use.
func TestCheckReadsOnlyMappedSchools(t *testing.T) {
	f, org := orgFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6592"})
	f.worker().CheckPlatforms(context.Background())
	org.mu.Lock()
	asked := org.lastSetup.Options[providers.MappedOrgUnitsOption]
	org.mu.Unlock()
	if asked != "6592" || f.platformCheck("2").Trigger != "saved" {
		t.Fatalf("%q %+v", asked, f.platformCheck("2"))
	}
}

func testCertificate(t *testing.T, notAfter time.Time) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "platform"}, NotBefore: notAfter.Add(-365 * 24 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

// TestCertificateCheck checks the newest saved certificate decides: valid,
// expiring within 60 days, or expired, with what that means for each kind of
// platform.
func TestCertificateCheck(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	old, soon, later := testCertificate(t, now.Add(-time.Hour)), testCertificate(t, now.Add(30*24*time.Hour)), testCertificate(t, now.Add(200*24*time.Hour))
	if _, ok := certificateCheck("Canvas", "", true, now); ok {
		t.Fatal("reported without a certificate")
	}
	cases := []struct {
		stored, status, has string
		registrar           bool
	}{
		{old + "\n" + later, "pass", "valid until", false},
		{soon, "warn", "Get Essential Education's new signing certificate", false},
		{old, "fail", "sign-ins from Essential Education are refused", false},
		{old, "fail", "courses opened from UnlockEd still work", true},
	}
	for _, c := range cases {
		name := "Essential Education"
		if c.registrar {
			name = "Canvas"
		}
		got, ok := certificateCheck(name, c.stored, c.registrar, now)
		if !ok || got.ID != "certificate_expiry" || got.Status != c.status || !strings.Contains(got.Message, c.has) {
			t.Fatalf("%+v", got)
		}
	}
}

// TestWarningIsInTheOverallStatus checks a warning, such as a certificate
// expiring soon, shows in a test's overall status, and a failure outranks it.
func TestWarningIsInTheOverallStatus(t *testing.T) {
	pass := providers.SetupCheck{Status: "pass"}
	warn := providers.SetupCheck{Status: "warn"}
	fail := providers.SetupCheck{Status: "fail"}
	for _, c := range []struct {
		checks []providers.SetupCheck
		want   string
	}{
		{[]providers.SetupCheck{pass}, "checks_passed"},
		{[]providers.SetupCheck{pass, warn}, "checks_passed_with_warnings"},
		{[]providers.SetupCheck{warn, fail}, "needs_attention"},
	} {
		if got := checksStatus(c.checks); got != c.want {
			t.Fatal(c.checks, got)
		}
	}
}

// readyPlatform is a connector that names its required checks.
type readyPlatform struct {
	fakePlatform
	required []string
}

func (r *readyPlatform) RequiredChecks() []string { return r.required }

// TestRequiredChecksMustPass checks a platform isn't ready when one of its
// connector's required checks is missing or didn't pass, and that a test
// that already failed is left as it is.
func TestRequiredChecksMustPass(t *testing.T) {
	c := &readyPlatform{required: []string{"enabled", "users"}}
	check := func(id, status string) providers.SetupCheck { return providers.SetupCheck{ID: id, Status: status} }
	if got := checksStatus(withRequiredChecks(c, []providers.SetupCheck{check("enabled", "pass"), check("users", "pass")})); got != "checks_passed" {
		t.Fatalf("every required check passed: %s", got)
	}
	missing := withRequiredChecks(c, []providers.SetupCheck{check("enabled", "pass")})
	if checksStatus(missing) != "needs_attention" || missing[len(missing)-1].ID != "users" {
		t.Fatalf("a required check missing: %+v", missing)
	}
	if got := checksStatus(withRequiredChecks(c, []providers.SetupCheck{check("enabled", "pass"), check("users", "warn")})); got != "needs_attention" {
		t.Fatalf("a required check warned: %s", got)
	}
	failed := []providers.SetupCheck{check("connector", "fail")}
	if got := withRequiredChecks(c, failed); len(got) != 1 {
		t.Fatalf("an already failed test changed: %+v", got)
	}
	if got := checksStatus(withRequiredChecks(&fakePlatform{}, nil)); got != "checks_passed" {
		t.Fatalf("a connector without required checks: %s", got)
	}
}

// TestOneCheckOfAPlatformAtATime checks a platform being tested isn't tested
// again at the same moment, by a second worker or from the page, and that a
// worker that listed it before another's test finished doesn't repeat it.
func TestOneCheckOfAPlatformAtATime(t *testing.T) {
	f := newFixture(t)
	runs := 0
	f.remote.mu.Lock()
	f.remote.duringCheck = func(context.Context) {
		runs++
		if runs > 1 {
			return
		}
		f.worker().CheckPlatforms(context.Background())
		f.refused(central, "POST", "/api/platform-provider/providers/1/checks", nil, "A connection test of Demo Platform is running now. Its result shows here when it finishes.")
	}
	f.remote.mu.Unlock()
	f.worker().CheckPlatforms(context.Background())
	if c := f.platformCheck("1"); runs != 1 || c.Trigger != "daily" {
		t.Fatalf("runs %d: %+v", runs, c)
	}
	w := f.worker()
	p, _, err := w.s.anyPlatform(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, trigger := range []string{"daily", "saved"} {
		if _, err := w.s.runPlatformCheck(context.Background(), p, trigger, time.Minute); !errors.Is(err, errCheckNotDue) {
			t.Fatal(trigger, err)
		}
	}
	if runs != 1 {
		t.Fatal("tested again though not due", runs)
	}
}

// TestSaveDuringACheckIsTestedToo checks settings saved while a test runs
// stay due, so the next tick tests them, and that opening the settings
// doesn't ask for a test while saving them does.
func TestSaveDuringACheckIsTestedToo(t *testing.T) {
	f := newFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://platform.state.example"})
	saved := false
	f.remote.mu.Lock()
	f.remote.duringCheck = func(context.Context) {
		if !saved {
			saved = true
			f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "https://learn.state.example"})
		}
	}
	f.remote.mu.Unlock()
	w := f.worker()
	w.CheckPlatforms(context.Background())
	if c := f.platformCheck("1"); !saved || !c.Pending || c.CheckedAt == nil {
		t.Fatalf("save during the test isn't due: %+v", c)
	}
	first := *f.platformCheck("1").CheckedAt
	w.CheckPlatforms(context.Background())
	if c := f.platformCheck("1"); c.Pending || !c.CheckedAt.After(first) {
		t.Fatalf("save during the test wasn't tested: %+v", c)
	}

	// Reading SAML settings asks for nothing; saving them asks for a test.
	f.ok(central, "PUT", "/api/platform-provider/providers/1/saml", map[string]string{"entity_id": "https://platform.example.org/saml", "acs_url": "https://platform.example.org/saml/acs"})
	if !f.platformCheck("1").Pending {
		t.Fatal("saving the SAML settings didn't ask for a test")
	}
	w.CheckPlatforms(context.Background())
	f.ok(central, "GET", "/api/platform-provider/providers/1/saml", nil)
	if f.platformCheck("1").Pending {
		t.Fatal("reading the SAML settings asked for a test")
	}
}

// TestStoppedCheckIsNotSaved checks a test cut short by the worker stopping
// leaves the last result alone instead of saving its own failure.
func TestStoppedCheckIsNotSaved(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.remote.mu.Lock()
	f.remote.duringCheck = func(context.Context) { cancel() }
	f.remote.mu.Unlock()
	f.worker().CheckPlatforms(ctx)
	if c := f.platformCheck("1"); c.CheckedAt != nil || c.Status != "not_checked" {
		t.Fatalf("stopped test saved: %+v", c)
	}
}

// TestWarningResultIsSaved checks a test with a warning, such as a signing
// certificate expiring within 60 days, is saved as passed with warnings, so
// the page shows it and the worker doesn't test the platform again.
func TestWarningResultIsSaved(t *testing.T) {
	f := newFixture(t)
	coreExec(t, f.owner, `INSERT INTO provider.platform_saml_service_providers(provider_id,entity_id,acs_url,actor_id,signing_certificates) VALUES (1,'https://platform.example.org/saml','https://platform.example.org/saml/acs',9,$1)`,
		testCertificate(t, time.Now().Add(30*24*time.Hour)))
	var manual savedCheck
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/providers/1/checks", nil), &manual)
	if manual.Status != "checks_passed_with_warnings" || manual.CheckedAt == nil {
		t.Fatalf("%+v", manual)
	}
	first := *manual.CheckedAt
	f.worker().CheckPlatforms(context.Background())
	if c := f.platformCheck("1"); c.Status != "checks_passed_with_warnings" || !c.CheckedAt.Equal(first) {
		t.Fatalf("tested again or not saved: %+v", c)
	}
}
