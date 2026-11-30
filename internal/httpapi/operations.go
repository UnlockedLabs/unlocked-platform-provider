package httpapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"unlocked-platform-provider/internal/providers"
)

// errInvalidRequest marks a request body that does not match the operation.
var errInvalidRequest = errors.New("invalid operation request")

// caller decodes an operation's typed request and invokes it on a connector.
type caller func(context.Context, providers.Connector, json.RawMessage) (any, error)

// call adapts a Connector method expression to a caller. Unknown request fields
// are rejected so misspelled options cannot be silently dropped.
func call[Req, Res any](method func(providers.Connector, context.Context, Req) (Res, error)) caller {
	return func(ctx context.Context, c providers.Connector, raw json.RawMessage) (any, error) {
		var req Req
		if len(raw) > 0 && string(raw) != "null" {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if dec.Decode(&req) != nil || dec.More() {
				return nil, errInvalidRequest
			}
		}
		return method(c, ctx, req)
	}
}

type route struct {
	path string
	op   providers.Operation
	call caller
}

// routes maps every Connector operation to one v1 endpoint.
var routes = []route{
	{"/v1/setup/check", providers.OpCheckConfiguration, call(providers.Connector.CheckConfiguration)},
	{"/v1/students/query", providers.OpListStudents, call(providers.Connector.ListStudents)},
	{"/v1/students/create", providers.OpCreateStudent, call(providers.Connector.CreateStudent)},
	{"/v1/students/deactivate", providers.OpDeactivateStudent, call(providers.Connector.DeactivateStudent)},
	{"/v1/courses/query", providers.OpListCourses, call(providers.Connector.ListCourses)},
	{"/v1/enrollments/query", providers.OpListEnrollments, call(providers.Connector.ListEnrollments)},
	{"/v1/enrollments/create", providers.OpCreateEnrollment, call(providers.Connector.CreateEnrollment)},
	{"/v1/enrollments/state", providers.OpChangeEnrollmentState, call(providers.Connector.ChangeEnrollmentState)},
	{"/v1/seats/query", providers.OpListSeats, call(providers.Connector.ListSeats)},
	{"/v1/seats/assign", providers.OpAssignSeat, call(providers.Connector.AssignSeat)},
	{"/v1/seats/release", providers.OpReleaseSeat, call(providers.Connector.ReleaseSeat)},
	{"/v1/launch", providers.OpLaunchStudent, call(providers.Connector.LaunchStudent)},
	{"/v1/progress/query", providers.OpReadProgress, call(providers.Connector.ReadProgress)},
	{"/v1/grades/query", providers.OpReadGrades, call(providers.Connector.ReadGrades)},
	{"/v1/certificates/query", providers.OpListCertificates, call(providers.Connector.ListCertificates)},
	{"/v1/certificates/download", providers.OpDownloadCertificate, call(providers.Connector.DownloadCertificate)},
	{"/v1/restrictions/apply", providers.OpApplyRestrictions, call(providers.Connector.ApplyRestrictions)},
}

// envelope is the body of every operation request. The connection is
// request-scoped and never persisted; Request holds the operation's typed input.
type envelope struct {
	ProviderType string          `json:"provider_type"`
	BaseURL      string          `json:"base_url"`
	AccountID    string          `json:"account_id"`
	AccessKey    string          `json:"access_key"`
	Request      json.RawMessage `json:"request"`
}

// replayGuard remembers single-use request IDs until their assertions expire.
// It is in memory: a restart forgets IDs, which assertion lifetimes bound to 60s.
type replayGuard struct {
	mu    sync.Mutex
	limit int
	seen  map[string]time.Time
}

func newReplayGuard(limit int) *replayGuard {
	return &replayGuard{limit: limit, seen: map[string]time.Time{}}
}

// claim returns 0 when the ID is new, or the HTTP status to refuse with.
func (g *replayGuard) claim(id string, expires time.Time, now time.Time) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	for seen, until := range g.seen {
		if !now.Before(until) {
			delete(g.seen, seen)
		}
	}
	if _, duplicate := g.seen[id]; duplicate {
		return http.StatusConflict
	}
	if len(g.seen) >= g.limit {
		return http.StatusServiceUnavailable
	}
	g.seen[id] = expires
	return 0
}

func operationHandler(key ed25519.PublicKey, issuer string, options Options, replay *replayGuard, rt route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.TLS == nil {
			writeError(w, http.StatusBadRequest, "https_required", "Credential requests require HTTPS")
			return
		}
		kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || kind != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "json_required", "JSON required")
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32768))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "request_limit", "Request exceeds limit")
			return
		}
		now := time.Now()
		assertion, ok := verify(r, key, issuer, now, string(rt.op), raw)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Service authentication required")
			return
		}
		if providers.Mutating(rt.op) {
			if assertion.RequestID == "" || len(assertion.RequestID) > 128 {
				writeError(w, http.StatusUnauthorized, "unauthorized", "Mutations require a single-use request ID")
				return
			}
			switch replay.claim(assertion.RequestID, time.Unix(assertion.ExpiresAt, 0), now) {
			case http.StatusConflict:
				writeError(w, http.StatusConflict, "replayed_request", "Request ID already used")
				return
			case http.StatusServiceUnavailable:
				writeError(w, http.StatusServiceUnavailable, "replay_capacity", "Too many pending requests")
				return
			}
		}
		var input envelope
		if json.Unmarshal(raw, &input) != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "Invalid connection request")
			return
		}
		allowed := false
		for _, origin := range options.AllowedOrigins {
			if strings.TrimRight(input.BaseURL, "/") == strings.TrimRight(origin, "/") {
				allowed = true
				break
			}
		}
		if !allowed {
			writeError(w, http.StatusForbidden, "origin_not_allowed", "Provider origin is not allowed by this service")
			return
		}
		factory, ok := options.Registry.Factory(input.ProviderType)
		if !ok {
			writeError(w, http.StatusUnprocessableEntity, "unsupported_provider", "This provider is not available")
			return
		}
		adapter, err := factory(providers.Connection{BaseURL: input.BaseURL, AccessKey: input.AccessKey, AccountID: input.AccountID}, options.Transport)
		if err != nil || adapter == nil {
			writeError(w, http.StatusBadRequest, "invalid_connection", "Invalid provider connection configuration")
			return
		}
		if !providers.Supports(adapter, rt.op) {
			writeError(w, http.StatusUnprocessableEntity, "unsupported_operation", "This operation is not implemented for this provider")
			return
		}
		result, err := rt.call(r.Context(), adapter, input.Request)
		switch {
		case err == nil:
			writeData(w, result)
		case errors.Is(err, errInvalidRequest):
			writeError(w, http.StatusBadRequest, "invalid_request", "Invalid operation request")
		case errors.Is(err, providers.ErrNotImplemented):
			writeError(w, http.StatusUnprocessableEntity, "unsupported_operation", "This operation is not implemented for this provider")
		default:
			// Provider errors may contain upstream detail; never echo them.
			writeError(w, http.StatusBadGateway, "provider_failed", "The provider request failed. Check the connection and permissions.")
		}
	}
}
