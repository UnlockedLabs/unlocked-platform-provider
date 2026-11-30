package blackboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"unlocked-platform-provider/internal/providers"
)

const (
	appKey    = "private-test-key"
	appSecret = "private-test-secret"
)

// fakeLearn is a Learn site that has authorized the test application.
type fakeLearn struct {
	t          *testing.T
	tokens     int    // tokens issued
	current    string // the token the site accepts
	expiresIn  int
	authorized bool
	extra      func(w http.ResponseWriter, r *http.Request) bool
}

func (l *fakeLearn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == tokenPath {
		key, secret, ok := r.BasicAuth()
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.ParseForm() != nil || r.PostForm.Get("grant_type") != "client_credentials" {
			l.t.Errorf("incorrect token request: %s %v", r.Method, r.Header)
		}
		if !ok || key != appKey || secret != appSecret || !l.authorized {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":"invalid_client","error_description":"private-test-secret"}`)
			return
		}
		l.tokens++
		l.current = fmt.Sprint("token-", l.tokens)
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"bearer","expires_in":%d}`, l.current, l.expiresIn)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+l.current {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if l.extra != nil && l.extra(w, r) {
		return
	}
	switch r.URL.Path {
	case "/learn/api/public/v1/system/version":
		_, _ = fmt.Fprint(w, `{"learn":{"major":3900,"minor":112,"patch":0,"build":"rel.3+abc"}}`)
	case "/learn/api/public/v3/courses":
		if r.URL.Query().Get("limit") != "100" {
			l.t.Error("page size not requested")
		}
		if r.URL.Query().Get("offset") == "" {
			_, _ = fmt.Fprint(w, `{"results":[
				{"id":"_1_1","courseId":"GED-101","name":"GED Math","organization":false,"availability":{"available":"Yes"}},
				{"id":"_2_1","courseId":"CLUB","name":"Chess Club","organization":true,"availability":{"available":"Yes"}}],
				"paging":{"nextPage":"/learn/api/public/v3/courses?offset=2&limit=100&fields=id"}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"results":[
			{"id":"_3_1","courseId":"OLD","name":"Retired","organization":false,"availability":{"available":"Disabled"}},
			{"id":"_4_1","courseId":"READ-1","name":"","organization":false,"availability":{"available":"Term"}}]}`)
	case "/learn/api/public/v1/users":
		if r.URL.Query().Get("externalId") == "unlocked:k-101" {
			_, _ = fmt.Fprint(w, `{"results":[{"id":"_7_1","userName":"residentone","externalId":"unlocked:k-101","name":{"given":"Resident","family":"One"},"availability":{"available":"Yes"}}]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"results":[]}`)
	case "/learn/api/public/v1/courses/_1_1/users":
		if r.URL.Query().Get("role") != "Student" {
			l.t.Error("memberships must be filtered to students")
		}
		_, _ = fmt.Fprint(w, `{"results":[
			{"userId":"_7_1","courseId":"_1_1","courseRoleId":"Student","availability":{"available":"Yes"}},
			{"userId":"_8_1","courseId":"_1_1","courseRoleId":"Student","availability":{"available":"No"}},
			{"userId":"_9_1","courseId":"_1_1","courseRoleId":"Instructor","availability":{"available":"Yes"}}]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func learn(t *testing.T) (*fakeLearn, *Client) {
	t.Helper()
	site := &fakeLearn{t: t, expiresIn: 3600, authorized: true}
	server := httptest.NewTLSServer(site)
	t.Cleanup(server.Close)
	c, err := NewClient(server.URL, appKey, appSecret, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return site, c
}

func TestNewClientNeedsAnHTTPSSiteAndCredentials(t *testing.T) {
	for _, bad := range [][3]string{
		{"http://learn.example", appKey, appSecret},
		{"https://learn.example/webapps", appKey, appSecret},
		{"https://user@learn.example", appKey, appSecret},
		{"https://learn.example?x=1", appKey, appSecret},
		{"https://learn.example", "", appSecret},
		{"https://learn.example", appKey, " "},
		{"https://learn.example", appKey, "a\nb"},
	} {
		if _, err := NewClient(bad[0], bad[1], bad[2], nil); err == nil {
			t.Error("accepted", bad[0])
		}
	}
	if _, err := NewClient("https://learn.example/", appKey, appSecret, nil); err != nil {
		t.Fatal(err)
	}
}

func TestReusesTokensUntilTheyExpire(t *testing.T) {
	site, c := learn(t)
	ctx := context.Background()
	now := time.Now()
	c.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if _, err := c.Version(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if site.tokens != 1 {
		t.Fatal("tokens requested:", site.tokens)
	}
	// Close to expiry, a new one is requested.
	now = now.Add(time.Hour - 30*time.Second)
	if v, err := c.Version(ctx); err != nil || v != "3900.112.0" || site.tokens != 2 {
		t.Fatal(v, err, site.tokens)
	}
	// A token the site stops accepting is renewed once.
	site.current = "revoked"
	if _, err := c.Version(ctx); err != nil || site.tokens != 3 {
		t.Fatal(err, site.tokens)
	}
}

func TestReportsAnUnauthorizedApplicationWithoutLeakingSecrets(t *testing.T) {
	site, c := learn(t)
	site.authorized = false
	_, err := c.Courses(context.Background())
	if !errors.Is(err, errNotAuthorized) || strings.Contains(err.Error(), appSecret) || strings.Contains(err.Error(), appKey) {
		t.Fatal(err)
	}
	checks := c.CheckSetup(context.Background())
	if len(checks) != 1 || checks[0].ID != "authorized" || checks[0].Status != "fail" || !strings.Contains(checks[0].Message, "REST API Integrations") {
		t.Fatal(checks)
	}
}

func TestListsCoursesAcrossPagesWithoutOrganizations(t *testing.T) {
	_, c := learn(t)
	courses, err := c.Courses(context.Background())
	want := []providers.Course{{ID: "_1_1", Name: "GED Math"}, {ID: "_4_1", Name: "READ-1"}}
	if err != nil || fmt.Sprint(courses) != fmt.Sprint(want) {
		t.Fatal(courses, err)
	}
}

func TestRefusesPagingOffTheCollection(t *testing.T) {
	for _, next := range []string{"https://elsewhere.example/learn/api/public/v3/courses?offset=2", "/learn/api/public/v1/users?offset=2", "//elsewhere.example/learn/api/public/v3/courses"} {
		site, c := learn(t)
		site.extra = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/learn/api/public/v3/courses" {
				return false
			}
			_, _ = fmt.Fprintf(w, `{"results":[{"id":"_1_1","name":"A","availability":{"available":"Yes"}}],"paging":{"nextPage":%q}}`, next)
			return true
		}
		if courses, err := c.Courses(context.Background()); err == nil {
			t.Fatal("followed", next, courses)
		}
	}
}

func TestReadsStudentsAndMemberships(t *testing.T) {
	_, c := learn(t)
	ctx := context.Background()
	a := NewAdapter(c)
	users, err := a.ListStudents(ctx, providers.StudentQuery{ExternalID: "k-101"})
	if err != nil || len(users) != 1 || users[0].ID != "_7_1" || users[0].FirstName != "Resident" || !users[0].Active {
		t.Fatal(users, err)
	}
	if users, err := a.ListStudents(ctx, providers.StudentQuery{ExternalID: "k-404"}); err != nil || len(users) != 0 {
		t.Fatal(users, err)
	}
	if _, err := a.ListStudents(ctx, providers.StudentQuery{}); !errors.Is(err, providers.ErrNotImplemented) {
		t.Fatal("an unfiltered student listing isn't offered", err)
	}
	rows, err := a.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: "_1_1"})
	want := []providers.Enrollment{{ID: "_1_1:_7_1", StudentID: "_7_1", CourseID: "_1_1", State: "active"}, {ID: "_1_1:_8_1", StudentID: "_8_1", CourseID: "_1_1", State: "inactive"}}
	if err != nil || fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatal(rows, err)
	}
	if _, err := a.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: "../users"}); err == nil {
		t.Fatal("accepted a course ID that isn't a Learn primary key")
	}
}

func TestSetupCheckReportsWhatItRead(t *testing.T) {
	site, c := learn(t)
	checks := c.CheckSetup(context.Background())
	got := map[string]string{}
	for _, ch := range checks {
		got[ch.ID] = ch.Status
	}
	if got["authorized"] != "pass" || got["version"] != "pass" || got["courses"] != "pass" || got["write_operations"] != "not_tested" {
		t.Fatal(checks)
	}
	// An integration user whose role can't read courses.
	site.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/learn/api/public/v3/courses" {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	for _, ch := range c.CheckSetup(context.Background()) {
		if ch.ID == "courses" && (ch.Status != "fail" || !strings.Contains(ch.Message, "integration user")) {
			t.Fatal(ch)
		}
	}
}

func TestAdvertisesWhatItImplementsAndIsNotEnabled(t *testing.T) {
	_, c := learn(t)
	a := NewAdapter(c)
	for _, op := range providers.Operations() {
		want := op == providers.OpCheckConfiguration || op == providers.OpListStudents || op == providers.OpListCourses || op == providers.OpListEnrollments ||
			op == providers.OpCreateStudent || op == providers.OpCreateEnrollment || op == providers.OpChangeEnrollmentState
		if providers.Supports(a, op) != want {
			t.Errorf("%s advertised %v", op, !want)
		}
	}
	if d := Descriptor(); d.ID != "blackboard" || d.Status != providers.StatusNotEnabled {
		t.Fatal(d)
	}
	if _, err := a.LaunchStudent(context.Background(), providers.LaunchRequest{}); !errors.Is(err, providers.ErrNotImplemented) {
		t.Fatal(err)
	}
}

func TestEachPlatformUsesItsOwnKeyAndSecret(t *testing.T) {
	site := &fakeLearn{t: t, expiresIn: 3600, authorized: true}
	server := httptest.NewTLSServer(site)
	t.Cleanup(server.Close)
	ctx := context.Background()

	stored, err := Credentials{Key: " " + appKey + " ", Secret: appSecret}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := Open(providers.Connection{BaseURL: server.URL, AccessKey: stored}, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ListCourses(ctx, providers.CourseQuery{}); err != nil {
		t.Fatal(err)
	}

	// Another state's pair isn't accepted by this site.
	theirs, _ := Credentials{Key: "another-state-key", Secret: "another-state-secret"}.Encode()
	other, err := Open(providers.Connection{BaseURL: server.URL, AccessKey: theirs}, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ListCourses(ctx, providers.CourseQuery{}); !errors.Is(err, errNotAuthorized) {
		t.Fatal("accepted another platform's credentials", err)
	}

	// Missing, unreadable or oversized credentials are refused without
	// repeating them.
	for _, bad := range []string{"", appSecret, `{"key":"k"}`, `{"key":"k","secret":"s","extra":1}`, `{"key":"k","secret":"s"} {}`} {
		_, err := Open(providers.Connection{BaseURL: server.URL, AccessKey: bad}, nil)
		if err == nil || (bad != "" && strings.Contains(err.Error(), bad)) {
			t.Error("opened with", bad, err)
		}
	}
	for _, bad := range []Credentials{{Key: appKey}, {Secret: appSecret}, {Key: appKey, Secret: "a\nb"}, {Key: appKey, Secret: strings.Repeat("s", 200)}} {
		if _, err := bad.Encode(); err == nil {
			t.Error("encoded", bad.Key)
		}
	}
}
