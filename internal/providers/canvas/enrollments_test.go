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
		_, _ = fmt.Fprint(w, `[{"id":11,"user_id":21,"course_id":5,"enrollment_state":"active","type":"StudentEnrollment"},{"id":12,"user_id":22,"course_id":5,"enrollment_state":"active","type":"TeacherEnrollment"}]`)
	}))
	defer s.Close()
	c, _ := NewClient(s.URL, "fixture-key", "1", s.Client().Transport)
	rows, err := c.Enrollments(context.Background(), "5")
	if err != nil || calls != 2 || len(rows) != 2 {
		t.Fatal(rows, err, calls)
	}
	if rows[0].ID != "11" || rows[0].StudentID != "21" || rows[0].State != "active" || rows[1].StudentID != "23" || rows[1].State != "inactive" {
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
