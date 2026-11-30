package httpapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"unlocked-platform-provider/internal/providers"
)

// fakeAdapter is test-only. It implements two operations and records what it
// receives; every other operation falls through to Unimplemented.
type fakeAdapter struct {
	providers.Unimplemented
	supported   []providers.Operation
	courses     int
	stateWrites int
	lastState   providers.EnrollmentStateRequest
	fail        error
}

func (f *fakeAdapter) Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: "fake_lms", Status: providers.StatusAvailable}
}
func (f *fakeAdapter) SupportedOperations() []providers.Operation { return f.supported }
func (f *fakeAdapter) ListCourses(context.Context, providers.CourseQuery) ([]providers.Course, error) {
	f.courses++
	if f.fail != nil {
		return nil, f.fail
	}
	return []providers.Course{{ID: "course:math", Name: "Math"}}, nil
}
func (f *fakeAdapter) ChangeEnrollmentState(_ context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	f.stateWrites++
	f.lastState = r
	return providers.Enrollment{ID: r.EnrollmentID, StudentID: r.StudentID, CourseID: r.CourseID, State: r.State}, nil
}

type harness struct {
	t       *testing.T
	priv    ed25519.PrivateKey
	h       http.Handler
	adapter *fakeAdapter
	conn    providers.Connection
}

func newHarness(t *testing.T, origins ...string) *harness {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	hs := &harness{t: t, priv: priv, adapter: &fakeAdapter{Unimplemented: providers.Unimplemented{ProviderID: "fake_lms"}, supported: []providers.Operation{providers.OpListCourses, providers.OpChangeEnrollmentState}}}
	registry, err := providers.NewRegistry(providers.Registration{
		Descriptor: providers.Descriptor{ID: "fake_lms", Status: providers.StatusAvailable},
		Aliases:    []string{"fake_alias"},
		Open: func(c providers.Connection, _ http.RoundTripper) (providers.Connector, error) {
			hs.conn = c
			return hs.adapter, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if origins == nil {
		origins = []string{"https://lms.example"}
	}
	hs.h = NewWithOptions(pub, "test", Options{Registry: registry, AllowedOrigins: origins})
	return hs
}

func body(provider string, request any) []byte {
	raw, _ := json.Marshal(map[string]any{"provider_type": provider, "base_url": "https://lms.example", "account_id": "tenant:west", "access_key": "private-provider-key", "request": request})
	return raw
}

// do sends a request signed for (signedPath, op) to path with the given body.
func (hs *harness) do(path string, op providers.Operation, sent []byte, signedBody []byte, requestID, scheme string, withAuth bool) *httptest.ResponseRecorder {
	if signedBody == nil {
		signedBody = sent
	}
	r := httptest.NewRequest("POST", scheme+"://service"+path, bytes.NewReader(sent))
	r.Header.Set("Content-Type", "application/json")
	if withAuth {
		r.Header.Set("Authorization", "Bearer "+sign(hs.priv, operationAssertion(path, op, signedBody, requestID)))
	}
	w := httptest.NewRecorder()
	hs.h.ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), "private-provider-key") {
		hs.t.Fatal("credential leaked in response")
	}
	return w
}

func TestEveryOperationHasExactlyOneRoute(t *testing.T) {
	seen := map[providers.Operation]int{}
	paths := map[string]bool{}
	for _, r := range routes {
		seen[r.op]++
		if paths[r.path] {
			t.Errorf("duplicate path %s", r.path)
		}
		paths[r.path] = true
	}
	for _, op := range providers.Operations() {
		if seen[op] != 1 {
			t.Errorf("%s has %d routes", op, seen[op])
		}
	}
	if len(routes) != len(providers.Operations()) {
		t.Errorf("%d routes for %d operations", len(routes), len(providers.Operations()))
	}
}

func TestOperationRequestBoundary(t *testing.T) {
	good := body("fake_alias", map[string]any{})
	for _, tc := range []struct {
		name   string
		path   string
		op     providers.Operation
		sent   []byte
		signed []byte
		scheme string
		auth   bool
		want   int
		calls  int
	}{
		{"valid", "/v1/courses/query", providers.OpListCourses, good, nil, "https", true, 200, 1},
		{"tampered body", "/v1/courses/query", providers.OpListCourses, append(append([]byte{}, good...), ' '), good, "https", true, 401, 0},
		{"plaintext", "/v1/courses/query", providers.OpListCourses, good, nil, "http", true, 400, 0},
		{"missing auth", "/v1/courses/query", providers.OpListCourses, good, nil, "https", false, 401, 0},
		{"wrong operation", "/v1/courses/query", providers.OpListStudents, good, nil, "https", true, 401, 0},
		{"unknown provider", "/v1/courses/query", providers.OpListCourses, body("unknown", map[string]any{}), nil, "https", true, 422, 0},
		{"unsupported operation", "/v1/grades/query", providers.OpReadGrades, body("fake_lms", map[string]any{"student_id": "s1"}), nil, "https", true, 422, 0},
		{"unknown request field", "/v1/courses/query", providers.OpListCourses, body("fake_lms", map[string]any{"role_id": "5"}), nil, "https", true, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs := newHarness(t)
			w := hs.do(tc.path, tc.op, tc.sent, tc.signed, "", tc.scheme, tc.auth)
			if w.Code != tc.want {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			if hs.adapter.courses != tc.calls {
				t.Fatalf("provider called %d times", hs.adapter.courses)
			}
			if tc.want == 200 {
				if !strings.Contains(w.Body.String(), `"course:math"`) || !strings.Contains(w.Body.String(), `"service":"unlocked-platform-provider"`) {
					t.Fatal(w.Body.String())
				}
				if hs.conn != (providers.Connection{BaseURL: "https://lms.example", AccountID: "tenant:west", AccessKey: "private-provider-key"}) {
					t.Fatalf("connection not passed intact: %+v", hs.conn)
				}
			}
		})
	}
}

func TestOriginMustBeAllowListed(t *testing.T) {
	hs := newHarness(t, "https://other.example")
	if w := hs.do("/v1/courses/query", providers.OpListCourses, body("fake_lms", nil), nil, "", "https", true); w.Code != 403 || hs.adapter.courses != 0 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestProviderErrorsAreNotEchoed(t *testing.T) {
	hs := newHarness(t)
	hs.adapter.fail = errors.New("upstream said private-provider-key is invalid")
	w := hs.do("/v1/courses/query", providers.OpListCourses, body("fake_lms", nil), nil, "", "https", true)
	if w.Code != 502 || strings.Contains(w.Body.String(), "upstream") {
		t.Fatal(w.Code, w.Body.String())
	}
	hs.adapter.fail = providers.Unimplemented{ProviderID: "fake_lms"}.UnimplementedError(providers.OpListCourses)
	if w := hs.do("/v1/courses/query", providers.OpListCourses, body("fake_lms", nil), nil, "", "https", true); w.Code != 422 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestMutationsRequireSingleUseRequestIDs(t *testing.T) {
	hs := newHarness(t)
	request := map[string]any{"student_id": "s1", "course_id": "c1", "enrollment_id": "e1", "state": "inactive", "options": map[string]string{"vendor_setting": "x"}}
	b := body("fake_lms", request)
	path, op := "/v1/enrollments/state", providers.OpChangeEnrollmentState
	if w := hs.do(path, op, b, nil, "", "https", true); w.Code != 401 {
		t.Fatal("mutation accepted without request ID:", w.Code)
	}
	if w := hs.do(path, op, b, nil, "request-1", "https", true); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := hs.do(path, op, b, nil, "request-1", "https", true); w.Code != 409 {
		t.Fatal("replay accepted:", w.Code)
	}
	if hs.adapter.stateWrites != 1 {
		t.Fatal("writes:", hs.adapter.stateWrites)
	}
	want := providers.EnrollmentStateRequest{StudentID: "s1", CourseID: "c1", EnrollmentID: "e1", State: "inactive", Options: providers.ProviderOptions{"vendor_setting": "x"}}
	if hs.adapter.lastState.StudentID != want.StudentID || hs.adapter.lastState.EnrollmentID != want.EnrollmentID || hs.adapter.lastState.State != want.State || hs.adapter.lastState.Options["vendor_setting"] != "x" {
		t.Fatalf("typed request not passed intact: %+v", hs.adapter.lastState)
	}
}

func TestBaseServiceRejectsEveryProviderOperation(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	h := New(pub, "test")
	for _, rt := range routes {
		b := body("anything", nil)
		r := httptest.NewRequest("POST", "https://service"+rt.path, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+sign(priv, operationAssertion(rt.path, rt.op, b, "id-"+string(rt.op))))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Errorf("%s: %d", rt.path, w.Code)
		}
	}
}
