// Package platpro serves /api/platform-provider/*, the routes UnlockEd's pages reach
// through core. Core checks the browser session, CSRF and the Learning
// Platforms feature, then forwards with the shared service token and the
// caller's identity claims. This package trusts nothing else and makes its own
// role decisions from those claims.
//
// The LMS workflow (subscriptions, institution seat allocations, course
// approvals, enrollment, suspension and resume, resident restrictions, launch
// and progress) is ported from UnlockEd core's uncommitted /api/lms
// handlers. Platform records, sign-on clients and resident account links are
// Provider Platforms' tables in the provider schema, which this service now
// owns, alongside the workflow's own records; residents and facilities are
// read from core's tables; LMS calls go through this service's own provider
// connectors.
package platpro

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"

	"unlocked-platform-provider/internal/providers"
)

// Service is the name reported to callers.
const Service = "unlocked-platform-provider"

// Store reports the health of the service's database.
type Store interface {
	// SchemaVersion pings the database and returns the applied migration version.
	SchemaVersion(context.Context) (int64, error)
}

type Config struct {
	Token    string
	Store    Store
	Registry *providers.Registry
	// DB runs as the provider role. Nil serves only /status.
	DB *gorm.DB
	// AppKey encrypts and decrypts platform access keys: Provider Platforms'
	// APP_KEY, so keys it stored keep working.
	AppKey string
	// OIDC is what sign-on registration needs. Incomplete, registration is
	// refused and the rest of the service works.
	OIDC OIDCConfig
	// SAML is the identity provider key for platforms whose students sign
	// in with SAML. Empty, SAML sign-in is refused.
	SAML SAMLConfig
	// AllowedOrigins lists the exact provider base URLs connectors may contact,
	// the same list the /v1 API enforces.
	AllowedOrigins []string
	// Transport carries all provider HTTP traffic. Nil uses the default.
	Transport http.RoundTripper
	// Kolibri is the deployment's own Kolibri, which the service adds to
	// Learning Platforms itself (EnsureKolibri). Empty, there is none.
	Kolibri KolibriDeployment
}

type claimsKey struct{}

// server holds the configuration the workflow handlers share.
type server struct {
	Config
}

// Handler returns the /api/platform-provider/* routes wrapped in the service-token and
// identity checks. A missing token rejects every request.
func Handler(cfg Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/platform-provider/status", status(cfg))
	if cfg.DB != nil {
		s := &server{Config: cfg}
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

// callerClaims returns the claims withClaims stored for this request.
func callerClaims(r *http.Request) *identity.Claims {
	c, _ := r.Context().Value(claimsKey{}).(*identity.Claims)
	return c
}

// status reports whether the service and its database are working and which
// providers are registered. Any signed-in user with Learning Platforms access
// may read it; it reveals no credentials or records.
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

// Access levels, matching core's adminFeatureRoute, systemAdminFeatureRoute
// and featureRoute for the original /api/lms routes. Core has already checked
// the Learning Platforms feature for every /api/platform-provider request.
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

// routes is the original /api/lms route table under /api/platform-provider, with the
// same access level for each.
func (s *server) routes(mux *http.ServeMux) {
	// Platform setup and sign-on registration (central office).
	s.handle(mux, "GET /api/platform-provider/platforms", systemAdmin, s.handlePlatforms)
	s.handle(mux, "GET /api/platform-provider/platforms/{id}", systemAdmin, s.handlePlatform)
	s.handle(mux, "POST /api/platform-provider/platforms", systemAdmin, s.handlePlatformCreate)
	s.handle(mux, "POST /api/platform-provider/platforms/accounts", systemAdmin, s.handlePlatformAccounts)
	s.handle(mux, "PATCH /api/platform-provider/platforms/{id}", systemAdmin, s.handlePlatformUpdate)
	s.handle(mux, "DELETE /api/platform-provider/platforms/{id}", systemAdmin, s.handlePlatformDelete)
	s.handle(mux, "GET /api/platform-provider/oidc/clients", systemAdmin, s.handleClients)
	s.handle(mux, "POST /api/platform-provider/oidc/clients", systemAdmin, s.handleRegisterClient)
	s.handle(mux, "GET /api/platform-provider/oidc/clients/{id}", systemAdmin, s.handleClient)
	s.handle(mux, "POST /api/platform-provider/oidc/clients/{id}/recreate", systemAdmin, s.handleRecreateClient)
	// Subscriptions (central office).
	s.handle(mux, "GET /api/platform-provider/subscriptions", systemAdmin, s.handleSubscriptions)
	s.handle(mux, "POST /api/platform-provider/subscriptions/test", systemAdmin, s.handleSetupCheck)
	s.handle(mux, "PUT /api/platform-provider/subscriptions", systemAdmin, s.handleSubscriptionSave)
	// Institution allocations and their resident restrictions.
	s.handle(mux, "GET /api/platform-provider/allocations", systemAdmin, s.handleAllocations)
	s.handle(mux, "PUT /api/platform-provider/allocations", systemAdmin, s.handleAllocationSave)
	s.handle(mux, "GET /api/platform-provider/allocations/{allocation}/resident-policy", systemAdmin, s.handleResidentPolicyGet)
	s.handle(mux, "PUT /api/platform-provider/allocations/{allocation}/resident-policy", systemAdmin, s.handleResidentPolicyApply)
	// Launch configuration.
	s.handle(mux, "GET /api/platform-provider/launch-configs", systemAdmin, s.handleLaunchConfigs)
	s.handle(mux, "PUT /api/platform-provider/launch-configs", systemAdmin, s.handleLaunchConfigSave)
	// Platform course catalog.
	s.handle(mux, "POST /api/platform-provider/providers/{id}/courses", admin, s.handleProviderCourses)
	// The school or organizational unit each facility's residents belong to.
	s.handle(mux, "POST /api/platform-provider/providers/{id}/org-units", admin, s.handleOrgUnits)
	s.handle(mux, "GET /api/platform-provider/providers/{id}/facility-org-units", admin, s.handleFacilityOrgUnits)
	s.handle(mux, "PUT /api/platform-provider/providers/{id}/facility-org-units", admin, s.handleFacilityOrgUnitSave)
	// UnlockEd as a SAML identity provider: its metadata, and each
	// platform's service provider.
	s.handle(mux, "GET /api/platform-provider/saml/metadata", systemAdmin, s.handleSAMLMetadata)
	s.handle(mux, "GET /api/platform-provider/saml/sso", anyUser, s.handleSAMLSignIn)
	s.handle(mux, "GET /api/platform-provider/providers/{id}/saml", systemAdmin, s.handleSAMLServiceProvider)
	s.handle(mux, "PUT /api/platform-provider/providers/{id}/saml", systemAdmin, s.handleSAMLServiceProviderSave)
	// Course access at an institution.
	s.handle(mux, "GET /api/platform-provider/providers/{id}/access", admin, s.handleAccess)
	s.handle(mux, "PATCH /api/platform-provider/providers/{id}/courses/{course}/approval", admin, s.handleDecision)
	s.handle(mux, "POST /api/platform-provider/providers/{id}/access/review", admin, s.handleReview)
	s.handle(mux, "POST /api/platform-provider/providers/{id}/access/enable", admin, s.handleEnable)
	s.handle(mux, "POST /api/platform-provider/providers/{id}/courses/{course}/resume/{user}", admin, s.handleResume)
	s.handle(mux, "POST /api/platform-provider/providers/{id}/operations/{operation}/retry", admin, s.handleRetry)
	// Institution workflow.
	s.handle(mux, "GET /api/platform-provider/institution", admin, s.handleInstitution)
	s.handle(mux, "POST /api/platform-provider/providers/{id}/enroll", admin, s.handleResidentEnroll)
	s.handle(mux, "POST /api/platform-provider/providers/{id}/residents/{user}/end-access", admin, s.handleEndAccess)
	// Residents.
	s.handle(mux, "GET /api/platform-provider/my-learning", anyUser, s.handleMyLearning)
	s.handle(mux, "GET /api/platform-provider/providers/{id}/courses/{course}/launch", anyUser, s.handleLaunch)
	s.handle(mux, "GET /api/platform-provider/providers/{id}/courses/{course}/progress", anyUser, s.handleCourseProgress)
}

// userError is a message written for the person using the page. Only these
// reach the response as a 400; every other error is logged and answered
// generically, so database and provider detail never leaks.
type userError string

func (e userError) Error() string { return string(e) }

// fail returns a userError.
func fail(msg string) error { return userError(msg) }

func (s *server) writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	var ue userError
	if errors.As(err, &ue) {
		writeError(w, http.StatusBadRequest, string(ue))
		return
	}
	slog.Error("platpro request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	writeError(w, http.StatusInternalServerError, "The request could not be completed. Try again, and contact support if it continues.")
}

// Responses use UnlockEd's {message, data} shape so its pages read them unchanged.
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

// decode reads a JSON body of at most limit bytes.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v) == nil
}
