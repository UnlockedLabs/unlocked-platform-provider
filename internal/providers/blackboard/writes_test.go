package blackboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"unlocked-platform-provider/internal/providers"
)

// learnSite is a Learn site with users, courses and memberships that
// enforces the documented rules for the writes the adapter makes.
type learnSite struct {
	t           *testing.T
	users       map[string]map[string]any // by ID
	memberships map[string]*membership    // by course + ":" + user
	nextUser    int
	writes      int
	forbidWrite bool
	// loseResponse makes the next write happen and its response be lost.
	loseResponse bool
}

func (s *learnSite) handle(w http.ResponseWriter, r *http.Request) bool {
	p := strings.TrimPrefix(r.URL.Path, apiPrefix)
	if r.Method != http.MethodGet {
		s.writes++
		if s.forbidWrite {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		if r.Header.Get("Content-Type") != "application/json" {
			s.t.Error("write without a JSON body", r.Method, p)
		}
	}
	parts := strings.Split(p, "/")
	switch {
	case p == "v1/users" && r.Method == http.MethodPost:
		var body struct {
			ExternalID   string `json:"externalId"`
			UserName     string `json:"userName"`
			Password     string `json:"password"`
			Name         struct{ Given, Family string }
			Availability availability `json:"availability"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.UserName == "" || len(body.Password) < 16 || body.Name.Given == "" || body.Name.Family == "" {
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		for _, u := range s.users {
			if u["userName"] == body.UserName || (body.ExternalID != "" && u["externalId"] == body.ExternalID) {
				w.WriteHeader(http.StatusConflict)
				return true
			}
		}
		s.nextUser++
		id := fmt.Sprintf("_%d_1", 100+s.nextUser)
		s.users[id] = map[string]any{"id": id, "userName": body.UserName, "externalId": body.ExternalID, "name": map[string]string{"given": body.Name.Given, "family": body.Name.Family}, "availability": body.Availability}
		if s.lose(w) {
			return true
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(s.users[id])
	case p == "v1/users" && r.Method == http.MethodGet:
		out := []any{}
		for _, u := range s.users {
			if u["externalId"] == r.URL.Query().Get("externalId") {
				out = append(out, u)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": out})
	case len(parts) == 3 && parts[0] == "v3" && parts[1] == "courses" && r.Method == http.MethodGet:
		switch parts[2] {
		case "_1_1":
			_, _ = fmt.Fprint(w, `{"id":"_1_1","organization":false,"availability":{"available":"Yes"}}`)
		case "_2_1":
			_, _ = fmt.Fprint(w, `{"id":"_2_1","organization":true,"availability":{"available":"Yes"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	case len(parts) == 5 && parts[0] == "v1" && parts[1] == "courses" && parts[3] == "users":
		course, user := parts[2], parts[4]
		key := course + ":" + user
		m := s.memberships[key]
		switch r.Method {
		case http.MethodGet:
			if m == nil {
				w.WriteHeader(http.StatusNotFound)
				return true
			}
			_ = json.NewEncoder(w).Encode(m)
		case http.MethodPut:
			if s.users[user] == nil {
				w.WriteHeader(http.StatusNotFound)
				return true
			}
			if m != nil {
				w.WriteHeader(http.StatusConflict)
				return true
			}
			var body membership
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.CourseRoleID == "" {
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			s.memberships[key] = &membership{UserID: user, CourseID: course, CourseRoleID: body.CourseRoleID, Availability: body.Availability}
			if s.lose(w) {
				return true
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(s.memberships[key])
		case http.MethodPatch:
			if m == nil {
				w.WriteHeader(http.StatusNotFound)
				return true
			}
			var body membership
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			if body.Availability.Available != "" {
				m.Availability = body.Availability
			}
			if s.lose(w) {
				return true
			}
			_ = json.NewEncoder(w).Encode(m)
		}
	default:
		return false
	}
	return true
}

// lose drops the connection after a write when loseResponse is set.
func (s *learnSite) lose(w http.ResponseWriter) bool {
	if !s.loseResponse {
		return false
	}
	s.loseResponse = false
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		s.t.Fatal(err)
	}
	_ = conn.Close()
	return true
}

func writableLearn(t *testing.T) (*learnSite, *Adapter) {
	t.Helper()
	site := &learnSite{t: t, users: map[string]map[string]any{}, memberships: map[string]*membership{}}
	learn := &fakeLearn{t: t, expiresIn: 3600, authorized: true, extra: site.handle}
	server := httptest.NewTLSServer(learn)
	t.Cleanup(server.Close)
	c, err := NewClient(server.URL, appKey, appSecret, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return site, NewAdapter(c)
}

const residentIdentityOne = "0b6f1a52-3c4d-4e5f-8a9b-0c1d2e3f4a5b"

func resident() providers.StudentRequest {
	return providers.StudentRequest{ExternalID: residentIdentityOne, Username: "residentone", FirstName: "Resident", LastName: "One", DisplayName: "Resident One"}
}

func TestCreatesEachResidentsAccountOnce(t *testing.T) {
	site, a := writableLearn(t)
	ctx := context.Background()
	first, err := a.CreateStudent(ctx, resident())
	if err != nil || !primaryID.MatchString(first.ID) {
		t.Fatal(first, err)
	}
	u := site.users[first.ID]
	if u["externalId"] != "unlocked:"+residentIdentityOne || u["userName"] != "residentone" {
		t.Fatal(u)
	}
	// Asking again returns the same account without another write.
	writes := site.writes
	if again, err := a.CreateStudent(ctx, resident()); err != nil || again.ID != first.ID || site.writes != writes {
		t.Fatal(again, err, site.writes-writes)
	}
	if len(site.users) != 1 {
		t.Fatal("accounts:", len(site.users))
	}

	// A lost response is settled by reading back: one account.
	other := resident()
	other.ExternalID, other.Username = "1c7a2b63-4d5e-4f60-9bac-1d2e3f4a5b6c", "residenttwo"
	site.loseResponse = true
	got, err := a.CreateStudent(ctx, other)
	if err != nil || site.users[got.ID]["userName"] != "residenttwo" || len(site.users) != 2 {
		t.Fatal(got, err, len(site.users))
	}
}

func TestLeavesAccountsThatNeedReviewAlone(t *testing.T) {
	site, a := writableLearn(t)
	ctx := context.Background()

	// Someone else already has the username.
	site.users["_9_1"] = map[string]any{"id": "_9_1", "userName": "residentone", "externalId": "SIS-42", "availability": map[string]string{"available": "Yes"}}
	if _, err := a.CreateStudent(ctx, resident()); err == nil || !strings.Contains(err.Error(), "already uses this resident's username") {
		t.Fatal(err)
	}
	if site.users["_9_1"]["externalId"] != "SIS-42" || len(site.users) != 1 {
		t.Fatal("changed someone else's account")
	}

	// The resident's own account was made unavailable in Learn.
	site.users["_8_1"] = map[string]any{"id": "_8_1", "userName": "residentone2", "externalId": "unlocked:" + residentIdentityOne, "availability": map[string]string{"available": "No"}}
	writes := site.writes
	if _, err := a.CreateStudent(ctx, resident()); err == nil || !strings.Contains(err.Error(), "unavailable") || site.writes != writes {
		t.Fatal(err)
	}

	// Required fields.
	for _, bad := range []providers.StudentRequest{{ExternalID: "k-101", Username: "x", FirstName: "a", LastName: "b"}, {ExternalID: residentIdentityOne, FirstName: "a", LastName: "b"}, {ExternalID: residentIdentityOne, Username: "x", FirstName: "a"}} {
		if _, err := a.CreateStudent(ctx, bad); err == nil {
			t.Error("accepted", bad)
		}
	}

	// An integration user whose role can't create users.
	site.users = map[string]map[string]any{}
	site.forbidWrite = true
	if _, err := a.CreateStudent(ctx, resident()); err == nil || !strings.Contains(err.Error(), "integration user") {
		t.Fatal(err)
	}
}

func TestEnrollsSuspendsAndResumes(t *testing.T) {
	site, a := writableLearn(t)
	ctx := context.Background()
	student, err := a.CreateStudent(ctx, resident())
	if err != nil {
		t.Fatal(err)
	}

	// A lost response still ends in one active membership.
	site.loseResponse = true
	row, err := a.CreateEnrollment(ctx, providers.EnrollmentRequest{StudentID: student.ID, CourseID: "_1_1"})
	want := providers.Enrollment{ID: "_1_1:" + student.ID, StudentID: student.ID, CourseID: "_1_1", State: "active"}
	if err != nil || row != want || site.memberships[row.ID].CourseRoleID != "Student" {
		t.Fatal(row, err)
	}
	writes := site.writes
	if again, err := a.CreateEnrollment(ctx, providers.EnrollmentRequest{StudentID: student.ID, CourseID: "_1_1"}); err != nil || again != want || site.writes != writes {
		t.Fatal("re-enrolling changed something", again, err)
	}

	// Suspend keeps the membership, unavailable; resume restores it.
	change := providers.EnrollmentStateRequest{StudentID: student.ID, CourseID: "_1_1", EnrollmentID: row.ID, State: "inactive"}
	if got, err := a.ChangeEnrollmentState(ctx, change); err != nil || got.State != "inactive" || site.memberships[row.ID].Availability.Available != "No" {
		t.Fatal(got, err)
	}
	// Enrolling never resumes a suspended membership implicitly.
	if _, err := a.CreateEnrollment(ctx, providers.EnrollmentRequest{StudentID: student.ID, CourseID: "_1_1"}); err == nil || site.memberships[row.ID].Availability.Available != "No" {
		t.Fatal("resumed by enrolling", err)
	}
	change.State = "active"
	site.loseResponse = true
	if got, err := a.ChangeEnrollmentState(ctx, change); err != nil || got.State != "active" {
		t.Fatal(got, err)
	}
	if site.memberships[row.ID].Availability.Available != "Yes" || len(site.memberships) != 1 {
		t.Fatal(site.memberships)
	}
}

func TestRefusesEnrollmentsThatNeedReview(t *testing.T) {
	site, a := writableLearn(t)
	ctx := context.Background()
	student, err := a.CreateStudent(ctx, resident())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []providers.EnrollmentRequest{
		{StudentID: student.ID, CourseID: "_2_1"},     // an organization
		{StudentID: student.ID, CourseID: "_5_1"},     // not on the site
		{StudentID: student.ID, CourseID: "../users"}, // not a primary ID
		{StudentID: "residentone", CourseID: "_1_1"},
	} {
		if _, err := a.CreateEnrollment(ctx, bad); err == nil {
			t.Error("enrolled", bad)
		}
	}
	// Already in the course as an instructor: left alone.
	site.memberships["_1_1:"+student.ID] = &membership{UserID: student.ID, CourseID: "_1_1", CourseRoleID: "Instructor", Availability: availability{Available: "Yes"}}
	if _, err := a.CreateEnrollment(ctx, providers.EnrollmentRequest{StudentID: student.ID, CourseID: "_1_1"}); err == nil || !strings.Contains(err.Error(), "role other than student") {
		t.Fatal(err)
	}
	if _, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: student.ID, CourseID: "_1_1", EnrollmentID: "_1_1:" + student.ID, State: "inactive"}); err == nil || site.memberships["_1_1:"+student.ID].Availability.Available != "Yes" {
		t.Fatal("suspended an instructor", err)
	}
	// Mismatched IDs and states, and a membership Learn disabled.
	site.memberships["_1_1:"+student.ID] = &membership{UserID: student.ID, CourseID: "_1_1", CourseRoleID: "Student", Availability: availability{Available: "Disabled"}}
	for _, bad := range []providers.EnrollmentStateRequest{
		{StudentID: student.ID, CourseID: "_1_1", EnrollmentID: "_1_1:_7_1", State: "inactive"},
		{StudentID: student.ID, CourseID: "_1_1", EnrollmentID: "_1_1:" + student.ID, State: "invited"},
		{StudentID: student.ID, CourseID: "_1_1", EnrollmentID: "_1_1:" + student.ID, State: "active"},
	} {
		if _, err := a.ChangeEnrollmentState(ctx, bad); err == nil {
			t.Error("changed", bad)
		}
	}
	if site.memberships["_1_1:"+student.ID].Availability.Available != "Disabled" {
		t.Fatal("changed a disabled membership")
	}
}

func TestSignsResidentsInByBatchUID(t *testing.T) {
	_, a := writableLearn(t)
	got, err := a.SAMLSubject(providers.SAMLStudent{ExternalID: residentIdentityOne, Course: "_12345678_1"})
	want := "unlocked:" + residentIdentityOne
	if err != nil || got.NameID != want || len(got.Attributes) != 1 || got.Attributes[0].Values[0] != want ||
		got.RelayState != "/webapps/blackboard/execute/launcher?type=Course&id=_12345678_1" || len(got.RelayState) > 80 {
		t.Fatal(got, err)
	}
	// A sign-in Learn started has no course.
	if got, err := a.SAMLSubject(providers.SAMLStudent{ExternalID: residentIdentityOne}); err != nil || got.RelayState != "" || got.NameID != want {
		t.Fatal(got, err)
	}
	for _, bad := range []providers.SAMLStudent{{ExternalID: "k-101"}, {ExternalID: residentIdentityOne, Course: "GED-101"}, {ExternalID: residentIdentityOne, Course: "_1_1/../x"}} {
		if _, err := a.SAMLSubject(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
}
