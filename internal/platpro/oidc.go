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
	"gorm.io/gorm/clause"
)

// OIDCConfig is what sign-on registration needs, from the environment
// Provider Platforms used: APP_URL, HYDRA_ADMIN_URL, HYDRA_PUBLIC_URL and
// ORY_TOKEN, plus CANVAS_DEV_URL.
type OIDCConfig struct {
	AppURL         string
	HydraAdminURL  string
	HydraPublicURL string
	OryToken       string
	// CanvasDevURL (CANVAS_DEV_URL) is, in development only, where Canvas's
	// servers reach UnlockEd's sign-on, because there APP_URL is the
	// browser's 127.0.0.1, which Canvas's container can't reach.
	CanvasDevURL string
}

// errKolibriSignIn refuses OpenID Connect sign-on for Kolibri: a standard
// Kolibri has none, so residents are signed in with a one-time password at
// launch (passwordsignin.go).
var errKolibriSignIn = fail("Kolibri doesn't use OpenID Connect sign-on: UnlockEd signs residents in when they open a class.")

func (c OIDCConfig) canvasSignOnBase() string {
	if c.CanvasDevURL != "" {
		return strings.TrimRight(c.CanvasDevURL, "/")
	}
	return strings.TrimRight(c.AppURL, "/")
}

func (c OIDCConfig) complete() bool {
	return c.AppURL != "" && c.HydraAdminURL != "" && c.OryToken != ""
}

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

// redirectURIs uses the saved browser address when there is one, since Canvas
// builds its callback from the address the browser reached it at. Only one:
// Hydra refuses a pairwise client whose callbacks span hosts without a
// sector_identifier_uri.
func redirectURIs(p platform, browserOrigin string) []string {
	switch p.Type {
	case providerplatforms.CanvasOSS, providerplatforms.CanvasCloud:
		origin := strings.TrimRight(p.BaseURL, "/")
		if browserOrigin != "" {
			origin = strings.TrimRight(browserOrigin, "/")
		}
		return []string{origin + "/login/oauth2/callback"}
	}
	return []string{}
}

// outsideCallTimeout bounds each call registration makes to Hydra or Canvas.
// Registration makes at most two (create, Canvas), so it answers well within
// Platform Setup's 30-second request limit.
const outsideCallTimeout = 8 * time.Second

func (s *server) hydraClient() *http.Client {
	return &http.Client{Timeout: outsideCallTimeout}
}

// corsOrigins are the origins Hydra accepts for p's client: only addresses
// the deployment set, never a fixed local one.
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
	}
	return body
}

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

func (s *server) createHydraClient(ctx context.Context, p platform) (oidcClient, error) {
	if p.Type == providerplatforms.Kolibri {
		return oidcClient{}, errKolibriSignIn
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

// syncRedirectURIs updates the platform's Hydra clients to its current
// addresses, so changing the browser address needs no re-registration (which
// would leave the old Canvas authentication provider behind), and clients
// registered with Provider Platforms' fixed local origin lose it.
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

// registerCanvasLogin creates the Canvas authentication provider that sends
// residents to UnlockEd to sign in, and returns its Canvas ID.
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

// canvasLoginEndpoints sends the browser to APP_URL and Canvas's own server
// calls to APP_URL, or CANVAS_DEV_URL in development. The issuer is read from
// Hydra's discovery document so it always matches the iss Hydra signs.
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

func canvasAuthProviderURL(p platform) string {
	return strings.TrimRight(p.BaseURL, "/") + "/api/v1/accounts/" + p.AccountID + "/authentication_providers/" + p.ExternalAuthProviderID
}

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

var reconcileRetry = time.Minute

// ReconcileSignOn brings every registered platform's Hydra callbacks and
// Canvas sign-on settings up to date when the service starts, so a fix or a
// configuration change needs no re-registering. Hydra or an LMS may still be
// starting (canvas-local takes minutes to boot), so a failed pass is retried
// every reconcileRetry until one succeeds or ctx ends.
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

func (s *server) reconcileOnce(ctx context.Context) bool {
	list, err := s.loadPlatforms(s.DB.WithContext(ctx))
	if err != nil {
		slog.Warn("sign-on reconcile: read platforms", "error", err)
		return false
	}
	ok := true
	for _, p := range list {
		if p.Type == providerplatforms.Kolibri {
			// Kolibri has no OpenID Connect sign-on (errKolibriSignIn).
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

// errCanvasLoginNotRegistered is the answer when UnlockEd's client is saved
// but Canvas refused its authentication provider; registering again retries
// only the Canvas step.
var errCanvasLoginNotRegistered = fail("UnlockEd's sign-in client is saved, but Canvas didn't accept UnlockEd as a sign-in provider. Check that the platform's access token can manage authentication providers and that its address is allowed, then register resident sign-in again.")

// newClient registers p with Hydra, records the client, and with autoRegister
// stores the Canvas authentication provider's ID. As in Provider Platforms, a
// failed Canvas registration still keeps the client, and the caller is told:
// registering again finishes only the Canvas step (finishCanvasLogin).
func (s *server) newClient(ctx context.Context, p platform, autoRegister bool, actor uint) (oidcClient, error) {
	c, err := s.createHydraClient(ctx, p)
	if err != nil {
		slog.Warn("sign-on client registration failed", "platform", p.ID, "error", err)
		return oidcClient{}, fail("UnlockEd's sign-in server could not register this platform. Try again, and contact support if it continues.")
	}
	external := ""
	var canvasErr error
	if autoRegister && isCanvas(p.Type) {
		if external, canvasErr = s.registerCanvasLogin(ctx, p, c); canvasErr != nil {
			slog.Warn("Canvas authentication provider registration failed", "platform", p.ID, "error", canvasErr)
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
	if err == nil && canvasErr != nil {
		return c, errCanvasLoginNotRegistered
	}
	return c, err
}

// finishCanvasLogin registers Canvas's authentication provider for p's saved
// client, for a registration whose Canvas step failed. It holds p's row
// while it does, so two at once can't both add a provider to Canvas.
func (s *server) finishCanvasLogin(ctx context.Context, p platform, oidcID uint) (oidcClient, error) {
	var c oidcClient
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current platform
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", p.ID).Take(&current).Error; err != nil {
			return err
		}
		if current.ExternalAuthProviderID != "" {
			return fail("Client already registered")
		}
		if err := tx.Where("id = ?", oidcID).Take(&c).Error; err != nil {
			return err
		}
		external, err := s.registerCanvasLogin(ctx, p, c)
		if err != nil {
			slog.Warn("Canvas authentication provider registration failed", "platform", p.ID, "error", err)
			return errCanvasLoginNotRegistered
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
		return errKolibriSignIn
	}
	list := []platform{p}
	if err := withOidcIDs(s.DB.WithContext(r.Context()), list); err != nil {
		return err
	}
	if list[0].OidcID != 0 && p.ExternalAuthProviderID == "" && in.AutoRegister && isCanvas(p.Type) {
		c, err := s.finishCanvasLogin(r.Context(), p, list[0].OidcID)
		if err != nil {
			return err
		}
		writeData(w, http.StatusOK, s.clientToResponse(c))
		return nil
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

func (s *server) handleClients(w http.ResponseWriter, r *http.Request) error {
	var clients []oidcClient
	if err := s.DB.WithContext(r.Context()).Order("id").Find(&clients).Error; err != nil {
		return err
	}
	// The list leaves out secrets; one client's own read has its secret,
	// which Canvas setup shows.
	for i := range clients {
		clients[i].ClientSecret = ""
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
