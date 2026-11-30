package canvas

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"unlocked-platform-provider/internal/providers"
)

func TestOpenValidatesConnection(t *testing.T) {
	for name, conn := range map[string]providers.Connection{
		"plain http":     {BaseURL: "http://canvas.example", AccessKey: "k", AccountID: "1"},
		"path":           {BaseURL: "https://canvas.example/x", AccessKey: "k", AccountID: "1"},
		"no key":         {BaseURL: "https://canvas.example", AccountID: "1"},
		"account not id": {BaseURL: "https://canvas.example", AccessKey: "k", AccountID: "self"},
	} {
		if _, err := Open(conn, nil); err == nil {
			t.Fatal(name, "accepted")
		}
	}
	if _, err := Open(providers.Connection{BaseURL: "https://canvas.example", AccessKey: "k", AccountID: "1"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestAdapterOperationsAndOptions(t *testing.T) {
	calls := 0
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/api/v1/accounts/1/courses":
			_, _ = fmt.Fprint(w, `[{"id":5,"name":"Carpentry","workflow_state":"available"}]`)
		case "/api/v1/courses/5/users/21/progress":
			_, _ = fmt.Fprint(w, `{"requirement_count":4,"requirement_completed_count":1}`)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
		}
	}))
	defer s.Close()
	c, err := Open(providers.Connection{BaseURL: s.URL, AccessKey: "k", AccountID: "1"}, s.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range operations {
		if !providers.Supports(c, op) {
			t.Fatal("missing", op)
		}
	}
	ctx := context.Background()
	// Operations Canvas doesn't implement stay refused.
	for _, op := range []providers.Operation{providers.OpListStudents, providers.OpDeactivateStudent, providers.OpListSeats, providers.OpReadGrades, providers.OpListCertificates} {
		if providers.Supports(c, op) {
			t.Fatal("advertised", op)
		}
	}
	if _, err := c.ListStudents(ctx, providers.StudentQuery{}); !errors.Is(err, providers.ErrNotImplemented) {
		t.Fatal(err)
	}
	courses, err := c.ListCourses(ctx, providers.CourseQuery{})
	if err != nil || len(courses) != 1 || courses[0].Name != "Carpentry" {
		t.Fatal(courses, err)
	}
	p, err := c.ReadProgress(ctx, providers.LearningRecordQuery{StudentID: "21", CourseID: "5"})
	if err != nil || !p.Available || *p.Completed != 1 || *p.Total != 4 {
		t.Fatal(p, err)
	}
	// Launch uses the browser address and sign-on provider from options and
	// doesn't call Canvas.
	launch, err := c.LaunchStudent(ctx, providers.LaunchRequest{StudentID: "21", CourseID: "5", Options: providers.ProviderOptions{OptionBrowserOrigin: "https://canvas.example.org", OptionAuthenticationProviderID: "4"}})
	if err != nil || launch.URL != "https://canvas.example.org/login/openid_connect/4?target_link_uri=%2Fcourses%2F5" {
		t.Fatal(launch, err)
	}
	if _, err := c.LaunchStudent(ctx, providers.LaunchRequest{StudentID: "21", CourseID: "5"}); err == nil {
		t.Fatal("launch without sign-in configuration")
	}
	if _, err := c.CreateStudent(ctx, providers.StudentRequest{ExternalID: "12345678-1234-1234-1234-123456789abc", DisplayName: "R", Username: "r"}); err == nil {
		t.Fatal("account created without a sign-in provider")
	}
	if calls != 2 {
		t.Fatal("unexpected Canvas calls", calls)
	}
	if d := c.Descriptor(); d.ID != ID || len(d.Operations) != len(operations) {
		t.Fatalf("%+v", d)
	}
}
