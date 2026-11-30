package httpapi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"unlocked-platform-provider/internal/providers"
)

// sign builds a bearer token for an assertion.
func sign(priv ed25519.PrivateKey, a Assertion) string {
	raw, _ := json.Marshal(a)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, raw))
}

// operationAssertion binds an operation request to its method, path and body.
func operationAssertion(path string, op providers.Operation, body []byte, requestID string) Assertion {
	sum := sha256.Sum256(body)
	now := time.Now().Unix()
	return Assertion{Issuer: "test", Audience: Audience, ActorID: 1, FacilityID: 1, Operation: string(op), IssuedAt: now, ExpiresAt: now + 30, Method: "POST", Path: path, BodySHA256: hex.EncodeToString(sum[:]), RequestID: requestID}
}

func TestDiscoveryAuthentication(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	h := New(pub, "deployment-one")
	now := time.Now().Unix()
	valid := Assertion{Issuer: "deployment-one", Audience: Audience, ActorID: 1, Operation: discoveryOperation, IssuedAt: now, ExpiresAt: now + 30}
	for _, name := range []string{"valid", "missing", "expired", "wrong issuer", "wrong audience", "wrong operation", "no actor", "tampered", "future", "long lifetime"} {
		t.Run(name, func(t *testing.T) {
			a := valid
			switch name {
			case "expired":
				a.ExpiresAt = now - 1
			case "wrong issuer":
				a.Issuer = "another-deployment"
			case "wrong audience":
				a.Audience = "another-service"
			case "wrong operation":
				a.Operation = string(providers.OpListCourses)
			case "no actor":
				a.ActorID = 0
			case "future":
				a.IssuedAt = now + 20
				a.ExpiresAt = now + 40
			case "long lifetime":
				a.ExpiresAt = now + 120
			}
			token := sign(priv, a)
			if name == "tampered" {
				parts := strings.Split(token, ".")
				raw, _ := base64.RawURLEncoding.DecodeString(parts[0])
				token = base64.RawURLEncoding.EncodeToString(append(raw, ' ')) + "." + parts[1]
			}
			req := httptest.NewRequest("GET", "/v1/providers", nil)
			if name != "missing" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			want := 401
			if name == "valid" {
				want = 200
			}
			if w.Code != want {
				t.Fatalf("%d: %s", w.Code, w.Body.String())
			}
			if name == "valid" && !strings.Contains(w.Body.String(), `"data":[{"id":"canvas","name":"Canvas","status":"available","operations":["CheckConfiguration","CreateStudent","ListCourses","ListEnrollments","CreateEnrollment","ChangeEnrollmentState","LaunchStudent","ReadProgress","ApplyRestrictions"]},{"id":"essential_ed","name":"Essential Education","status":"available","operations":["CheckConfiguration","ListStudents","ListCourses","ListEnrollments","ChangeEnrollmentState"]},{"id":"kolibri","name":"Kolibri","status":"available","operations":["CheckConfiguration","ListStudents","CreateStudent","ListCourses","ListEnrollments","CreateEnrollment","ChangeEnrollmentState","LaunchStudent","ApplyRestrictions"]}]`) {
				t.Fatal("discovery must list exactly the registered providers:", w.Body.String())
			}
		})
	}
}

func TestDiscoveryListsRegisteredOperations(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	registry, _ := providers.NewRegistry(providers.Registration{Descriptor: providers.Descriptor{ID: "fake_lms", Name: "Fake", Status: providers.StatusAvailable, Operations: []providers.Operation{providers.OpListCourses}}})
	now := time.Now().Unix()
	req := httptest.NewRequest("GET", "/v1/providers", nil)
	req.Header.Set("Authorization", "Bearer "+sign(priv, Assertion{Issuer: "test", Audience: Audience, ActorID: 1, Operation: discoveryOperation, IssuedAt: now, ExpiresAt: now + 30}))
	w := httptest.NewRecorder()
	NewWithOptions(pub, "test", Options{Registry: registry}).ServeHTTP(w, req)
	var got struct {
		Data    []providers.Descriptor `json:"data"`
		Service string                 `json:"service"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Service != Audience || len(got.Data) != 1 || got.Data[0].Operations[0] != providers.OpListCourses {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestUnconfiguredServiceRejectsRequests(t *testing.T) {
	w := httptest.NewRecorder()
	New(nil, "").ServeHTTP(w, httptest.NewRequest("GET", "/v1/providers", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	w = httptest.NewRecorder()
	r := httptest.NewRequest("POST", "https://service/v1/courses/query", bytes.NewReader([]byte(`{}`)))
	r.Header.Set("Content-Type", "application/json")
	New(nil, "").ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestHealthCheckIsPublicAndRevealsNothing(t *testing.T) {
	w := httptest.NewRecorder()
	New(nil, "").ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"ok"}` {
		t.Fatal(w.Code, w.Body.String())
	}
}
