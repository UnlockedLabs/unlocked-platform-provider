package platpro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"
)

// Sign-on registration: a platform signs residents in through UnlockEd's
// OpenID Connect server (Ory Hydra). Registering creates a Hydra client for
// the platform, records it in oidc_clients, and for Canvas can also create the
// matching authentication provider in Canvas, whose ID is stored in
// provider_platforms.external_auth_provider_id. Ported from Provider
// Platforms' OidcClientFromProvider, autoRegisterCanvas, handleRegisterClient,
// handleRecreateClient, handleGetAllClients and handleGetOidcClient. The
// differences: only system administrators may use them, Hydra and Canvas
// failures are logged rather than echoed, and the Canvas call goes only to an
// allowed provider origin.

// OIDCConfig is what sign-on registration needs, from the environment
// Provider Platforms used: APP_URL, HYDRA_ADMIN_URL, HYDRA_PUBLIC_URL and
// ORY_TOKEN, plus CANVAS_DEV_URL.
type OIDCConfig struct {
	AppURL         string
	HydraAdminURL  string
	HydraPublicURL string
	OryToken       string
	// CanvasDevURL (CANVAS_DEV_URL) is, in development only, the address
	// Canvas's servers use to reach UnlockEd's sign-on (token exchange, user
	// info, signing keys), because there APP_URL is the browser's 127.0.0.1
	// and Canvas's container can't reach it. Unset in production: AppURL is
	// used, where the ingress publishes those paths.
	CanvasDevURL string
	// KolibriClientID and KolibriClientSecret (KOLIBRI_SIGNIN_CLIENT_ID and
	// KOLIBRI_SIGNIN_CLIENT_SECRET) are this deployment's Kolibri sign-on
	// client, generated when the deployment is created and kept in its
	// kolibri-signin secret, which Kolibri reads too. Registration creates the
	// Hydra client with them, so no secret is copied by hand or stored in the
	// database.
	KolibriClientID     string
	KolibriClientSecret string
}

// canvasSignOnBase is CanvasDevURL, or AppURL when it is unset.
func (c OIDCConfig) canvasSignOnBase() string {
	if c.CanvasDevURL != "" {
		return strings.TrimRight(c.CanvasDevURL, "/")
	}
	return strings.TrimRight(c.AppURL, "/")
}

func (c OIDCConfig) complete() bool {
	return c.AppURL != "" && c.HydraAdminURL != "" && c.OryToken != ""
}

// defaultScopes are the scopes every platform's client is granted.
const defaultScopes = "openid offline profile email"

// oidcClient is a row of oidc_clients, with Provider Platforms' columns.
type oidcClient struct {
	ID                 uint           `gorm:"primaryKey" json:"id"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	DeletedAt          gorm.DeletedAt `json:"-"`
	ProviderPlatformID uint           `gorm:"column:provider_platform_id" json:"provider_platform_id"`
	ClientID           string         `gorm:"column:client_id" json:"client_id"`
	ClientName         string         `gorm:"column:client_name" json:"client_name"`
	ClientSecret       string         `gorm:"column:client_secret" json:"client_secret"`
	RedirectURIs       string         `gorm:"column:redirect_uris" json:"redirect_uris"`
	Scopes             string         `gorm:"column:scopes" json:"scope"`
	CreateUserID       *uint          `json:"create_user_id"`
	UpdateUserID       *uint          `json:"update_user_id"`
}

func (oidcClient) TableName() string { return "oidc_clients" }

// clientResponse is what an administrator needs to configure the platform's
// sign-on by hand.
type clientResponse struct {
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	Scopes        string `json:"scope"`
	AuthEndpoint  string `json:"auth_url"`
	TokenEndpoint string `json:"token_url"`
}

func (s *server) clientToResponse(c oidcClient) clientResponse {
	return clientResponse{
		ClientID: c.ClientID, ClientSecret: c.ClientSecret, Scopes: c.Scopes,
		AuthEndpoint:  s.OIDC.AppURL + "/oauth2/auth",
		TokenEndpoint: s.OIDC.AppURL + "/oauth2/token",
	}
}

// redirectURIs is where Hydra may send the platform's sign-on responses.
// Canvas builds its callback from the address the browser reached it at, so
// the saved browser address is used when there is one, else the API address
// (base URL). Only one: Canvas clients use pairwise subjects, and Hydra
// refuses a pairwise client whose callbacks span hosts without a
// sector_identifier_uri.
func redirectURIs(p platform, browserOrigin string) []string {
	switch p.Type {
	case providerplatforms.CanvasOSS, providerplatforms.CanvasCloud:
		origin := strings.TrimRight(p.BaseURL, "/")
		if browserOrigin != "" {
			origin = strings.TrimRight(browserOrigin, "/")
		}
		return []string{origin + "/login/oauth2/callback"}
	case providerplatforms.Kolibri:
		// The add-on builds its callback from the address the browser
		// reached Kolibri at.
		origin := strings.TrimRight(p.BaseURL, "/")
		if browserOrigin != "" {
			origin = strings.TrimRight(browserOrigin, "/")
		}
		return []string{origin + "/oidccallback/"}
	}
	return []string{}
}

// outsideCallTimeout bounds each call registration makes to Hydra or Canvas.
// Registration makes at most three (recreate: delete, create, Canvas), so it
// answers well within Platform Setup's 30-second request limit.
const outsideCallTimeout = 8 * time.Second

// hydraClient is the HTTP client for Hydra's admin API.
func (s *server) hydraClient() *http.Client {
	return &http.Client{Timeout: outsideCallTimeout}
}

// corsOrigins are the browser origins Hydra accepts cross-origin requests
// from for p's client: UnlockEd, the sign-on server, and the platform's API
// and browser addresses. Only addresses the deployment set; never a fixed
// local one.
func (s *server) corsOrigins(p platform, browserOrigin string) []string {
	out := []string{}
	for _, raw := range []string{s.OIDC.AppURL, s.OIDC.HydraPublicURL, p.BaseURL, browserOrigin} {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			continue
		}
		origin := strings.ToLower(u.Scheme + "://" + u.Host)
		if !slices.Contains(out, origin) {
			out = append(out, origin)
		}
	}
	return out
}

// hydraClientBody is the Hydra client for p, with these callbacks.
func (s *server) hydraClientBody(p platform, browserOrigin string, redirects []string) map[string]any {
	body := map[string]any{
		"client_name":   p.Name,
		"client_uri":    p.BaseURL,
		"redirect_uris": redirects,
		"scope":         defaultScopes,
		// Provider Platforms' spelling; Hydra's default strategy is opaque.
		"acces_token_strategy": "opaque",
		"metadata":             map[string]any{"Origin": s.OIDC.AppURL},
		"response_types":       []string{"code", "id_token", "token"},
		"allowed_cors_origins": s.corsOrigins(p, browserOrigin),
		"grant_types":          []string{"authorization_code", "refresh_token"},
		"authorization_code_grant_access_token_lifespan":  "3h",
		"authorization_code_grant_id_token_lifespan":      "3h",
		"authorization_code_grant_refresh_token_lifespan": "3h",
		"skip_consent":        true,
		"skip_logout_consent": true,
	}
	switch p.Type {
	case providerplatforms.CanvasCloud, providerplatforms.CanvasOSS:
		body["token_endpoint_auth_method"] = "client_secret_post"
		body["subject_type"] = "pairwise"
	case providerplatforms.Kolibri:
		// The deployment's client ID and secret, which Kolibri reads too.
		body["client_id"] = s.OIDC.KolibriClientID
		body["client_secret"] = s.OIDC.KolibriClientSecret
		body["token_endpoint_auth_method"] = "client_secret_basic"
		// The add-on matches residents by their permanent sign-in ID.
		body["subject_type"] = "public"
	}
	return body
}

// hydraRequest sends body (if any) to Hydra's admin API and returns the
// response, which the caller closes.
func (s *server) hydraRequest(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.OIDC.HydraAdminURL+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.OIDC.OryToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.hydraClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach hydra: %w", err)
	}
	return resp, nil
}

// createHydraClient registers p with Hydra and returns the client to record.
// Kolibri's client is the deployment's, kept in line by EnsureKolibri.
func (s *server) createHydraClient(ctx context.Context, p platform) (oidcClient, error) {
	if p.Type == providerplatforms.Kolibri {
		return oidcClient{}, errors.New("Kolibri's sign-in client is the deployment's")
	}
	origin, err := s.browserOrigin(ctx, p.ID)
	if err != nil {
		return oidcClient{}, err
	}
	redirects := redirectURIs(p, origin)
	resp, err := s.hydraRequest(ctx, "POST", "/admin/clients", s.hydraClientBody(p, origin, redirects))
	if err != nil {
		return oidcClient{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return oidcClient{}, fmt.Errorf("hydra returned %s", resp.Status)
	}
	var created struct {
		ClientID     string `json:"client_id"`
		ClientName   string `json:"client_name"`
		ClientSecret string `json:"client_secret"`
		Scope        string `json:"scope"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&created); err != nil {
		return oidcClient{}, fmt.Errorf("read hydra client: %w", err)
	}
	if created.ClientID == "" || created.ClientSecret == "" {
		return oidcClient{}, errors.New("hydra returned no client credentials")
	}
	return oidcClient{
		ProviderPlatformID: p.ID, ClientID: created.ClientID, ClientName: created.ClientName,
		ClientSecret: created.ClientSecret, RedirectURIs: strings.Join(redirects, ","), Scopes: created.Scope,
	}, nil
}

// browserOrigin returns the platform's saved browser address, or "" if none.
func (s *server) browserOrigin(ctx context.Context, providerID uint) (string, error) {
	var rows []launchConfig
	if err := s.DB.WithContext(ctx).Where("provider_id = ?", providerID).Limit(1).Find(&rows).Error; err != nil {
		return "", fmt.Errorf("read browser address: %w", err)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].PublicOrigin, nil
}

// syncRedirectURIs brings the platform's registered Hydra clients, if any, in
// line with its current base URL and browser address: their callbacks and the
// origins they accept, so changing the browser address needs no
// re-registration (which would leave the old Canvas authentication provider
// behind), and clients registered with Provider Platforms' fixed local origin
// lose it.
func (s *server) syncRedirectURIs(ctx context.Context, p platform) error {
	var clients []oidcClient
	if err := s.DB.WithContext(ctx).Where("provider_platform_id = ?", p.ID).Order("id").Find(&clients).Error; err != nil {
		return err
	}
	if len(clients) == 0 || !s.OIDC.complete() {
		return nil
	}
	origin, err := s.browserOrigin(ctx, p.ID)
	if err != nil {
		return err
	}
	redirects := redirectURIs(p, origin)
	joined := strings.Join(redirects, ",")
	ops := []map[string]any{
		{"op": "replace", "path": "/redirect_uris", "value": redirects},
		{"op": "replace", "path": "/allowed_cors_origins", "value": s.corsOrigins(p, origin)},
	}
	for _, c := range clients {
		resp, err := s.hydraRequest(ctx, "PATCH", "/admin/clients/"+url.PathEscape(c.ClientID), ops)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("hydra returned %s", resp.Status)
		}
		if c.RedirectURIs == joined {
			continue
		}
		if err := s.DB.WithContext(ctx).Model(&oidcClient{}).Where("id = ?", c.ID).Update("redirect_uris", joined).Error; err != nil {
			return err
		}
	}
	return nil
}

// deleteHydraClient removes a client from Hydra. As in Provider Platforms, a
// failure is only logged: the client is replaced either way.
func (s *server) deleteHydraClient(ctx context.Context, clientID string) {
	req, err := http.NewRequestWithContext(ctx, "DELETE", s.OIDC.HydraAdminURL+"/admin/clients/"+url.PathEscape(clientID), nil)
	if err != nil {
		slog.Warn("hydra client delete failed", "error", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.OIDC.OryToken)
	resp, err := s.hydraClient().Do(req)
	if err != nil {
		slog.Warn("hydra client delete failed", "error", err)
		return
	}
	_ = resp.Body.Close()
}

// registerCanvasLogin creates the OpenID Connect authentication provider in
// the Canvas account that sends residents to UnlockEd to sign in, and returns
// its Canvas ID.
func (s *server) registerCanvasLogin(ctx context.Context, p platform, c oidcClient) (string, error) {
	if !s.allowedOrigin(p.BaseURL) {
		return "", errors.New("platform base URL is not an allowed provider origin")
	}
	if !numericID(p.AccountID) {
		return "", errors.New("Canvas account ID is not numeric")
	}
	form := url.Values{}
	form.Add("auth_type", "openid_connect")
	form.Add("client_id", c.ClientID)
	form.Add("client_secret", c.ClientSecret)
	endpoints, err := s.canvasLoginEndpoints(ctx)
	if err != nil {
		return "", err
	}
	for k, v := range endpoints {
		form.Add(k, v)
	}
	form.Add("login_attribute", "preferred_username")
	target := strings.TrimRight(p.BaseURL, "/") + "/api/v1/accounts/" + p.AccountID + "/authentication_providers"
	req, err := http.NewRequestWithContext(ctx, "POST", target, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+p.AccessKey)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Transport: s.Transport, Timeout: outsideCallTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("reach Canvas: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Canvas returned %s", resp.Status)
	}
	var created struct {
		ID json.Number `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&created); err != nil || !numericID(created.ID.String()) {
		return "", errors.New("Canvas returned no authentication provider ID")
	}
	return created.ID.String(), nil
}

// canvasLoginEndpoints are the sign-on settings Canvas is given. The
// browser is sent to UnlockEd's public address (APP_URL) to sign in.
// Canvas's own server calls (code-for-token exchange, user info, signing
// keys) go to APP_URL, or CANVAS_DEV_URL in development: in production the
// ingress publishes /oauth2, /userinfo and /.well-known/jwks.json there. Canvas
// also requires the issuer, to check the ID token's iss claim; it is read
// from Hydra's discovery document so it always matches what Hydra signs.
func (s *server) canvasLoginEndpoints(ctx context.Context) (map[string]string, error) {
	hydra := strings.TrimRight(s.OIDC.HydraPublicURL, "/")
	if hydra == "" {
		hydra = s.OIDC.canvasSignOnBase()
	}
	req, err := http.NewRequestWithContext(ctx, "GET", hydra+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.hydraClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach hydra discovery: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var discovery struct {
		Issuer string `json:"issuer"`
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hydra discovery returned %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&discovery); err != nil || discovery.Issuer == "" {
		return nil, errors.New("hydra discovery has no issuer")
	}
	lms := s.OIDC.canvasSignOnBase()
	return map[string]string{
		"authorize_url":     s.OIDC.AppURL + "/oauth2/auth",
		"token_url":         lms + "/oauth2/token",
		"userinfo_endpoint": lms + "/userinfo",
		"jwks_uri":          lms + "/.well-known/jwks.json",
		"issuer":            discovery.Issuer,
	}, nil
}

// canvasAuthProviderURL is the Canvas API address of a platform's sign-on
// authentication provider.
func canvasAuthProviderURL(p platform) string {
	return strings.TrimRight(p.BaseURL, "/") + "/api/v1/accounts/" + p.AccountID + "/authentication_providers/" + p.ExternalAuthProviderID
}

// syncCanvasLogin brings a registered Canvas authentication provider's
// sign-on addresses in line with canvasLoginEndpoints.
func (s *server) syncCanvasLogin(ctx context.Context, p platform) error {
	if p.ExternalAuthProviderID == "" || !numericID(p.ExternalAuthProviderID) || !numericID(p.AccountID) || !s.allowedOrigin(p.BaseURL) {
		return nil
	}
	client := &http.Client{Transport: s.Transport, Timeout: outsideCallTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	call := func(method string, body io.Reader) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, canvasAuthProviderURL(p), body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+p.AccessKey)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return client.Do(req)
	}
	resp, err := call("GET", nil)
	if err != nil {
		return fmt.Errorf("reach Canvas: %w", err)
	}
	var current map[string]any
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&current)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || err != nil {
		return fmt.Errorf("read Canvas authentication provider: %s", resp.Status)
	}
	endpoints, err := s.canvasLoginEndpoints(ctx)
	if err != nil {
		return err
	}
	form := url.Values{}
	for k, v := range endpoints {
		if current[k] != v {
			form.Set(k, v)
		}
	}
	if len(form) == 0 {
		return nil
	}
	resp, err = call("PUT", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("reach Canvas: %w", err)
	}
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("update Canvas authentication provider: %s: %s", resp.Status, detail)
	}
	slog.Info("Canvas sign-on addresses updated", "platform", p.ID, "fields", len(form))
	return nil
}

// reconcileRetry is how long ReconcileSignOn waits before trying again
// after a pass that could not reach Hydra or a platform.
var reconcileRetry = time.Minute

// ReconcileSignOn corrects every registered platform's sign-on settings when
// the service starts: Hydra callbacks from the current browser address, and
// Canvas's sign-on settings from the current configuration. Registrations made
// before a fix, or before a configuration change, are brought up to date
// without anyone re-saving or re-registering. Hydra or an LMS may still be
// starting (canvas-local takes minutes to boot), so a pass that fails is
// retried every reconcileRetry until one succeeds or ctx ends.
func ReconcileSignOn(ctx context.Context, cfg Config) {
	if cfg.DB == nil || !cfg.OIDC.complete() {
		return
	}
	s := &server{Config: cfg}
	for !s.reconcileOnce(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconcileRetry):
		}
	}
}

// reconcileOnce makes one reconcile pass and reports whether every platform
// was brought up to date.
func (s *server) reconcileOnce(ctx context.Context) bool {
	list, err := s.loadPlatforms(s.DB.WithContext(ctx))
	if err != nil {
		slog.Warn("sign-on reconcile: read platforms", "error", err)
		return false
	}
	ok := true
	for _, p := range list {
		if p.Type == providerplatforms.Kolibri {
			// The deployment's Kolibri sign-on is kept in line by EnsureKolibri.
			continue
		}
		if err := s.syncRedirectURIs(ctx, p); err != nil {
			slog.Warn("sign-on reconcile: Hydra callbacks; will retry", "platform", p.ID, "error", err)
			ok = false
		}
		if p.Type == providerplatforms.CanvasOSS || p.Type == providerplatforms.CanvasCloud {
			if err := s.syncCanvasLogin(ctx, p); err != nil {
				slog.Warn("sign-on reconcile: Canvas sign-on settings; will retry", "platform", p.ID, "error", err)
				ok = false
			}
		}
	}
	return ok
}

func numericID(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n > 0
}

// newClient registers p with Hydra, records the client, and stores the Canvas
// authentication provider's ID when autoRegister is set. As in Provider
// Platforms, a failed Canvas registration still keeps the client; the
// platform's external_auth_provider_id stays empty, and the setup check
// reports it.
func (s *server) newClient(ctx context.Context, p platform, autoRegister bool, actor uint) (oidcClient, error) {
	c, err := s.createHydraClient(ctx, p)
	if err != nil {
		slog.Warn("sign-on client registration failed", "platform", p.ID, "error", err)
		return oidcClient{}, fail("UnlockEd's sign-in server could not register this platform. Try again, and contact support if it continues.")
	}
	external := ""
	if autoRegister && (p.Type == providerplatforms.CanvasOSS || p.Type == providerplatforms.CanvasCloud) {
		if external, err = s.registerCanvasLogin(ctx, p, c); err != nil {
			slog.Warn("Canvas authentication provider registration failed", "platform", p.ID, "error", err)
		}
	}
	if actor != 0 {
		c.CreateUserID = &actor
	}
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&c).Error; err != nil {
			return err
		}
		return tx.Model(&platform{}).Where("id = ?", p.ID).Updates(map[string]any{"external_auth_provider_id": external, "updated_at": time.Now()}).Error
	})
	return c, err
}

type registerClientRequest struct {
	ProviderPlatformID uint `json:"provider_platform_id"`
	AutoRegister       bool `json:"auto_register"`
}

func (s *server) requireOIDC() error {
	if !s.OIDC.complete() {
		return fail("Sign-in registration isn't configured on this service.")
	}
	return nil
}

func (s *server) handleRegisterClient(w http.ResponseWriter, r *http.Request) error {
	if err := s.requireOIDC(); err != nil {
		return err
	}
	var in registerClientRequest
	if !decode(w, r, 4*1024, &in) || in.ProviderPlatformID == 0 {
		return fail("Choose a platform")
	}
	p, found, err := s.anyPlatform(r.Context(), in.ProviderPlatformID)
	if err != nil {
		return err
	}
	if !found {
		return fail("Platform not found")
	}
	if p.Type == providerplatforms.Kolibri {
		return deploymentManaged()
	}
	list := []platform{p}
	if err := withOidcIDs(s.DB.WithContext(r.Context()), list); err != nil {
		return err
	}
	if list[0].OidcID != 0 || p.ExternalAuthProviderID != "" {
		return fail("Client already registered")
	}
	c, err := s.newClient(r.Context(), p, in.AutoRegister, callerClaims(r).UserID)
	if err != nil {
		return err
	}
	writeData(w, http.StatusCreated, s.clientToResponse(c))
	return nil
}

// clientByPath returns the oidc_clients row named by the {id} path value.
func (s *server) clientByPath(r *http.Request) (oidcClient, error) {
	id, ok := pathID(r, "id")
	if !ok {
		return oidcClient{}, fail("Invalid client")
	}
	var c oidcClient
	err := s.DB.WithContext(r.Context()).Where("id = ?", id).Take(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return oidcClient{}, fail("Client not found")
	}
	return c, err
}

func (s *server) handleRecreateClient(w http.ResponseWriter, r *http.Request) error {
	if err := s.requireOIDC(); err != nil {
		return err
	}
	existing, err := s.clientByPath(r)
	if err != nil {
		return err
	}
	p, found, err := s.anyPlatform(r.Context(), existing.ProviderPlatformID)
	if err != nil {
		return err
	}
	if !found {
		return fail("Platform not found")
	}
	if p.Type == providerplatforms.Kolibri {
		return deploymentManaged()
	}
	s.deleteHydraClient(r.Context(), existing.ClientID)
	err = s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(&oidcClient{}, existing.ID).Error; err != nil {
			return err
		}
		return tx.Model(&platform{}).Where("id = ?", p.ID).Updates(map[string]any{"external_auth_provider_id": "", "updated_at": time.Now()}).Error
	})
	if err != nil {
		return err
	}
	c, err := s.newClient(r.Context(), p, true, callerClaims(r).UserID)
	if err != nil {
		return err
	}
	writeData(w, http.StatusCreated, s.clientToResponse(c))
	return nil
}

func (s *server) handleClients(w http.ResponseWriter, r *http.Request) error {
	var clients []oidcClient
	if err := s.DB.WithContext(r.Context()).Order("id").Find(&clients).Error; err != nil {
		return err
	}
	writeData(w, http.StatusOK, clients)
	return nil
}

func (s *server) handleClient(w http.ResponseWriter, r *http.Request) error {
	c, err := s.clientByPath(r)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, s.clientToResponse(c))
	return nil
}

// hydraClientRedirects returns the callbacks Hydra has registered for client
// id. found is false when Hydra has no such client.
func (s *server) hydraClientRedirects(ctx context.Context, id string) ([]string, bool, error) {
	resp, err := s.hydraRequest(ctx, "GET", "/admin/clients/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("hydra returned %s", resp.Status)
	}
	var c struct {
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&c); err != nil {
		return nil, false, fmt.Errorf("read hydra client: %w", err)
	}
	return c.RedirectURIs, true, nil
}
