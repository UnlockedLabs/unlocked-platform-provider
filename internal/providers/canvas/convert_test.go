package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type canvasRow struct {
	ID    int    `json:"id"`
	User  int    `json:"user_id"`
	Role  int    `json:"role_id"`
	Type  string `json:"type"`
	State string `json:"enrollment_state"`
	// Section is the course section, 0 for the course's default one.
	Section int `json:"course_section_id"`
	// Used gives the enrollment activity in Canvas.
	Used bool `json:"-"`
}

// enrollmentCanvas is a Canvas course 5 that keeps its enrollments, so
// conversion can be checked end to end. writes lists each write as
// "METHOD path?query".
type enrollmentCanvas struct {
	mu         sync.Mutex
	rows       []canvasRow
	writes     []string
	failCreate bool
}

func (f *enrollmentCanvas) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	listed := func(state string) bool {
		if states := q["state[]"]; len(states) > 0 {
			for _, s := range states {
				if s == state {
					return true
				}
			}
			return false
		}
		return state == "active" || state == "invited" || state == "inactive"
	}
	if r.Method != "GET" {
		f.writes = append(f.writes, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	}
	switch {
	case r.URL.Path == "/api/v1/accounts/1/courses":
		_, _ = w.Write([]byte(`[{"id":5,"name":"Course","workflow_state":"available"}]`))
	case r.URL.Path == "/api/v1/courses/5/settings":
		_, _ = w.Write([]byte(`{"allow_student_organized_groups":false}`))
	case r.Method == "GET" && r.URL.Path == "/api/v1/courses/5/enrollments":
		out := []map[string]any{}
		for _, row := range f.rows {
			if !listed(row.State) || (q.Get("user_id") != "" && q.Get("user_id") != itoa(row.User)) || (q.Get("type[]") != "" && q.Get("type[]") != row.Type) {
				continue
			}
			out = append(out, map[string]any{"id": row.ID, "user_id": row.User, "course_id": 5, "enrollment_state": row.State, "type": row.Type, "course_section_id": row.Section})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/accounts/1/enrollments/"):
		for _, row := range f.rows {
			if "/api/v1/accounts/1/enrollments/"+itoa(row.ID) == r.URL.Path {
				var last any
				if row.Used {
					last = "2026-12-01T10:00:00Z"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": row.ID, "user_id": row.User, "course_id": 5, "role_id": row.Role, "type": row.Type, "enrollment_state": row.State, "course_section_id": row.Section, "last_activity_at": last, "total_activity_time": 0})
				return
			}
		}
		w.WriteHeader(404)
	case r.Method == "POST" && r.URL.Path == "/api/v1/courses/5/enrollments":
		if f.failCreate {
			w.WriteHeader(500)
			return
		}
		_ = r.ParseForm()
		row := canvasRow{ID: 99 + len(f.rows), User: atoi(r.Form.Get("enrollment[user_id]")), Role: atoi(r.Form.Get("enrollment[role_id]")), Type: r.Form.Get("enrollment[type]"), State: r.Form.Get("enrollment[enrollment_state]"), Section: atoi(r.Form.Get("enrollment[course_section_id]"))}
		f.rows = append(f.rows, row)
		_ = json.NewEncoder(w).Encode(row)
	case r.Method == "DELETE" || r.Method == "PUT":
		for i, row := range f.rows {
			path := "/api/v1/courses/5/enrollments/" + itoa(row.ID)
			switch {
			case r.Method == "DELETE" && r.URL.Path == path && q.Get("task") == "conclude":
				f.rows[i].State = "completed"
			case r.Method == "DELETE" && r.URL.Path == path && q.Get("task") == "delete":
				f.rows[i].State = "deleted"
			case r.Method == "DELETE" && r.URL.Path == path && q.Get("task") == "deactivate":
				f.rows[i].State = "inactive"
			case r.Method == "PUT" && r.URL.Path == path+"/reactivate" && row.State == "inactive":
				f.rows[i].State = "active"
			default:
				continue
			}
			_, _ = w.Write([]byte("{}"))
			return
		}
		w.WriteHeader(404)
	default:
		w.WriteHeader(404)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
func atoi(s string) int {
	var n int
	_ = json.Unmarshal([]byte(s), &n)
	return n
}

func newEnrollmentCanvas(t *testing.T, rows ...canvasRow) (*enrollmentCanvas, *Client) {
	t.Helper()
	f := &enrollmentCanvas{rows: rows}
	s := httptest.NewTLSServer(http.HandlerFunc(f.handle))
	t.Cleanup(s.Close)
	c, err := NewClient(s.URL, "fixture-key", "1", s.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *enrollmentCanvas) row(id int) canvasRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rows {
		if r.ID == id {
			return r
		}
	}
	return canvasRow{}
}

// TestResumeConvertsAnEnrollmentUnderAnotherRole checks a suspended
// enrollment under an old resident role is concluded and replaced by one
// under the current role, not reactivated.
func TestResumeConvertsAnEnrollmentUnderAnotherRole(t *testing.T) {
	f, c := newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "inactive"})
	got, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19")
	if err != nil || got.ID == "11" || got.State != "active" || got.StudentID != "2" {
		t.Fatal(got, err)
	}
	if f.row(11).State != "completed" || f.row(100).Role != 19 || f.row(100).State != "active" {
		t.Fatalf("%+v", f.rows)
	}
	if len(f.writes) != 2 || f.writes[0] != "DELETE /api/v1/courses/5/enrollments/11?task=conclude" || !strings.HasPrefix(f.writes[1], "POST /api/v1/courses/5/enrollments") {
		t.Fatal("wrote", f.writes)
	}
}

func TestResumeUnderTheSameRoleReactivates(t *testing.T) {
	f, c := newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 19, Type: "StudentEnrollment", State: "inactive"})
	got, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19")
	if err != nil || got.ID != "11" || got.State != "active" {
		t.Fatal(got, err)
	}
	if len(f.writes) != 1 || f.writes[0] != "PUT /api/v1/courses/5/enrollments/11/reactivate?" {
		t.Fatal("wrote", f.writes)
	}
}

// TestEnrollConvertsAnActiveStudentEnrollment checks a resident already in
// the course as a plain student (Canvas's built-in role, 3 here) is moved to
// the resident role instead of refused.
func TestEnrollConvertsAnActiveStudentEnrollment(t *testing.T) {
	f, c := newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "active"})
	got, err := c.EnrollResident(context.Background(), "5", "2", "19")
	if err != nil || got.ID != "100" || got.State != "active" {
		t.Fatal(got, err)
	}
	if f.row(11).State != "completed" || f.row(100).Role != 19 {
		t.Fatalf("%+v", f.rows)
	}
	// Enrolling again finds the converted enrollment and writes nothing.
	f.writes = nil
	if again, err := c.EnrollResident(context.Background(), "5", "2", "19"); err != nil || again.ID != "100" || len(f.writes) != 0 {
		t.Fatal(again, err, f.writes)
	}
}

// TestConversionRefusesAResidentWhoTeaches checks a resident who also
// teaches, designs or observes the course isn't converted: staff review it.
func TestConversionRefusesAResidentWhoTeaches(t *testing.T) {
	f, c := newEnrollmentCanvas(t,
		canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "inactive"},
		canvasRow{ID: 12, User: 2, Role: 4, Type: "TeacherEnrollment", State: "active"})
	if _, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19"); !errors.Is(err, providers.ErrStaffEnrollment) {
		t.Fatal(err)
	}
	if _, err := c.SetEnrollmentState(context.Background(), "5", "12", "2", "active", "19"); !errors.Is(err, providers.ErrStaffEnrollment) {
		t.Fatal("a teacher enrollment was treated as a student one", err)
	}
	if len(f.writes) != 0 {
		t.Fatal("wrote", f.writes)
	}
}

// TestConversionRetryAfterAFailedCreate checks a retry after the old
// enrollment was concluded but the new one wasn't made only enrolls, and a
// concluded enrollment under the resident role isn't brought back.
func TestConversionRetryAfterAFailedCreate(t *testing.T) {
	f, c := newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "inactive"})
	f.failCreate = true
	if _, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19"); err == nil {
		t.Fatal("failed create reported success")
	}
	f.failCreate = false
	f.writes = nil
	got, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19")
	if err != nil || got.ID != "100" || got.State != "active" {
		t.Fatal(got, err)
	}
	if len(f.writes) != 1 || !strings.HasPrefix(f.writes[0], "POST ") {
		t.Fatal("retry wrote", f.writes)
	}
	f.writes = nil
	f.rows = append(f.rows, canvasRow{ID: 50, User: 2, Role: 19, Type: "StudentEnrollment", State: "completed"})
	if _, err := c.SetEnrollmentState(context.Background(), "5", "50", "2", "active", "19"); !errors.Is(err, providers.ErrEnrollmentNotFound) || len(f.writes) != 0 {
		t.Fatal("concluded enrollment brought back", err, f.writes)
	}
	if _, err := c.SetEnrollmentState(context.Background(), "5", "11", "7", "active", "19"); err == nil || len(f.writes) != 0 {
		t.Fatal("another user's enrollment changed", err, f.writes)
	}
}

// TestEnrollUsesAnExistingStudentEnrollment covers a resident who already has
// an inactive or invited student enrollment, such as one made outside
// UnlockEd: each ends with one active enrollment under the resident role.
func TestEnrollUsesAnExistingStudentEnrollment(t *testing.T) {
	for _, tc := range []struct {
		name   string
		row    canvasRow
		id     string
		writes []string
	}{
		{"inactive under another role", canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "inactive"}, "100", []string{"DELETE /api/v1/courses/5/enrollments/11?task=conclude", "POST /api/v1/courses/5/enrollments?"}},
		{"inactive under the resident role", canvasRow{ID: 11, User: 2, Role: 19, Type: "StudentEnrollment", State: "inactive"}, "11", []string{"PUT /api/v1/courses/5/enrollments/11/reactivate?"}},
		{"invited", canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "invited"}, "100", []string{"DELETE /api/v1/courses/5/enrollments/11?task=delete", "POST /api/v1/courses/5/enrollments?"}},
		{"invited under the resident role", canvasRow{ID: 11, User: 2, Role: 19, Type: "StudentEnrollment", State: "invited"}, "100", []string{"DELETE /api/v1/courses/5/enrollments/11?task=delete", "POST /api/v1/courses/5/enrollments?"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newEnrollmentCanvas(t, tc.row)
			got, err := c.EnrollResident(context.Background(), "5", "2", "19")
			if err != nil || got.ID != tc.id || got.State != "active" {
				t.Fatal(got, err)
			}
			if fmt.Sprint(f.writes) != fmt.Sprint(tc.writes) {
				t.Fatal("wrote", f.writes)
			}
			if tc.id == "100" && f.row(100).Role != 19 {
				t.Fatalf("%+v", f.rows)
			}
		})
	}
}

// TestEnrollLeavesAnInvitationForReview checks an invitation Canvas shows
// activity for, or one to a resident who also teaches the course, isn't
// removed, and a retry after the invitation was removed only enrolls.
func TestEnrollLeavesAnInvitationForReview(t *testing.T) {
	f, c := newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "invited", Used: true})
	if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); err == nil || len(f.writes) != 0 {
		t.Fatal("used invitation removed", err, f.writes)
	}
	f, c = newEnrollmentCanvas(t,
		canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "invited"},
		canvasRow{ID: 12, User: 2, Role: 4, Type: "TeacherEnrollment", State: "active"})
	if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); !errors.Is(err, providers.ErrStaffEnrollment) || len(f.writes) != 0 {
		t.Fatal("teacher's invitation removed", err, f.writes)
	}
	f, c = newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "invited"})
	f.failCreate = true
	if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); err == nil {
		t.Fatal("failed create reported success")
	}
	f.failCreate = false
	f.writes = nil
	if got, err := c.EnrollResident(context.Background(), "5", "2", "19"); err != nil || got.State != "active" || len(f.writes) != 1 || !strings.HasPrefix(f.writes[0], "POST ") {
		t.Fatal(got, err, f.writes)
	}
}

// TestReplacementKeepsTheSection checks an enrollment that replaces another,
// by conversion, a retried conversion or a replaced invitation, goes in the
// old one's course section, not the course's default one.
func TestReplacementKeepsTheSection(t *testing.T) {
	enrolled := func(f *enrollmentCanvas) canvasRow { return f.row(100) }
	f, c := newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "active", Section: 7})
	if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); err != nil || enrolled(f).Section != 7 {
		t.Fatalf("converted: %v %+v", err, f.rows)
	}
	f, c = newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "inactive", Section: 7})
	if _, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19"); err != nil || enrolled(f).Section != 7 {
		t.Fatalf("resumed: %v %+v", err, f.rows)
	}
	f, c = newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "inactive", Section: 7})
	f.failCreate = true
	if _, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19"); err == nil {
		t.Fatal("failed create reported success")
	}
	f.failCreate = false
	if _, err := c.SetEnrollmentState(context.Background(), "5", "11", "2", "active", "19"); err != nil || enrolled(f).Section != 7 {
		t.Fatalf("retried: %v %+v", err, f.rows)
	}
	f, c = newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: "invited", Section: 7})
	if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); err != nil || enrolled(f).Section != 7 {
		t.Fatalf("invited: %v %+v", err, f.rows)
	}
	// A retried enrollment no longer lists the enrollment its first try
	// concluded, or the invitation it removed, before the create failed.
	for _, state := range []string{"active", "invited"} {
		f, c = newEnrollmentCanvas(t, canvasRow{ID: 11, User: 2, Role: 3, Type: "StudentEnrollment", State: state, Section: 7})
		f.failCreate = true
		if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); err == nil {
			t.Fatal("failed create reported success")
		}
		f.failCreate = false
		if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); err != nil || enrolled(f).Section != 7 {
			t.Fatalf("retried %s: %v %+v", state, err, f.rows)
		}
	}
	f, c = newEnrollmentCanvas(t)
	if _, err := c.EnrollResident(context.Background(), "5", "2", "19"); err != nil || enrolled(f).Section != 0 {
		t.Fatalf("new: %v %+v", err, f.rows)
	}
}
