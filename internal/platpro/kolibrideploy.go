package platpro

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"

	"unlocked-platform-provider/internal/providers/kolibri"
)

// Every deployment runs its own Kolibri. The service adds it to Learning
// Platforms itself, from the deployment's settings, so nobody types its
// address, login or sign-on client: the platform row (with the facility the
// service's Kolibri account administers), the resident browser address, and
// the sign-on client. Afterwards it is set up like any other platform:
// Platform Setup checks, resident restrictions, seats and launches.

// KolibriDeployment is the deployment's Kolibri, from its settings. Empty
// BaseURL means the deployment runs no Kolibri.
type KolibriDeployment struct {
	// BaseURL (KOLIBRI_BASE_URL) is where the service reaches Kolibri, over
	// HTTPS.
	BaseURL string
	// BrowserURL (KOLIBRI_BROWSER_URL) is where residents' browsers reach it.
	BrowserURL string
	// Username and Password (KOLIBRI_ADMIN_USERNAME, KOLIBRI_ADMIN_PASSWORD)
	// are the service's Kolibri account, from the deployment's kolibri-admin
	// secret, which Kolibri provisions itself with.
	Username, Password string
	// AcceptFacility (KOLIBRI_ACCEPT_NEW_FACILITY) is set only on purpose,
	// to start over with a Kolibri whose database was replaced: the new
	// facility's ID. Residents' accounts and work in the old database are
	// not carried over.
	AcceptFacility string
}

// Configured reports whether the deployment runs a Kolibri.
func (k KolibriDeployment) Configured() bool {
	return k.BaseURL != "" || k.BrowserURL != "" || k.Username != "" || k.Password != ""
}

// Validate checks a configured deployment Kolibri's settings.
func (k KolibriDeployment) Validate() error {
	if k.BaseURL == "" || k.BrowserURL == "" || k.Username == "" || k.Password == "" {
		return errors.New("KOLIBRI_BASE_URL, KOLIBRI_BROWSER_URL, KOLIBRI_ADMIN_USERNAME and KOLIBRI_ADMIN_PASSWORD must be set together")
	}
	// Kolibri's provisioning (unlocked_provision) refuses the same values, so
	// the account it creates is always the one the service signs in as.
	if strings.ContainsFunc(k.Username, unicode.IsSpace) {
		return errors.New("KOLIBRI_ADMIN_USERNAME can't contain spaces or line breaks")
	}
	if strings.ContainsAny(k.Password, "\r\n") {
		return errors.New("KOLIBRI_ADMIN_PASSWORD can't contain line breaks")
	}
	if _, err := (kolibri.Credentials{Username: k.Username, Password: k.Password}).Encode(); err != nil {
		return errors.New("KOLIBRI_ADMIN_USERNAME and KOLIBRI_ADMIN_PASSWORD are too long together; use a shorter password")
	}
	if u, err := url.Parse(k.BaseURL); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("KOLIBRI_BASE_URL must be an https address without a path")
	}
	if !validBrowserOrigin(k.BrowserURL) {
		return errors.New("KOLIBRI_BROWSER_URL must be an https address without a path (http only for a local loopback address)")
	}
	return nil
}

// kolibriPlatformName is the name the deployment's Kolibri is added with.
// Administrators may rename it.
const kolibriPlatformName = "Kolibri"

// errKolibriFacilities means the service's Kolibri account doesn't
// administer exactly one facility, so the platform's facility can't be
// chosen without an administrator.
var errKolibriFacilities = fmt.Errorf("%w: kolibri account must administer exactly one facility", errKolibriSetup)

// kolibriAttempts bounds how often EnsureKolibri tries, once a minute
// (reconcileRetry): long enough for Kolibri, UnlockEd's first administrator
// and the sign-on server to start.
var kolibriAttempts = 30

// errKolibriSetup marks a problem only someone can fix (the deployment's
// settings, or Kolibri's accounts), which trying again won't.
var errKolibriSetup = errors.New("kolibri setup needs attention")

// EnsureKolibri adds the deployment's Kolibri to Learning Platforms, or brings
// it in line with the deployment's settings. It tries until Kolibri,
// UnlockEd's first administrator and the sign-on server are ready, logging
// each failure, and gives up with an error after kolibriAttempts tries or at
// once on a problem only someone can fix.
func EnsureKolibri(ctx context.Context, cfg Config) {
	if cfg.DB == nil || !cfg.Kolibri.Configured() {
		return
	}
	s := &server{Config: cfg}
	const impact = "Until it is, Kolibri may be missing from Learning Platforms or residents may be unable to sign in to it."
	for attempt := 1; ; attempt++ {
		err := s.ensureKolibriOnce(ctx)
		if err == nil {
			if attempt > 1 {
				slog.Info("deployment Kolibri: set up", "attempts", attempt)
			}
			return
		}
		if errors.Is(err, errKolibriSetup) {
			slog.Error("deployment Kolibri: not set up, and trying again won't help; fix this and restart the service. "+impact, "error", err)
			return
		}
		if attempt >= kolibriAttempts {
			slog.Error("deployment Kolibri: not set up; gave up trying. Fix the error and restart the service. "+impact, "error", err, "attempts", attempt)
			return
		}
		slog.Warn("deployment Kolibri: not set up yet; trying again. "+impact, "error", err, "attempt", attempt, "of", kolibriAttempts, "retry_in", reconcileRetry.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconcileRetry):
		}
	}
}

func (s *server) ensureKolibriOnce(ctx context.Context) error {
	k := s.Kolibri
	creds, err := kolibri.Credentials{Username: k.Username, Password: k.Password}.Encode()
	if err != nil {
		return fmt.Errorf("%w: %v", errKolibriSetup, err)
	}
	base := normalizeBaseURL(k.BaseURL)
	p, found, err := s.deploymentKolibri(ctx, base)
	if err != nil {
		return err
	}
	if !found {
		if p, err = s.addDeploymentKolibri(ctx, base, creds); err != nil {
			return err
		}
	} else if p.AccessKey != creds {
		// The kolibri-admin secret changed.
		key, err := encryptAccessKey(s.AppKey, creds)
		if err != nil {
			return fmt.Errorf("encrypt access key: %w", err)
		}
		if err := s.DB.WithContext(ctx).Model(&platform{}).Where("id = ?", p.ID).
			Updates(map[string]any{"access_key": key, "updated_at": time.Now()}).Error; err != nil {
			return err
		}
	}
	if err := s.ensureKolibriBrowserAddress(ctx, p); err != nil {
		return err
	}
	if err := s.ensureKolibriSignOn(ctx, p); err != nil {
		return err
	}
	if found {
		return s.ensureKolibriFacility(ctx, p, creds)
	}
	return nil
}

// deploymentKolibri is the deployment's Kolibri platform: the one at the
// deployment's address, else the only Kolibri platform (added at an earlier
// address, or by Provider Platforms), which is moved to the deployment's
// address. Of several Kolibri platforms at other addresses, the one
// registered with the deployment's sign-on client is the deployment's.
func (s *server) deploymentKolibri(ctx context.Context, base string) (platform, bool, error) {
	list, err := s.loadPlatforms(s.DB.WithContext(ctx).Where("type = ?", providerplatforms.Kolibri).Order("id"))
	if err != nil || len(list) == 0 {
		return platform{}, false, err
	}
	for _, p := range list {
		if strings.EqualFold(normalizeBaseURL(p.BaseURL), base) {
			return p, true, nil
		}
	}
	p := list[0]
	if len(list) > 1 {
		var owners []uint
		if s.OIDC.KolibriClientID != "" {
			if err := s.DB.WithContext(ctx).Model(&oidcClient{}).Where("client_id = ?", s.OIDC.KolibriClientID).
				Pluck("provider_platform_id", &owners).Error; err != nil {
				return platform{}, false, err
			}
		}
		i := -1
		for j, q := range list {
			if slices.Contains(owners, q.ID) {
				i = j
			}
		}
		if len(owners) != 1 || i < 0 {
			return platform{}, false, fmt.Errorf("%w: %d Kolibri platforms and none at %s; leave one", errKolibriSetup, len(list), base)
		}
		p = list[i]
	}
	if err := s.DB.WithContext(ctx).Model(&platform{}).Where("id = ?", p.ID).
		Updates(map[string]any{"base_url": base, "updated_at": time.Now()}).Error; err != nil {
		return platform{}, false, err
	}
	slog.Info("deployment Kolibri moved to the deployment's address", "platform", p.ID)
	p.BaseURL = base
	return p, true, nil
}

// addDeploymentKolibri adds the platform, with the one facility the
// service's Kolibri account administers.
func (s *server) addDeploymentKolibri(ctx context.Context, base, creds string) (platform, error) {
	facilities, err := s.kolibriFacilities(ctx, base, creds)
	if err != nil {
		return platform{}, err
	}
	if len(facilities) != 1 {
		return platform{}, fmt.Errorf("%w (it administers %d)", errKolibriFacilities, len(facilities))
	}
	key, err := encryptAccessKey(s.AppKey, creds)
	if err != nil {
		return platform{}, fmt.Errorf("encrypt access key: %w", err)
	}
	p := platform{
		Type: providerplatforms.Kolibri, Name: kolibriPlatformName, AccountID: facilities[0].ID,
		AccessKey: key, BaseURL: base, State: stateEnabled,
	}
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := refuseDuplicate(tx, 0, p.BaseURL, p.AccountID); err != nil {
			return err
		}
		return tx.Create(&p).Error
	})
	if err != nil {
		return platform{}, err
	}
	slog.Info("deployment Kolibri added to Learning Platforms", "platform", p.ID)
	added, _, err := s.anyPlatform(ctx, p.ID)
	return added, err
}

// kolibriFacilities lists the facilities the service's Kolibri account
// administers.
func (s *server) kolibriFacilities(ctx context.Context, base, creds string) ([]kolibri.Facility, error) {
	lookup, cancel := context.WithTimeout(ctx, accountLookupTimeout)
	defer cancel()
	facilities, err := kolibri.ListFacilities(lookup, base, creds, s.Transport)
	if errors.Is(err, kolibri.ErrNoFacility) {
		return nil, fmt.Errorf("%w: KOLIBRI_ADMIN_USERNAME and KOLIBRI_ADMIN_PASSWORD don't match Kolibri's account: %v", errKolibriSetup, err)
	}
	if err != nil {
		return nil, fmt.Errorf("look up the facility: %w", err)
	}
	return facilities, nil
}

// ensureKolibriFacility checks the platform's facility is still in Kolibri.
// Residents' accounts and work live in Kolibri's database, which every
// redeploy keeps. A facility that's gone means that database was lost or
// replaced: the service stops so it can be restored from backup, rather
// than carry on with an empty Kolibri. Only KOLIBRI_ACCEPT_NEW_FACILITY,
// naming the new facility, starts over with it.
func (s *server) ensureKolibriFacility(ctx context.Context, p platform, creds string) error {
	facilities, err := s.kolibriFacilities(ctx, p.BaseURL, creds)
	if err != nil {
		return err
	}
	for _, f := range facilities {
		if f.ID == p.AccountID {
			return nil
		}
	}
	if len(facilities) != 1 {
		return fmt.Errorf("the platform's facility is gone and the %w (it administers %d)", errKolibriFacilities, len(facilities))
	}
	if s.Kolibri.AcceptFacility != facilities[0].ID {
		return fmt.Errorf("%w: Kolibri's data is missing: facility %s, which residents' accounts and work are in, isn't in Kolibri's database any more, so the database was lost or replaced. "+
			"Restore Kolibri's database from backup and restart Kolibri and the service. Only to start over without residents' Kolibri accounts and work, set KOLIBRI_ACCEPT_NEW_FACILITY=%s and restart the service",
			errKolibriSetup, p.AccountID, facilities[0].ID)
	}
	if err := s.startKolibriOver(ctx, p, facilities[0].ID); err != nil {
		return err
	}
	slog.Warn("deployment Kolibri: started over with a new facility, as KOLIBRI_ACCEPT_NEW_FACILITY set; residents' old Kolibri accounts, course approvals and enrollments were cleared, and resident restrictions must be applied again", "platform", p.ID, "facility", facilities[0].ID)
	return nil
}

// startKolibriOver moves the platform to a new Kolibri's facility and clears
// what pointed into the old one: residents' account links, course approvals,
// enrollments and their queued changes. Restrictions must be applied again.
// Seats and history are kept, so residents are enrolled again on their seats.
func (s *server) startKolibriOver(ctx context.Context, p platform, facility string) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&platform{}).Where("id = ?", p.ID).
			Updates(map[string]any{"account_id": facility, "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		if err := tx.Where("provider_platform_id = ?", p.ID).Delete(&userMapping{}).Error; err != nil {
			return err
		}
		for _, m := range []any{&coursePolicy{}, &courseAssignment{}, &courseOperation{}, &enrollmentRequest{}} {
			if err := tx.Where("provider_id = ?", p.ID).Delete(m).Error; err != nil {
				return err
			}
		}
		return tx.Model(&residentPolicy{}).Where("allocation_id IN (?)", tx.Model(&allocation{}).Select("id").Where("provider_id = ?", p.ID)).
			Updates(map[string]any{"status": "needs_attention", "message": "Kolibri was set up again. Apply the resident restrictions again.", "role_id": "", "verified_at": nil}).Error
	})
}

// ensureKolibriBrowserAddress saves the deployment's resident browser
// address. The change is recorded as UnlockEd's first system administrator's,
// the account that owns the deployment's settings.
func (s *server) ensureKolibriBrowserAddress(ctx context.Context, p platform) error {
	want := normalizeBaseURL(s.Kolibri.BrowserURL)
	saved, err := s.browserOrigin(ctx, p.ID)
	if err != nil || saved == want {
		return err
	}
	var admins []uint
	if err := s.DB.WithContext(ctx).Table("users").Where("role = ? AND deleted_at IS NULL", "system_admin").
		Order("id").Limit(1).Pluck("id", &admins).Error; err != nil {
		return err
	}
	if len(admins) == 0 {
		return errors.New("UnlockEd has no system administrator yet")
	}
	row := launchConfig{ProviderID: p.ID, PublicOrigin: want, ActorID: admins[0], UpdatedAt: time.Now()}
	return s.DB.WithContext(ctx).Save(&row).Error
}

// ensureKolibriSignOn makes Hydra's client for Kolibri the deployment's: its
// client ID and secret (kolibri-signin) and the callback on the browser
// address. Hydra's client is replaced each time, so a rotated secret, a moved
// address or a Hydra set up again all take effect when the service starts.
// The platform's oidc_clients row is the one record of it.
func (s *server) ensureKolibriSignOn(ctx context.Context, p platform) error {
	id := s.OIDC.KolibriClientID
	if !s.OIDC.complete() || id == "" || s.OIDC.KolibriClientSecret == "" {
		return nil
	}
	origin, err := s.browserOrigin(ctx, p.ID)
	if err != nil {
		return err
	}
	redirects := redirectURIs(p, origin)
	body := s.hydraClientBody(p, origin, redirects)
	resp, err := s.hydraRequest(ctx, "PUT", "/admin/clients/"+url.PathEscape(id), body)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		if resp, err = s.hydraRequest(ctx, "POST", "/admin/clients", body); err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			return fmt.Errorf("register the Kolibri sign-in client: hydra returned %s", resp.Status)
		}
		slog.Info("deployment Kolibri: sign-on client registered with Hydra", "platform", p.ID)
	} else if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("update the Kolibri sign-in client: hydra returned %s", resp.Status)
	}
	var stale []string
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []oidcClient
		if err := tx.Where("provider_platform_id = ? OR client_id = ?", p.ID, id).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		kept := false
		for _, r := range rows {
			if !kept && r.ProviderPlatformID == p.ID && r.ClientID == id {
				kept = true
				if err := tx.Model(&oidcClient{}).Where("id = ?", r.ID).
					Updates(map[string]any{"redirect_uris": strings.Join(redirects, ","), "client_name": p.Name, "client_secret": "", "updated_at": time.Now()}).Error; err != nil {
					return err
				}
				continue
			}
			// A client the deployment replaced, or the deployment's client
			// recorded on another Kolibri platform.
			if err := tx.Delete(&oidcClient{}, r.ID).Error; err != nil {
				return err
			}
			if r.ClientID != id && r.ProviderPlatformID == p.ID {
				stale = append(stale, r.ClientID)
			}
		}
		if kept {
			return nil
		}
		return tx.Create(&oidcClient{
			ProviderPlatformID: p.ID, ClientID: id, ClientName: p.Name,
			RedirectURIs: strings.Join(redirects, ","), Scopes: defaultScopes,
		}).Error
	})
	if err != nil {
		return err
	}
	for _, old := range stale {
		s.deleteHydraClient(ctx, old)
	}
	return nil
}

// deploymentManaged refuses an edit to a Kolibri platform's settings, which
// come from the deployment.
func deploymentManaged() error {
	return fail("Kolibri comes with this deployment. Its address, login and sign-in are set by the deployment.")
}

// kolibriSignOnCheck reports whether Hydra has the deployment's Kolibri
// sign-on client, with the callback on Kolibri's browser address.
func (s *server) kolibriSignOnCheck(ctx context.Context, p platform, clients []oidcClient) (string, string) {
	const restart = "Check the service's KOLIBRI_SIGNIN_CLIENT_ID and KOLIBRI_SIGNIN_CLIENT_SECRET and its sign-in settings, then restart it; it registers Kolibri's sign-in when it starts."
	if len(clients) == 0 || !s.OIDC.complete() {
		return "fail", "This deployment's Kolibri sign-in isn't registered. " + restart
	}
	origin, err := s.browserOrigin(ctx, p.ID)
	if err != nil {
		return "fail", "Kolibri's browser address couldn't be read."
	}
	want := redirectURIs(p, origin)
	got, found, err := s.hydraClientRedirects(ctx, clients[0].ClientID)
	switch {
	case err != nil:
		slog.Warn("Kolibri sign-on check: Hydra", "platform", p.ID, "error", err)
		return "fail", "UnlockEd's sign-in server couldn't be reached to check Kolibri's sign-in."
	case !found:
		return "fail", "UnlockEd's sign-in server no longer has Kolibri's sign-in client. " + restart
	case !slices.Equal(got, want) || clients[0].RedirectURIs != strings.Join(want, ","):
		return "fail", "Kolibri's sign-in is registered for a different address than its browser address. " + restart
	}
	return "pass", "UnlockEd's sign-in server has this deployment's Kolibri sign-in client, returning residents to " + want[0] + "."
}
