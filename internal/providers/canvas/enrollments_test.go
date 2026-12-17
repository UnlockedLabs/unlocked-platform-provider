package canvas

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEnrollmentListIsReadOnlyPagedAndStudentOnly(t *testing.T) {
	calls := 0
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "GET" || r.URL.Path != "/api/v1/courses/5/enrollments" || r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("wrong enrollment request", r.Method, r.URL)
		}
		if r.URL.Query().Get("page") == "2" {
			_, _ = fmt.Fprint(w, `[{"id":13,"user_id":23,"course_id":5,"enrollment_state":"inactive","type":"StudentEnrollment"}]`)
			return
		}
		w.Header().Set("Link", `</api/v1/courses/5/enrollments?page=2>; rel="next"`)
		_, _ = fmt.Fprint(w, `[{"id":11,"user_id":21,"course_id":5,"enrollment_state":"active","type":"StudentEnrollment","user":{"name":"Vendor Test"}},{"id":12,"user_id":22,"course_id":5,"enrollment_state":"active","type":"TeacherEnrollment"}]`)
	}))
	defer s.Close()
	c, _ := NewClient(s.URL, "fixture-key", "1", s.Client().Transport)
	rows, err := c.Enrollments(context.Background(), "5")
	if err != nil || calls != 2 || len(rows) != 2 {
		t.Fatal(rows, err, calls)
	}
	if rows[0].ID != "11" || rows[0].StudentID != "21" || rows[0].State != "active" || rows[0].StudentName != "Vendor Test" || rows[1].StudentID != "23" || rows[1].State != "inactive" {
		t.Fatalf("%+v", rows)
	}
	if _, err := c.Enrollments(context.Background(), "../5"); err == nil || calls != 2 {
		t.Fatal("invalid course reached Canvas")
	}
}

func TestEnrollmentListRejectsForeignCourseAndPartialPages(t *testing.T) {
	for name, body := range map[string]string{
		"foreign course": `[{"id":11,"user_id":21,"course_id":6,"enrollment_state":"active","type":"StudentEnrollment"}]`,
		"bad identity":   `[{"id":"x","user_id":21,"course_id":5,"enrollment_state":"active","type":"StudentEnrollment"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, body) }))
			defer s.Close()
			c, _ := NewClient(s.URL, "fixture-key", "1", s.Client().Transport)
			if rows, err := c.Enrollments(context.Background(), "5"); err == nil || rows != nil {
				t.Fatal(rows, err)
			}
		})
	}
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Link", `</api/v1/courses/5/enrollments?page=2>; rel="next"`)
		_, _ = fmt.Fprint(w, `[{"id":11,"user_id":21,"course_id":5,"enrollment_state":"active","type":"StudentEnrollment"}]`)
	}))
	defer s.Close()
	c, _ := NewClient(s.URL, "fixture-key", "1", s.Client().Transport)
	if rows, err := c.Enrollments(context.Background(), "5"); err == nil || rows != nil {
		t.Fatal("partial enrollment list returned", rows, err)
	}
}

func TestSuspensionAndResumeVerifyIdentityAndState(t *testing.T) {
	state := "active"
	writes := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("credential not passed")
		}
		if r.Method == "DELETE" {
			if r.URL.Path != "/api/v1/courses/5/enrollments/11" || r.URL.Query().Get("task") != "deactivate" {
				t.Error("wrong suspension route")
			}
			state = "inactive"
			writes++
			_, _ = w.Write([]byte("{}"))
			return
		}
		if r.Method == "PUT" {
			if r.URL.Path != "/api/v1/courses/5/enrollments/11/reactivate" {
				t.Error("wrong resume route")
			}
			state = "active"
			writes++
			_, _ = w.Write([]byte("{}"))
			return
		}
		_, _ = fmt.Fprintf(w, `[{"id":11,"user_id":2,"course_id":5,"enrollment_state":%q,"type":"StudentEnrollment"}]`, state)
	}))
	defer server.Close()
	client, e := NewClient(server.URL, "fixture-key", "1", server.Client().Transport)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = client.SetEnrollmentState(context.Background(), "5", "11", "999", "inactive", ""); e == nil || writes != 0 {
		t.Fatal("cross-user mutation allowed")
	}
	for _, desired := range []string{"inactive", "inactive", "active"} {
		row, e := client.SetEnrollmentState(context.Background(), "5", "11", "2", desired, "")
		if e != nil || row.State != desired {
			t.Fatal(row, e)
		}
	}
	if writes != 2 {
		t.Fatal("retry caused duplicate transition", writes)
	}
	if _, e = client.SetEnrollmentState(context.Background(), "5", "11", "2", "deleted", ""); e == nil {
		t.Fatal("destructive state allowed")
	}
}
func TestMutationWithoutConfirmedStateFails(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			_, _ = w.Write([]byte("{}"))
			return
		}
		_, _ = w.Write([]byte(`[{"id":11,"user_id":2,"course_id":5,"enrollment_state":"active","type":"StudentEnrollment"}]`))
	}))
	defer server.Close()
	c, _ := NewClient(server.URL, "fixture", "1", server.Client().Transport)
	if _, e := c.SetEnrollmentState(context.Background(), "5", "11", "2", "inactive", ""); e == nil {
		t.Fatal("reported success without read-back confirmation")
	}
}

// TestStudentEnrollmentsReadOneUserInTheAccount: one student's enrollments
// come from their own list, kept to the account's courses, and the account's
// courses aren't read when the student has none.
func TestStudentEnrollmentsReadOneUserInTheAccount(t *testing.T) {
	var paths []string
	enrollments := `[{"id":11,"user_id":21,"course_id":5,"enrollment_state":"active","type":"StudentEnrollment"},{"id":12,"user_id":21,"course_id":9,"enrollment_state":"active","type":"StudentEnrollment"},{"id":13,"user_id":21,"course_id":6,"enrollment_state":"inactive","type":"TeacherEnrollment"},{"id":14,"user_id":21,"course_id":6,"enrollment_state":"invited","type":"StudentEnrollment"}]`
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Method != "GET" {
			t.Error("write during a read", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/api/v1/users/21/enrollments":
			if q := r.URL.Query(); q.Get("type[]") != "StudentEnrollment" || len(q["state[]"]) != 3 {
				t.Error("wrong enrollment query", r.URL.RawQuery)
			}
			_, _ = fmt.Fprint(w, enrollments)
		case "/api/v1/users/22/enrollments":
			_, _ = fmt.Fprint(w, `[]`)
		case "/api/v1/accounts/1/courses":
			_, _ = fmt.Fprint(w, `[{"id":5},{"id":6}]`)
		default:
			t.Error("unexpected request", r.URL)
		}
	}))
	defer s.Close()
	c, _ := NewClient(s.URL, "fixture-key", "1", s.Client().Transport)
	rows, err := c.StudentEnrollments(context.Background(), "21")
	if err != nil || len(rows) != 2 || rows[0].ID != "11" || rows[1].ID != "14" || rows[1].State != "invited" {
		t.Fatalf("%+v %v", rows, err)
	}
	paths = nil
	if rows, err := c.StudentEnrollments(context.Background(), "22"); err != nil || rows == nil || len(rows) != 0 || len(paths) != 1 {
		t.Fatal(rows, err, paths)
	}
	if _, err := c.StudentEnrollments(context.Background(), "../21"); err == nil {
		t.Fatal("invalid user reached Canvas")
	}
	enrollments = `[{"id":11,"user_id":99,"course_id":5,"enrollment_state":"active","type":"StudentEnrollment"}]`
	if rows, err := c.StudentEnrollments(context.Background(), "21"); err == nil || rows != nil {
		t.Fatal("another user's enrollment accepted", rows, err)
	}
}
