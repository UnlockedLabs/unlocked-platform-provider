package essentialed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewTLSServer(h)
	t.Cleanup(server.Close)
	c, err := NewClient(server.URL+"/v20181129", "private-test-token", server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReadsItsOwnProtocol(t *testing.T) {
	calls := 0
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodGet || r.URL.Path != "/v20181129/classes" || r.Header.Get("X-API-Token") != "private-test-token" || r.Header.Get("Authorization") != "" || r.Header.Get("User-Agent") == "" || r.URL.Query().Get("limit") != "100" {
			t.Errorf("incorrect request: %s %s", r.Method, r.URL)
		}
		if calls == 1 {
			if r.URL.Query().Get("start") != "0" {
				t.Error("incorrect initial offset")
			}
			_, _ = fmt.Fprint(w, `{"records":[{"id":1},{"id":2}],"at_end":0}`)
		} else {
			if r.URL.Query().Get("start") != "2" {
				t.Error("offset must count all upstream records")
			}
			_, _ = fmt.Fprint(w, `{"records":[{"id":3}],"at_end":true}`)
		}
	})
	rows, err := c.records(context.Background(), "/classes", map[string][]string{})
	if err != nil || len(rows) != 3 || calls != 2 {
		t.Fatalf("%v %v %d", rows, err, calls)
	}
}

func TestNeverReturnsPartialOrLeakedErrors(t *testing.T) {
	for _, mode := range []string{"upstream_error", "html", "missing_end", "empty_incomplete", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			c := client(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					_, _ = fmt.Fprint(w, `{"records":[{"id":1}],"at_end":false}`)
					return
				}
				switch mode {
				case "upstream_error":
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(w, "private-test-token")
				case "html":
					_, _ = fmt.Fprint(w, "<html>private-test-token</html>")
				case "missing_end":
					_, _ = fmt.Fprint(w, `{"records":[]}`)
				case "empty_incomplete":
					_, _ = fmt.Fprint(w, `{"records":[],"at_end":false}`)
				case "redirect":
					http.Redirect(w, r, "https://other.example", http.StatusFound)
				}
			})
			rows, err := c.records(context.Background(), "/classes", map[string][]string{})
			if err == nil || rows != nil || strings.Contains(err.Error(), "private-test-token") {
				t.Fatalf("partial or unsafe result: %v %v", rows, err)
			}
		})
	}
}

func TestConfiguration(t *testing.T) {
	for _, base := range []string{"http://api.example", "https://user:pass@api.example", "https://api.example?key=secret", "https://api.example/#fragment", "https://api.example/../"} {
		if _, err := NewClient(base, "token", nil); err == nil {
			t.Fatal("accepted invalid base", base)
		}
	}
	for _, token := range []string{"", "  ", "a\nb"} {
		if _, err := NewClient("https://api.example", token, nil); err == nil {
			t.Fatalf("accepted token %q", token)
		}
	}
}

// district answers like the live district read on November 22, 2026: two
// schools, a district admin with no school, and classes in one school.
func district(t *testing.T, seatUsage func(school string) (int, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatal("read mutated data")
		}
		switch {
		case r.URL.Path == "/v20181129/users" && r.URL.Query().Get("roles[]") == "STUDENT" && len(r.URL.Query()["roles[]"]) == 1:
			_, _ = fmt.Fprint(w, `{"records":[
				{"id":4810011,"first_name":"A","last_name":"B","username":"s11","role":"STUDENT","active":1,"school":{"id":6592}},
				{"id":4810012,"first_name":"C","last_name":"D","email_address":"s12@example.test","role":"STUDENT","active":0,"school":{"id":6592}},
				{"id":4810013,"first_name":"E","last_name":"F","username":"s13","role":"STUDENT","active":1,"school":{"id":6593}}],"at_end":1}`)
		case r.URL.Path == "/v20181129/users":
			if got := r.URL.Query()["roles[]"]; len(got) != 3 {
				t.Errorf("school discovery must read students and staff: %v", got)
			}
			_, _ = fmt.Fprint(w, `{"records":[
				{"id":4810011,"role":"STUDENT","active":1,"school":{"id":6592}},
				{"id":4810013,"role":"STUDENT","active":1,"school":{"id":6593}},
				{"id":21,"role":"TEACHER","active":1,"school":{"id":6592}},
				{"id":22,"role":"TEACHER","active":1,"school":{"id":6593}},
				{"id":23,"role":"DISTRICT_ADMIN","active":1,"school":null}],"at_end":true}`)
		case r.URL.Path == "/v20181129/classes":
			_, _ = fmt.Fprint(w, `{"records":[{"id":1,"school_id":6592},{"id":2,"school_id":6592}],"at_end":true}`)
		case strings.HasSuffix(r.URL.Path, "/seat-usage"):
			school := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v20181129/schools/"), "/seat-usage")
			status, body := seatUsage(school)
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		case strings.HasSuffix(r.URL.Path, "/details"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v20181129/users/"), "/details")
			products := map[string]string{"4810011": `["GED_ACADEMY","WORK_ESSENTIALS"]`, "4810012": `["GED_ACADEMY"]`, "4810013": `["GED_ACADEMY"]`}[id]
			active := map[string]string{"4810011": "1", "4810012": "0", "4810013": "1"}[id]
			_, _ = fmt.Fprintf(w, `{"id":%s,"products":%s,"active":%s}`, id, products, active)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

const licensed = `[{"id":1,"name":"Bundle","covered_products":["GED_ACADEMY","HISET_OPT","WORK_ESSENTIALS","NEW_PRODUCT"],"enabled_products":["GED_ACADEMY","HISET_OPT","WORK_ESSENTIALS","NEW_PRODUCT"],"seat_limit":0,"seats_available":10,"seats_used":2},{"id":2,"name":"Other","covered_products":["GED_ACADEMY"],"enabled_products":["GED_ACADEMY"],"seat_limit":5,"seats_available":5,"seats_used":0}]`

func TestSchoolsComeFromUsersAndClasses(t *testing.T) {
	c := client(t, district(t, func(string) (int, string) { return 200, licensed }))
	schools, err := c.Schools(context.Background())
	want := []providers.OrgUnit{{ID: "6592", Students: 1, Staff: 1, Classes: 2}, {ID: "6593", Students: 1, Staff: 1}}
	if err != nil || len(schools) != 2 || schools[0] != want[0] || schools[1] != want[1] {
		t.Fatalf("%+v %v", schools, err)
	}
}

func TestCoursesAreTheSchoolsAssignableProducts(t *testing.T) {
	for name, body := range map[string]string{"array": licensed, "envelope": `{"records":` + licensed + `,"at_end":true}`} {
		t.Run(name, func(t *testing.T) {
			asked := ""
			c := client(t, district(t, func(school string) (int, string) { asked = school; return 200, body }))
			rows, err := NewAdapter(c).ListCourses(context.Background(), providers.CourseQuery{Options: providers.ProviderOptions{providers.OrgUnitOption: "6592"}})
			// HISET_OPT can't be assigned through the API; an undocumented
			// product is offered under its identifier.
			want := []providers.Course{{ID: "GED_ACADEMY", Name: "GED Academy"}, {ID: "NEW_PRODUCT", Name: "NEW_PRODUCT"}, {ID: "WORK_ESSENTIALS", Name: "Work Essentials"}}
			if err != nil || asked != "6592" || len(rows) != 3 || rows[0] != want[0] || rows[1] != want[1] || rows[2] != want[2] {
				t.Fatalf("%v %v", rows, err)
			}
		})
	}
}

func TestDistrictCoursesWithoutASchool(t *testing.T) {
	asked := []string{}
	c := client(t, district(t, func(school string) (int, string) {
		asked = append(asked, school)
		if school == "6593" {
			return 200, `[{"enabled_products":["MINDPLAY","GED_ACADEMY"]}]`
		}
		return 200, `[{"enabled_products":["GED_ACADEMY"]}]`
	}))
	rows, err := NewAdapter(c).ListCourses(context.Background(), providers.CourseQuery{})
	if err != nil || len(rows) != 2 || rows[0].ID != "GED_ACADEMY" || rows[1].ID != "MINDPLAY" || len(asked) != 2 {
		t.Fatalf("%v %v %v", rows, err, asked)
	}
}

func TestUnknownSchoolsAreReportedAsNotFound(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"not_found":      {404, `[]`, providers.ErrOrgUnitNotFound},
		"json_forbidden": {403, `[{"code":"INVALID_VALUE"}]`, providers.ErrOrgUnitNotFound},
		"html_forbidden": {403, `Forbidden`, providers.ErrOrgUnitNotFound},
		"server_error":   {500, `[]`, nil},
		"bad_identifier": {200, `[{"enabled_products":["ged academy"]}]`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c := client(t, district(t, func(string) (int, string) { return answer.status, answer.body }))
			err := NewAdapter(c).CheckOrgUnit(context.Background(), "6592")
			if err == nil || (answer.want != nil && !errors.Is(err, answer.want)) || (answer.want == nil && errors.Is(err, providers.ErrOrgUnitNotFound)) {
				t.Fatalf("%v", err)
			}
		})
	}
	c, _ := NewClient("https://api.example", "token", nil)
	for _, bad := range []string{"", "0", "1/../2", "abc"} {
		if err := NewAdapter(c).CheckOrgUnit(context.Background(), bad); !errors.Is(err, providers.ErrOrgUnitNotFound) {
			t.Fatal("accepted invalid school id", bad)
		}
	}
}

func TestEnrollmentsAreStudentsWithTheProduct(t *testing.T) {
	c := client(t, district(t, func(string) (int, string) { return 200, licensed }))
	a := NewAdapter(c)
	school, err := a.ListEnrollments(context.Background(), providers.EnrollmentQuery{CourseID: "GED_ACADEMY", Options: providers.ProviderOptions{providers.OrgUnitOption: "6592"}})
	if err != nil || len(school) != 2 || school[0] != (providers.Enrollment{ID: "GED_ACADEMY:4810011", StudentID: "4810011", CourseID: "GED_ACADEMY", State: "active"}) || school[1].State != "inactive" {
		t.Fatalf("%v %v", school, err)
	}
	all, err := a.ListEnrollments(context.Background(), providers.EnrollmentQuery{CourseID: "WORK_ESSENTIALS"})
	if err != nil || len(all) != 1 || all[0].StudentID != "4810011" {
		t.Fatalf("%v %v", all, err)
	}
	for _, bad := range []string{"", "ged", "GED/../X"} {
		if _, err := a.ListEnrollments(context.Background(), providers.EnrollmentQuery{CourseID: bad}); err == nil {
			t.Fatal("accepted invalid product", bad)
		}
	}
}

// TestRosterReadsEachStudentOnce: every product's enrollments in a school
// come from one list of students and one details read each.
func TestRosterReadsEachStudentOnce(t *testing.T) {
	reads := map[string]int{}
	serve := district(t, func(string) (int, string) { return 200, licensed })
	a := NewAdapter(client(t, func(w http.ResponseWriter, r *http.Request) {
		reads[r.URL.Path]++
		serve(w, r)
	}))
	roster, err := a.RosterEnrollments(context.Background(), providers.EnrollmentQuery{Options: providers.ProviderOptions{providers.OrgUnitOption: "6592"}})
	if err != nil || len(roster["GED_ACADEMY"]) != 2 || len(roster["WORK_ESSENTIALS"]) != 1 || roster["WORK_ESSENTIALS"][0].ID != "WORK_ESSENTIALS:4810011" {
		t.Fatalf("%v %v", roster, err)
	}
	if reads["/v20181129/users"] != 1 || reads["/v20181129/users/4810011/details"] != 1 || reads["/v20181129/users/4810013/details"] != 0 {
		t.Fatal("students not read once each", reads)
	}
}

func TestEnrollmentsRejectUnverifiedDetails(t *testing.T) {
	for name, body := range map[string]string{
		"other_student": `{"id":99,"products":["GED_ACADEMY"],"active":1}`,
		"no_products":   `{"id":4810013,"active":1}`,
		"bad_active":    `{"id":4810013,"products":[],"active":"maybe"}`,
		"html":          `<html></html>`,
	} {
		t.Run(name, func(t *testing.T) {
			c := client(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/details") {
					_, _ = fmt.Fprint(w, body)
					return
				}
				_, _ = fmt.Fprint(w, `{"records":[{"id":4810013,"role":"STUDENT","active":1,"school":{"id":6593}}],"at_end":true}`)
			})
			if rows, err := c.ProductEnrollments(context.Background(), "GED_ACADEMY", ""); err == nil || rows != nil {
				t.Fatalf("accepted unverified details: %v", rows)
			}
		})
	}
}

func TestUsersReadTheLiveEmailField(t *testing.T) {
	c := client(t, district(t, func(string) (int, string) { return 200, licensed }))
	users, err := c.Users(context.Background())
	if err != nil || len(users) != 3 || users[0].ID != "4810011" || !users[0].Active || users[1].Username != "s12@example.test" || users[1].Active {
		t.Fatalf("%v %v", users, err)
	}
}

func TestUsersRejectAmbiguousIdentityAndPartialResults(t *testing.T) {
	for _, mode := range []string{"duplicate", "invalid_active", "upstream_error"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			c := client(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					_, _ = fmt.Fprint(w, `{"records":[{"id":1,"username":"one","active":true}],"at_end":false}`)
					return
				}
				switch mode {
				case "duplicate":
					_, _ = fmt.Fprint(w, `{"records":[{"id":1,"username":"other","active":true}],"at_end":true}`)
				case "invalid_active":
					_, _ = fmt.Fprint(w, `{"records":[{"id":2,"username":"two"}],"at_end":true}`)
				default:
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(w, "private-token")
				}
			})
			users, err := c.Users(context.Background())
			if err == nil || users != nil || strings.Contains(err.Error(), "private-token") {
				t.Fatalf("unverified or partial users: %v %v", users, err)
			}
		})
	}
}

// TestSetupReadsMappedSchoolsAndOnePageOfStudents checks the connection
// test reads only the schools facilities use and one page of students, not
// the whole district.
func TestSetupReadsMappedSchoolsAndOnePageOfStudents(t *testing.T) {
	var paths []string
	read := district(t, func(school string) (int, string) {
		if school == "6593" {
			return 404, `{}`
		}
		return 200, licensed
	})
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		read(w, r)
	})
	checks := c.CheckSetup(context.Background(), []string{"6592"})
	want := []struct{ id, status string }{{"schools", "pass"}, {"courses", "pass"}, {"users", "pass"}, {"write_operations", "not_tested"}}
	if len(checks) != len(want) {
		t.Fatal(checks)
	}
	for i, w := range want {
		if checks[i].ID != w.id || checks[i].Status != w.status {
			t.Fatal(checks)
		}
	}
	if len(paths) != 2 || paths[0] != "/v20181129/schools/6592/seat-usage?" || !strings.Contains(paths[1], "limit=1") {
		t.Fatal("read more than the mapped school and one page:", paths)
	}
	checks = c.CheckSetup(context.Background(), []string{"6592", "6593"})
	if checks[0].Status != "fail" || !strings.Contains(checks[0].Message, "6593") || strings.Contains(checks[0].Message, "6592") || checks[1].Status != "fail" {
		t.Fatal(checks)
	}
}

func TestSetupWithNoSchoolsYet(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"records": []any{}, "at_end": true})
	})
	checks := c.CheckSetup(context.Background(), nil)
	if checks[0].ID != "schools" || checks[0].Status != "pass" || checks[1].Status != "not_tested" || checks[2].Status != "pass" {
		t.Fatal(checks)
	}
}

func TestSetupReportsFailedReads(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	checks := c.CheckSetup(context.Background(), []string{"6592"})
	if checks[0].Status != "fail" || checks[1].Status != "fail" || checks[2].Status != "fail" {
		t.Fatal(checks)
	}
}

func TestAdapterAdvertisesWhatItImplements(t *testing.T) {
	conn, err := Open(providers.Connection{BaseURL: "https://api.example/v20181129", AccessKey: "token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range providers.Operations() {
		want := op == providers.OpCheckConfiguration || op == providers.OpListCourses || op == providers.OpListEnrollments || op == providers.OpChangeEnrollmentState || op == providers.OpReadProgress || op == providers.OpDeactivateStudent
		if providers.Supports(conn, op) != want {
			t.Errorf("%s advertised %v", op, !want)
		}
	}
	if _, ok := conn.(providers.OrgDirectory); !ok {
		t.Fatal("schools must be discoverable")
	}
	if _, ok := conn.(providers.SignInProvisioning); !ok {
		t.Fatal("accounts must be created at sign-in")
	}
	if _, err := conn.CreateEnrollment(context.Background(), providers.EnrollmentRequest{StudentID: "1", CourseID: "GED_ACADEMY"}); !errors.Is(err, providers.ErrNotImplemented) {
		t.Fatal("CreateEnrollment must be not implemented", err)
	}
	if _, err := conn.CreateStudent(context.Background(), providers.StudentRequest{ExternalID: "x"}); !errors.Is(err, providers.ErrNotImplemented) {
		t.Fatal("CreateStudent must be not implemented", err)
	}
	if _, err := Open(providers.Connection{BaseURL: "http://api.example", AccessKey: "token"}, nil); err == nil {
		t.Fatal("accepted plain http")
	}
	if d := Descriptor(); d.ID != "essential_ed" || len(d.Operations) != 6 {
		t.Fatal(d)
	}
}
