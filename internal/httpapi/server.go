package httpapi

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"unlocked-platform-provider/internal/providers"
)

// Audience is the service name that callers sign requests for.
const Audience = "unlocked-platform-provider"

// discoveryOperation is the signed operation name for provider discovery.
const discoveryOperation = "ListProviders"

// Assertion is the signed request claim set. It is versioned with /v1 and is
// not a JWT: Authorization is "Bearer base64url(json) . base64url(signature)".
type Assertion struct {
	RequestID  string `json:"request_id,omitempty"`
	Method     string `json:"method,omitempty"`
	Path       string `json:"path,omitempty"`
	BodySHA256 string `json:"body_sha256,omitempty"`
	Issuer     string `json:"iss"`
	Audience   string `json:"aud"`
	ActorID    uint   `json:"actor_id"`
	FacilityID uint   `json:"facility_id"`
	Operation  string `json:"operation"`
	IssuedAt   int64  `json:"iat"`
	ExpiresAt  int64  `json:"exp"`
}

// verify checks signature, issuer, audience, actor, operation and lifetime.
// When body is non-nil it also binds method, path and body digest.
func verify(r *http.Request, key ed25519.PublicKey, issuer string, now time.Time, operation string, body []byte) (Assertion, bool) {
	var a Assertion
	if len(key) != ed25519.PublicKeySize || issuer == "" {
		return a, false
	}
	header := r.Header.Get("Authorization")
	if len(header) > 4096 || !strings.HasPrefix(header, "Bearer ") {
		return a, false
	}
	parts := strings.Split(strings.TrimPrefix(header, "Bearer "), ".")
	if len(parts) != 2 {
		return a, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return a, false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !ed25519.Verify(key, payload, signature) {
		return a, false
	}
	if json.Unmarshal(payload, &a) != nil {
		return a, false
	}
	if body != nil {
		digest := sha256.Sum256(body)
		if a.Method != r.Method || a.Path != r.URL.Path || a.BodySHA256 != hex.EncodeToString(digest[:]) {
			return a, false
		}
	}
	ok := a.Issuer == issuer && a.Audience == Audience && a.ActorID > 0 &&
		a.Operation == operation && a.IssuedAt <= now.Unix()+5 &&
		a.IssuedAt >= now.Unix()-60 && a.ExpiresAt > now.Unix() &&
		a.ExpiresAt > a.IssuedAt && a.ExpiresAt-a.IssuedAt <= 60
	return a, ok
}

type Options struct {
	// AllowedOrigins lists the exact provider base URLs this service may contact.
	AllowedOrigins []string
	// Transport carries all provider HTTP traffic. Nil uses the default.
	Transport http.RoundTripper
	// Registry overrides the default provider registry.
	Registry *providers.Registry
}

func New(key ed25519.PublicKey, issuer string) http.Handler {
	return NewWithOptions(key, issuer, Options{})
}

func NewWithOptions(key ed25519.PublicKey, issuer string, options Options) http.Handler {
	if options.Registry == nil {
		options.Registry = DefaultRegistry()
	}
	mux := http.NewServeMux()
	// Liveness only: unauthenticated, reveals no configuration or provider data.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /v1/providers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if _, ok := verify(r, key, issuer, time.Now(), discoveryOperation, nil); !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Service authentication required")
			return
		}
		writeData(w, options.Registry.Descriptors())
	})
	replay := newReplayGuard(10000)
	for _, route := range routes {
		mux.HandleFunc("POST "+route.path, operationHandler(key, issuer, options, replay, route))
	}
	return mux
}

func writeData(w http.ResponseWriter, data any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "service": Audience, "api_version": "v1"})
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}
