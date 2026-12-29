// Package handlers serves /api/platform-provider/*, the platform workflow
// ported from core's old platform handlers. Core checks the session, CSRF and
// the Learning Platforms feature, then forwards with the service token and the
// caller's identity claims; this package trusts nothing else and makes its own
// role decisions from those claims. Platform records, sign-on clients and
// account links are Provider Platforms' tables, which this service owns;
// residents and facilities are read from core's tables.
package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// Service is the name reported to callers.
const Service = "unlocked-platform-provider"

// Store reports the health of the service's database.
type Store interface {
	SchemaVersion(context.Context) (int64, error)
}

type Config struct {
	Token    string
	Store    Store
	Registry *providers.Registry
	// DB runs as the provider role. Nil serves only /status.
	DB *gorm.DB
	// Locks is a pool of its own, from database.OpenLocks, for the
	// session-level locks held across platform calls.
	Locks *sql.DB
	// AppKey is Provider Platforms' APP_KEY, so access keys it stored keep
	// decrypting.
	AppKey string
	// AppURL is UnlockEd's public address (APP_URL), which names the SAML
	// identity provider and its sign-in address.
	AppURL string
	// SAML, when empty, refuses SAML sign-in only.
	SAML SAMLConfig
	// AllowedOrigins lists the exact provider base URLs connectors may
	// contact.
	AllowedOrigins []string
	Transport      http.RoundTripper
	// WithdrawnRecheck is how long the worker leaves a withdrawn course
	// before checking it again for enrollments made at the platform.
	// Zero means DefaultWithdrawnRecheck.
	WithdrawnRecheck time.Duration
}

// DefaultWithdrawnRecheck is Config.WithdrawnRecheck when unset.
const DefaultWithdrawnRecheck = 15 * time.Minute

type claimsKey struct{}

type server struct {
	Config
	store *database.DB
}

func newServer(cfg Config) *server {
	return &server{Config: cfg, store: database.NewDB(cfg.DB, cfg.Locks)}
}

// Handler returns the routes wrapped in the service-token and identity checks.
// A missing token rejects every request.
func Handler(cfg Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/platform-provider/status", status(cfg))
	if cfg.DB != nil {
		s := newServer(cfg)
		s.routes(mux)
	}
	return identity.RequireServiceToken(cfg.Token, withClaims(mux))
}

// withClaims requires the identity header core sets after its session check.
func withClaims(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ok := identity.ClaimsFromRequest(r)
		if !ok || claims.UserID == 0 {
			writeError(w, http.StatusUnauthorized, "missing caller identity")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), claimsKey{}, claims)))
	})
}

func callerClaims(r *http.Request) *identity.Claims {
	c, _ := r.Context().Value(claimsKey{}).(*identity.Claims)
	return c
}

// status is open to any signed-in user with Learning Platforms access; it
// reveals no credentials or records.
func status(cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		version, err := cfg.Store.SchemaVersion(ctx)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		writeData(w, http.StatusOK, map[string]any{
			"status":         "connected",
			"service":        Service,
			"schema_version": version,
			"providers":      cfg.Registry.Descriptors(),
			"caller_role":    callerClaims(r).Role,
		})
	}
}

// access levels match core's adminFeatureRoute, systemAdminFeatureRoute and
// featureRoute for the routes ported from core.
type access int

const (
	anyUser access = iota
	admin
	systemAdmin
)

type handlerFunc func(http.ResponseWriter, *http.Request) error

func (s *server) handle(mux *http.ServeMux, pattern string, level access, h handlerFunc) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		c := callerClaims(r)
		switch level {
		case admin:
			if !c.IsAdmin() {
				writeError(w, http.StatusForbidden, "Administrator access required")
				return
			}
		case systemAdmin:
			if c.Role != users.SystemAdmin {
				writeError(w, http.StatusForbidden, "System administrator access required")
				return
			}
		}
		if err := h(w, r); err != nil {
			s.writeFailure(w, r, err)
		}
	})
}

// route is one of the service's routes and who may call it.
type route struct {
	pattern string
	level   access
	h       handlerFunc
}

// routeTable is the ported route table under /api/platform-provider,
// with the same access level for each. Core's own gate for these is
// unlocked-contracts' platformprovider.Routes.
func (s *server) routeTable() []route {
	return []route{
		{"GET /api/platform-provider/platforms", systemAdmin, s.handlePlatforms},
		{"GET /api/platform-provider/platforms/{id}", systemAdmin, s.handlePlatform},
		{"POST /api/platform-provider/platforms", systemAdmin, s.handlePlatformCreate},
		{"POST /api/platform-provider/platforms/accounts", systemAdmin, s.handlePlatformAccounts},
		{"PATCH /api/platform-provider/platforms/{id}", systemAdmin, s.handlePlatformUpdate},
		{"DELETE /api/platform-provider/platforms/{id}", systemAdmin, s.handlePlatformDelete},
		{"GET /api/platform-provider/subscriptions", systemAdmin, s.handleSubscriptions},
		{"POST /api/platform-provider/subscriptions/test", systemAdmin, s.handleSetupCheck},
		{"GET /api/platform-provider/providers/{id}/checks", systemAdmin, s.handlePlatformCheck},
		{"POST /api/platform-provider/providers/{id}/checks", systemAdmin, s.handlePlatformCheckRun},
		{"PUT /api/platform-provider/subscriptions", systemAdmin, s.handleSubscriptionSave},
		{"GET /api/platform-provider/allocations", systemAdmin, s.handleAllocations},
		{"PUT /api/platform-provider/allocations", systemAdmin, s.handleAllocationSave},
		{"GET /api/platform-provider/allocations/{allocation}/resident-policy", systemAdmin, s.handleResidentPolicyGet},
		{"PUT /api/platform-provider/allocations/{allocation}/resident-policy", systemAdmin, s.handleResidentPolicyApply},
		{"GET /api/platform-provider/launch-configs", systemAdmin, s.handleLaunchConfigs},
		{"PUT /api/platform-provider/launch-configs", systemAdmin, s.handleLaunchConfigSave},
		{"POST /api/platform-provider/providers/{id}/courses", admin, s.handleProviderCourses},
		{"POST /api/platform-provider/providers/{id}/org-units", systemAdmin, s.handleOrgUnits},
		{"GET /api/platform-provider/providers/{id}/facility-org-units", systemAdmin, s.handleFacilityOrgUnits},
		{"PUT /api/platform-provider/providers/{id}/facility-org-units", systemAdmin, s.handleFacilityOrgUnitSave},
		{"GET /api/platform-provider/saml/metadata", systemAdmin, s.handleSAMLMetadata},
		{"GET /api/platform-provider/saml/sso", anyUser, s.handleSAMLSignIn},
		{"GET /api/platform-provider/providers/{id}/saml", systemAdmin, s.handleSAMLServiceProvider},
		{"PUT /api/platform-provider/providers/{id}/saml", systemAdmin, s.handleSAMLServiceProviderSave},
		{"POST /api/platform-provider/providers/{id}/saml/register", systemAdmin, s.handleSAMLRegister},
		{"GET /api/platform-provider/providers/{id}/access", admin, s.handleAccess},
		{"PATCH /api/platform-provider/providers/{id}/courses/{course}/approval", admin, s.handleDecision},
		{"POST /api/platform-provider/providers/{id}/access/review", admin, s.handleReview},
		{"POST /api/platform-provider/providers/{id}/access/enable", admin, s.handleEnable},
		{"PUT /api/platform-provider/providers/{id}/accounts/{account}/link", admin, s.handleLinkAccount},
		{"PUT /api/platform-provider/providers/{id}/accounts/{account}/not-resident", admin, s.handleMarkNotResident},
		{"DELETE /api/platform-provider/providers/{id}/accounts/{account}/not-resident", admin, s.handleUnmarkNotResident},
		{"POST /api/platform-provider/providers/{id}/courses/{course}/resume/{user}", admin, s.handleResume},
		{"POST /api/platform-provider/providers/{id}/operations/{operation}/retry", admin, s.handleRetry},
		{"POST /api/platform-provider/providers/{id}/operations/{operation}/dismiss", admin, s.handleDismiss},
		{"GET /api/platform-provider/institution", admin, s.handleInstitution},
		{"POST /api/platform-provider/providers/{id}/enroll", admin, s.handleResidentEnroll},
		{"POST /api/platform-provider/providers/{id}/residents/{user}/end-access", admin, s.handleEndAccess},
		{"GET /api/platform-provider/my-learning", anyUser, s.handleMyLearning},
		{"GET /api/platform-provider/providers/{id}/courses/{course}/launch", anyUser, s.pageErrors(s.handleLaunch)},
		{"GET /api/platform-provider/providers/{id}/courses/{course}/progress", anyUser, s.handleCourseProgress},
	}
}

func (s *server) routes(mux *http.ServeMux) {
	for _, rt := range s.routeTable() {
		s.handle(mux, rt.pattern, rt.level, rt.h)
	}
}

// userError is a message written for the person using the page. Only these
// reach the response as a 400; every other error is logged and answered
// generically, so database and provider detail never leaks.
type userError string

func (e userError) Error() string { return string(e) }

func fail(msg string) error { return userError(msg) }

// missing is a message for a record the request's path names that isn't
// there; it is answered as a 404.
type missing string

func (e missing) Error() string { return string(e) }

// confirmFirst is a warning the person must confirm before the request is
// sent again with their confirmation; it is answered as a 409.
type confirmFirst string

func (e confirmFirst) Error() string { return string(e) }

// pageOr is msg for the page in place of err when err is one for the page,
// and err itself otherwise, so a database error isn't shown as a refusal.
func pageOr(err error, msg string) error {
	if _, _, ok := pageMessage(err); ok {
		return fail(msg)
	}
	return err
}

// pageMessage is err's message for the page and its status, when err is one
// for the page: a userError, a missing record, a platform refusal worded by
// providerMessages, or a DBError for the caller's mistake, such as a row that isn't there,
// worded by dbMessage.
func pageMessage(err error) (string, int, bool) {
	var ue userError
	if errors.As(err, &ue) {
		return string(ue), http.StatusBadRequest, true
	}
	var cf confirmFirst
	if errors.As(err, &cf) {
		return string(cf), http.StatusConflict, true
	}
	var m missing
	if errors.As(err, &m) {
		return string(m), http.StatusNotFound, true
	}
	for refusal, msg := range providerMessages {
		if errors.Is(err, refusal) {
			return msg, http.StatusBadRequest, true
		}
	}
	var de database.DBError
	if errors.As(err, &de) && de.Status < http.StatusInternalServerError {
		return dbMessage(err, de), de.Status, true
	}
	return "", 0, false
}

func (s *server) writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	if msg, code, ok := pageMessage(err); ok {
		writeError(w, code, msg)
		return
	}
	slog.Error("platform provider request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	writeError(w, http.StatusInternalServerError, "The request could not be completed. Try again, and contact support if it continues.")
}

// launchErrorPage is what a resident's Open course window shows when the
// launch can't go ahead, instead of the JSON a page's request gets.
var launchErrorPage = template.Must(template.New("launch-error").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="referrer" content="no-referrer">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>Course unavailable</title>
<style>body{font-family:system-ui,sans-serif;max-width:36rem;margin:4rem auto;padding:0 1rem;line-height:1.5}</style></head>
<body><h1>This course couldn't be opened</h1><p>{{.Message}}</p>
<p><a href="{{.Back}}">Back to My Learning</a></p></body></html>`))

// pageErrors answers h's failures with launchErrorPage when the browser is
// opening the address as a page, as Open course does; other requests get
// the usual JSON.
func (s *server) pageErrors(h func(http.ResponseWriter, *http.Request) error) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		err := h(w, r)
		if err == nil || !strings.Contains(r.Header.Get("Accept"), "text/html") {
			return err
		}
		message, code, ok := pageMessage(err)
		if !ok {
			slog.Error("platform provider request failed", "method", r.Method, "path", r.URL.Path, "error", err)
			code, message = http.StatusInternalServerError, "Something went wrong opening this course. Try again, and contact support if it continues."
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = launchErrorPage.Execute(w, map[string]string{"Message": message, "Back": myLearningPath})
		return nil
	}
}

// writeData uses UnlockEd's {message, data} shape so its pages read the
// response unchanged.
func writeData(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": "", "data": data})
}

func writeError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": message, "data": nil})
}

// writeFieldErrors refuses a form with an error for each field that needs
// correcting, keyed by the field's JSON name.
func writeFieldErrors(w http.ResponseWriter, fields map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": "Correct the highlighted fields.", "data": map[string]any{"field_errors": fields}})
}

func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v) == nil
}
