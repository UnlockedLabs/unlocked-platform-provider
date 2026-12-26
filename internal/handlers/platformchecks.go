package handlers

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
)

const (
	// platformCheckEvery is how often each enabled platform is checked when
	// nothing asks sooner.
	platformCheckEvery = 24 * time.Hour
	// platformChecksPerTick bounds the checks the worker runs each tick,
	// since each one calls the platform.
	platformChecksPerTick = 2
	// platformCheckTime bounds a test the worker runs, and
	// platformCheckRunTime one run from the page, which waits 30 seconds.
	platformCheckTime    = time.Minute
	platformCheckRunTime = 25 * time.Second
	// certificateWarning is how long before a platform's signing certificate
	// expires the check warns.
	certificateWarning = 60 * 24 * time.Hour
)

// platformChecks is the connection test of p: the checks of its saved
// settings, its signing certificate's expiry and the connector's own checks.
// It only reads.
func (s *server) platformChecks(ctx context.Context, p models.Platform) ([]providers.SetupCheck, error) {
	checks := []providers.SetupCheck{}
	add := func(id, label, status, message string) {
		checks = append(checks, providers.SetupCheck{ID: id, Label: label, Status: status, Message: message})
	}
	if p.State != stateEnabled {
		add("enabled", "Platform availability", "fail", "The platform is disabled or archived. Enable it in the platform connection settings when ready.")
	} else {
		add("enabled", "Platform availability", "pass", "The platform is enabled.")
	}
	launch, found, err := s.store.FindLaunchConfig(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if found {
		if validBrowserOrigin(launch.PublicOrigin) {
			add("browser_origin", "Resident browser address", "pass", "A valid browser address is saved. Browser reachability and resident sign-in still need a live resident test.")
		} else {
			add("browser_origin", "Resident browser address", "fail", "Save a valid resident-facing platform browser address in the platform details.")
		}
	}
	options := platformOptions(p)
	c, err := s.connector(p, providers.OpCheckConfiguration)
	sp, saved, spErr := s.store.GetSAMLServiceProvider(ctx, p.ID)
	if spErr != nil {
		return nil, spErr
	}
	if _, saml := c.(providers.SignInProvisioning); err == nil && saml {
		_, started := c.(providers.SAMLPlatformStarted)
		if !saved {
			add("sso_registration", signInCheckLabel, "fail", "Save "+p.Name+"'s SAML settings under Resident sign-in on this platform's Platform Setup page.")
		} else if started && sp.SigningCertificates == "" {
			add("sso_registration", signInCheckLabel, "fail", "Choose "+p.Name+"'s signing certificate file under Resident sign-in on this platform's Platform Setup page, so UnlockEd can check the sign-in requests it signs.")
		} else {
			add("sso_registration", signInCheckLabel, "pass", "The platform's SAML settings are saved. The platform must also be set up with UnlockEd's metadata; this check doesn't sign anyone in.")
		}
	}
	_, registrar := c.(providers.SAMLRegistrar)
	if err == nil && registrar {
		if !saved || p.ExternalAuthProviderID == "" {
			add("sso_registration", signInCheckLabel, "fail", "Set up resident sign-in under Resident sign-in on this platform's Platform Setup page.")
		} else {
			add("sso_registration", signInCheckLabel, "pass", "UnlockEd's sign-in is set up in "+p.Name+" and "+p.Name+"'s SAML settings are saved. This check doesn't sign anyone in.")
		}
	}
	if check, ok := certificateCheck(p.Name, sp.SigningCertificates, registrar, time.Now()); ok {
		checks = append(checks, check)
	}
	if err != nil {
		add("connector", "Connector and platform checks", "fail", err.Error())
		return checks, nil
	}
	if _, ok := c.(providers.OrgDirectory); ok {
		units, err := s.store.GetMappedOrgUnitIDs(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		options[providers.MappedOrgUnitsOption] = strings.Join(units, ",")
	}
	if registrar {
		if idp, err := s.identityProvider(); err == nil {
			options[canvas.OptionIdPEntityID] = idp.MetadataURL.String()
		}
	}
	result, err := c.CheckConfiguration(ctx, providers.SetupRequest{Options: options})
	if err != nil {
		add("connector", "Connector and platform checks", "fail", providerFailed(providers.OpCheckConfiguration, err, "The connector could not complete the setup test. Check the platform's address, credentials and permissions.").Error())
		return checks, nil
	}
	return withRequiredChecks(c, append(checks, result...)), nil
}

// certificateCheck reports on the newest of the platform's saved signing
// certificates: failing once it has expired and warning within
// certificateWarning of it. There's nothing to report without one. A
// registrar platform's (Canvas's) certificate is only needed for sign-ins the
// platform starts.
func certificateCheck(name, stored string, registrar bool, now time.Time) (providers.SetupCheck, bool) {
	var newest time.Time
	for _, c := range strings.Fields(stored) {
		der, err := base64.StdEncoding.DecodeString(c)
		if err != nil {
			continue
		}
		if cert, err := x509.ParseCertificate(der); err == nil && cert.NotAfter.After(newest) {
			newest = cert.NotAfter
		}
	}
	if newest.IsZero() {
		return providers.SetupCheck{}, false
	}
	check := providers.SetupCheck{ID: "certificate_expiry", Label: "Signing certificate expiry", Status: "pass"}
	date := newest.Format("January 2, 2006")
	renew := "Get " + name + "'s new signing certificate and save it under Resident sign-in."
	effect := "sign-ins from " + name + " are refused"
	if registrar {
		renew = "Once " + name + " has a new certificate, set up resident sign-in again."
		effect = "sign-ins " + name + " starts are refused; courses opened from UnlockEd still work"
	}
	switch {
	case !now.Before(newest):
		check.Status = "fail"
		check.Message = name + "'s signing certificate expired on " + date + ", so " + effect + ". " + renew
	case newest.Sub(now) < certificateWarning:
		check.Status = "warn"
		check.Message = name + "'s signing certificate expires on " + date + ". After that " + effect + ". " + renew
	default:
		check.Message = name + "'s signing certificate is valid until " + date + "."
	}
	return check, true
}

// checksStatus is a test's overall status: needing attention when a check
// fails, and passed with warnings when one warns, such as a certificate
// expiring soon.
func checksStatus(checks []providers.SetupCheck) string {
	status := "checks_passed"
	for _, c := range checks {
		switch c.Status {
		case "fail":
			return "needs_attention"
		case "warn":
			status = "checks_passed_with_warnings"
		}
	}
	return status
}

// withRequiredChecks fails each of the connector's required checks that
// didn't pass, so the test needs attention and says why. A test that already
// failed is left alone, since a required check is often skipped after a
// failure.
func withRequiredChecks(c providers.Connector, checks []providers.SetupCheck) []providers.SetupCheck {
	r, ok := c.(providers.ReadinessChecks)
	if !ok || checksStatus(checks) == "needs_attention" {
		return checks
	}
	for _, id := range r.RequiredChecks() {
		i := slices.IndexFunc(checks, func(c providers.SetupCheck) bool { return c.ID == id })
		switch {
		case i < 0:
			checks = append(checks, providers.SetupCheck{ID: id, Label: "Required check", Status: "fail", Message: "This required check didn't run. Test again, and contact support if it continues."})
		case checks[i].Status != "pass":
			checks[i].Status = "fail"
		}
	}
	return checks
}

// errCheckNotDue is a worker's test that another test, run since the
// platform was listed, already covers.
var errCheckNotDue = errors.New("platform check no longer due")

// requestPlatformCheck asks the worker to test the platform soon, such as
// after its settings are saved. A failure is only logged: the daily check
// still runs.
func (s *server) requestPlatformCheck(ctx context.Context, provider uint) {
	if err := s.store.RequestPlatformCheck(ctx, provider); err != nil {
		slog.Warn("request a platform check", "provider_id", provider, "error", err)
	}
}

// runPlatformCheck tests p, within limit, and saves the result. One test of
// p runs at a time across every worker and serve instance: another returns
// database.ErrCheckRunning, and the worker's returns errCheckNotDue when the test
// another ran meanwhile covers it.
func (s *server) runPlatformCheck(ctx context.Context, p models.Platform, trigger string, limit time.Duration) (saved models.PlatformCheck, err error) {
	err = s.store.TryWithPlatformCheckLock(ctx, p.ID, func() error {
		if trigger != "manual" {
			due, err := s.store.PlatformCheckDue(ctx, p.ID, trigger, platformCheckEvery)
			if err != nil {
				return err
			}
			if !due {
				return errCheckNotDue
			}
		}
		var err error
		saved, err = s.testPlatform(ctx, p, trigger, limit)
		return err
	})
	return saved, err
}

// testPlatform tests p and saves the result, dated when it started: a save
// requested while it ran is newer, so it stays requested and its settings
// are tested too. The database's clock dates both. A test stopped by ctx,
// such as the worker shutting down, isn't saved, since its failures would be
// its own.
func (s *server) testPlatform(ctx context.Context, p models.Platform, trigger string, limit time.Duration) (models.PlatformCheck, error) {
	started, err := s.store.Now(ctx)
	if err != nil {
		return models.PlatformCheck{}, err
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	checks, err := s.platformChecks(ctx, p)
	if parent.Err() != nil {
		return models.PlatformCheck{}, parent.Err()
	}
	if err != nil {
		slog.Warn("platform check failed", "provider_id", p.ID, "error", err)
		checks = []providers.SetupCheck{{ID: "connector", Label: "Connector and platform checks", Status: "fail", Message: "The check couldn't finish. It runs again after the next save or tomorrow."}}
	}
	raw, err := json.Marshal(checks)
	if err != nil {
		return models.PlatformCheck{}, err
	}
	return s.store.SavePlatformCheck(context.WithoutCancel(ctx), p.ID, checksStatus(checks), string(raw), trigger, started)
}

// runDueChecks tests up to limit platforms: first those whose settings were
// saved since their last check, then enabled ones not checked for a day.
func (s *server) runDueChecks(ctx context.Context, limit int) {
	type due struct {
		ID      uint
		Trigger string
	}
	requested, err := s.store.GetRequestedPlatformChecks(ctx, limit)
	if err != nil {
		slog.Warn("list requested platform checks", "error", err)
		return
	}
	list := make([]due, 0, limit)
	for _, id := range requested {
		list = append(list, due{ID: id, Trigger: "saved"})
	}
	if len(list) < limit {
		active, err := s.activePlatforms(ctx)
		if err != nil {
			slog.Warn("list platforms to check", "error", err)
			return
		}
		recent, err := s.store.GetPlatformsCheckedSince(ctx, time.Now().Add(-platformCheckEvery))
		if err != nil {
			slog.Warn("list checked platforms", "error", err)
			return
		}
		skip := map[uint]bool{}
		for _, id := range recent {
			skip[id] = true
		}
		for _, d := range list {
			skip[d.ID] = true
		}
		var stale []uint
		for id := range active {
			if !skip[id] {
				stale = append(stale, id)
			}
		}
		slices.Sort(stale)
		for _, id := range stale {
			if len(list) == limit {
				break
			}
			list = append(list, due{ID: id, Trigger: "daily"})
		}
	}
	for _, d := range list {
		p, found, err := s.anyPlatform(ctx, d.ID)
		if err != nil {
			slog.Warn("read platform to check", "provider_id", d.ID, "error", err)
			continue
		}
		if !found {
			// Deleted since it was requested: nothing to test.
			if err := s.store.ClearPlatformCheckRequest(ctx, d.ID); err != nil {
				slog.Warn("clear a deleted platform's check request", "provider_id", d.ID, "error", err)
			}
			continue
		}
		_, err = s.runPlatformCheck(ctx, p, d.Trigger, platformCheckTime)
		if err != nil && ctx.Err() == nil && !errors.Is(err, database.ErrCheckRunning) && !errors.Is(err, errCheckNotDue) {
			slog.Warn("save platform check", "provider_id", d.ID, "error", err)
		}
	}
}

func platformCheckView(c models.PlatformCheck) map[string]any {
	checks := []providers.SetupCheck{}
	if c.Checks != "" {
		_ = json.Unmarshal([]byte(c.Checks), &checks)
	}
	status := c.Status
	if status == "" {
		status = "not_checked"
	}
	pending := c.RequestedAt != nil && (c.CheckedAt == nil || c.RequestedAt.After(*c.CheckedAt))
	return map[string]any{"status": status, "checks": checks, "trigger": c.Trigger, "checked_at": c.CheckedAt, "pending": pending}
}

// handlePlatformCheck answers the platform's last connection test, and
// whether another is due because its settings were saved.
func (s *server) handlePlatformCheck(w http.ResponseWriter, r *http.Request) error {
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid provider")
	}
	c, err := s.store.GetPlatformCheck(r.Context(), id)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, platformCheckView(c))
	return nil
}

// handlePlatformCheckRun runs the platform's connection test now and saves it.
func (s *server) handlePlatformCheckRun(w http.ResponseWriter, r *http.Request) error {
	p, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	c, err := s.runPlatformCheck(r.Context(), p, "manual", platformCheckRunTime)
	if errors.Is(err, database.ErrCheckRunning) {
		return fail("A connection test of " + p.Name + " is running now. Its result shows here when it finishes.")
	}
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, platformCheckView(c))
	return nil
}
