package canvas

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// courseSettingsServer answers the course settings API for course 5 and
// records writes; accept=false makes Canvas ignore the change.
func courseSettingsServer(t *testing.T, allowed *bool, accept bool, writes *int) *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/courses/5/settings" {
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if r.Method == "PUT" {
			*writes++
			_ = r.ParseForm()
			if r.Form.Get("allow_student_organized_groups") != "false" || len(r.Form) != 1 {
				t.Error("unexpected settings change", r.Form)
			}
			if accept {
				*allowed = false
			}
		}
		_, _ = fmt.Fprintf(w, `{"allow_student_organized_groups":%t,"hide_final_grades":false}`, *allowed)
	}))
}

func TestStudentGroupsAreTurnedOffAndReadBack(t *testing.T) {
	allowed, writes := true, 0
	s := courseSettingsServer(t, &allowed, true, &writes)
	defer s.Close()
	c, _ := NewClient(s.URL, "k", "1", s.Client().Transport)
	if err := c.disableStudentGroups(context.Background(), "5"); err != nil || allowed || writes != 1 {
		t.Fatal(err, allowed, writes)
	}
	// Already off: nothing is written.
	if err := c.disableStudentGroups(context.Background(), "5"); err != nil || writes != 1 {
		t.Fatal(err, writes)
	}
}

func TestIgnoredStudentGroupChangeIsAnError(t *testing.T) {
	allowed, writes := true, 0
	s := courseSettingsServer(t, &allowed, false, &writes)
	defer s.Close()
	c, _ := NewClient(s.URL, "k", "1", s.Client().Transport)
	if err := c.disableStudentGroups(context.Background(), "5"); err == nil || !strings.Contains(err.Error(), "still allows") {
		t.Fatal(err)
	}
}

func TestEnrollmentStopsWhenStudentGroupsCantBeTurnedOff(t *testing.T) {
	enrolled := false
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/accounts/1/courses":
			_, _ = fmt.Fprint(w, `[{"id":5,"name":"Carpentry","workflow_state":"available"}]`)
		case r.URL.Path == "/api/v1/courses/5/settings" && r.Method == "GET":
			_, _ = fmt.Fprint(w, `{"allow_student_organized_groups":true}`)
		case r.URL.Path == "/api/v1/courses/5/settings":
			w.WriteHeader(401)
		default:
			if r.Method == "POST" {
				enrolled = true
			}
			_, _ = fmt.Fprint(w, `[]`)
		}
	}))
	defer s.Close()
	c, _ := NewClient(s.URL, "k", "1", s.Client().Transport)
	if _, err := c.EnrollResident(context.Background(), "5", "22", ""); err == nil || enrolled {
		t.Fatal("enrolled while student groups stayed on", err)
	}
}
