package essentialed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type fakeStudent struct {
	email    string
	products []string
	active   bool
}

// fakeDistrict serves the user listing, details and the JSON update.
type fakeDistrict struct {
	mu           sync.Mutex
	students     map[string]*fakeStudent
	posts        []map[string]any
	ignoreFilter bool
	apiRefuses   map[string]bool
}

func (d *fakeDistrict) serve(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v20181129")
		switch {
		case r.Method == http.MethodGet && path == "/users":
			var records []string
			for id, s := range d.students {
				if f := r.URL.Query().Get("email"); f != "" && !d.ignoreFilter && !strings.EqualFold(f, s.email) {
					continue
				}
				records = append(records, fmt.Sprintf(`{"id":%s,"first_name":"F","last_name":"L","email_address":%q,"role":"STUDENT","active":%t,"school":{"id":6592}}`, id, s.email, s.active))
			}
			_, _ = fmt.Fprintf(w, `{"records":[%s],"at_end":true}`, strings.Join(records, ","))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/details"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/details")
			s := d.students[id]
			if s == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			products, _ := json.Marshal(s.products)
			_, _ = fmt.Fprintf(w, `{"id":%s,"products":%s,"active":%t}`, id, products, s.active)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/users/"):
			if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-API-Token") == "" || r.Header.Get("User-Agent") == "" {
				t.Errorf("update must be JSON with the token and a User-Agent: %v", r.Header)
			}
			s := d.students[strings.TrimPrefix(path, "/users/")]
			if s == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			d.posts = append(d.posts, body)
			if raw, ok := body["products"]; ok {
				list, _ := raw.([]any)
				refused := len(list) == 0
				for _, p := range list {
					refused = refused || d.apiRefuses[p.(string)]
				}
				if refused {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = fmt.Fprint(w, `[{"code":"INVALID_VALUE","context":"products","value":"x"}]`)
					return
				}
				s.products = nil
				for _, p := range list {
					s.products = append(s.products, p.(string))
				}
			}
			if a, ok := body["active"].(bool); ok {
				s.active = a
			}
			_, _ = fmt.Fprint(w, `{"result":"success"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

const uuid = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

func writableDistrict(t *testing.T) (*fakeDistrict, *Adapter) {
	d := &fakeDistrict{students: map[string]*fakeStudent{
		"4810011": {email: uuid + "@ee.unlockedlabs.org", products: []string{"GED_ACADEMY", "WORK_ESSENTIALS"}, active: true},
		"4810012": {email: "someone@example.test", products: []string{"GED_ACADEMY"}, active: true},
	}}
	return d, NewAdapter(client(t, d.serve(t)))
}

func TestFindsTheAccountASignInCreated(t *testing.T) {
	d, a := writableDistrict(t)
	ctx := context.Background()
	u, found, err := a.FindStudent(ctx, strings.ToUpper(uuid))
	if err != nil || !found || u.ID != "4810011" || u.Username != uuid+"@ee.unlockedlabs.org" {
		t.Fatal(u, found, err)
	}
	if _, found, err := a.FindStudent(ctx, "0b5c3d1e-0000-4000-8000-000000000000"); err != nil || found {
		t.Fatal("found an account for a resident who never signed in", err)
	}
	if _, _, err := a.FindStudent(ctx, "not-a-uuid"); err == nil {
		t.Fatal("looked up a non-identity")
	}
	d.ignoreFilter = true
	if u, found, err := a.FindStudent(ctx, "0b5c3d1e-0000-4000-8000-000000000000"); err != nil || found {
		t.Fatal("matched another student", u)
	}
	d.students["4810013"] = &fakeStudent{email: uuid + "@ee.unlockedlabs.org", products: []string{"GED_ACADEMY"}, active: true}
	if _, _, err := a.FindStudent(ctx, uuid); err == nil {
		t.Fatal("chose between two accounts with the same sign-in address")
	}
}

func TestChangesOneProductWithoutLosingTheOthers(t *testing.T) {
	d, a := writableDistrict(t)
	ctx := context.Background()
	change := func(product, state string) providers.Enrollment {
		t.Helper()
		got, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: "4810011", CourseID: product, EnrollmentID: product + ":4810011", State: state})
		if err != nil || got.State != state || got.ID != product+":4810011" {
			t.Fatal(product, state, got, err)
		}
		return got
	}
	s := d.students["4810011"]

	change("MONEY_ESSENTIALS", "active")
	if !reflect.DeepEqual(s.products, []string{"GED_ACADEMY", "WORK_ESSENTIALS", "MONEY_ESSENTIALS"}) {
		t.Fatal("adding must keep existing products", s.products)
	}
	change("GED_ACADEMY", "inactive")
	if !reflect.DeepEqual(s.products, []string{"WORK_ESSENTIALS", "MONEY_ESSENTIALS"}) || !s.active {
		t.Fatal("removing must keep the other products", s.products)
	}
	posts := len(d.posts)
	change("GED_ACADEMY", "inactive")
	change("WORK_ESSENTIALS", "active")
	if len(d.posts) != posts {
		t.Fatal("sent an update that changed nothing", d.posts[posts:])
	}
	// The list can't be empty, so the last product deactivates the account.
	change("WORK_ESSENTIALS", "inactive")
	change("MONEY_ESSENTIALS", "inactive")
	if s.active || !reflect.DeepEqual(s.products, []string{"MONEY_ESSENTIALS"}) {
		t.Fatal("last product must deactivate the account", s.active, s.products)
	}
	if list, _ := a.StudentEnrollments(ctx, "4810011"); len(list) != 1 || list[0].State != "inactive" {
		t.Fatal("a deactivated account's products are inactive", list)
	}
	change("GED_ACADEMY", "active")
	if !s.active || !reflect.DeepEqual(s.products, []string{"GED_ACADEMY"}) {
		t.Fatal("reactivation must grant only the restored product", s.active, s.products)
	}
	if other := d.students["4810012"]; !reflect.DeepEqual(other.products, []string{"GED_ACADEMY"}) || !other.active {
		t.Fatal("another student changed")
	}
}

func TestRefusesMismatchedOrUnknownChanges(t *testing.T) {
	d, a := writableDistrict(t)
	ctx := context.Background()
	for _, r := range []providers.EnrollmentStateRequest{
		{StudentID: "4810011", CourseID: "GED_ACADEMY", EnrollmentID: "GED_ACADEMY:4810012", State: "inactive"},
		{StudentID: "4810011", CourseID: "not a product", State: "inactive"},
		{StudentID: "4.810011e+06", CourseID: "GED_ACADEMY", State: "inactive"},
		{StudentID: "4810011", CourseID: "GED_ACADEMY", State: "invited"},
	} {
		if _, err := a.ChangeEnrollmentState(ctx, r); err == nil {
			t.Fatal("accepted", r)
		}
	}
	if _, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: "4810099", CourseID: "GED_ACADEMY", State: "active"}); !errors.Is(err, errStudentNotFound) {
		t.Fatal(err)
	}
	if len(d.posts) != 0 || !reflect.DeepEqual(d.students["4810011"].products, []string{"GED_ACADEMY", "WORK_ESSENTIALS"}) {
		t.Fatal("a refused change reached Essential Education", d.posts)
	}
}

func TestErrorCodesKeepOnlyCodesAndFields(t *testing.T) {
	got := errorCodes([]byte(`[{"code":"INVALID_VALUE","context":"products","value":"TABE1314_PRACTICE_ACADEMY"},{"code":"IN_USE","context":"email","value":"secret@example.org"},{"code":"bad code","context":"x"}]`))
	if got != "INVALID_VALUE on products, IN_USE on email" {
		t.Fatal(got)
	}
	if got := errorCodes([]byte(`<html>oops</html>`)); got != "" {
		t.Fatal(got)
	}
}

// TestProductOnlyASignInCanAdd checks that a product the API won't assign
// waits for the next sign-in, and reactivates a deactivated account only when
// it's all the account's list holds.
func TestProductOnlyASignInCanAdd(t *testing.T) {
	const practice = "TABE1314_PRACTICE_ACADEMY"
	d, a := writableDistrict(t)
	d.apiRefuses = map[string]bool{practice: true}
	d.students["4810014"] = &fakeStudent{email: "ended@ee.unlockedlabs.org", products: []string{practice}, active: false}
	d.students["4810015"] = &fakeStudent{email: "other@ee.unlockedlabs.org", products: []string{"GED_ACADEMY"}, active: false}
	ctx := context.Background()
	change := func(student string) (providers.Enrollment, error) {
		return a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: student, CourseID: practice, EnrollmentID: practice + ":" + student, State: "active"})
	}

	if _, err := change("4810011"); !errors.Is(err, providers.ErrGrantedAtSignIn) {
		t.Fatal("an active account must wait for its next sign-in", err)
	}
	if s := d.students["4810011"]; !s.active || !reflect.DeepEqual(s.products, []string{"GED_ACADEMY", "WORK_ESSENTIALS"}) {
		t.Fatal("the account changed", s)
	}

	posts := len(d.posts)
	got, err := change("4810014")
	if err != nil || got.State != "active" || got.ID != practice+":4810014" {
		t.Fatal(got, err)
	}
	if s := d.students["4810014"]; !s.active || !reflect.DeepEqual(s.products, []string{practice}) || !reflect.DeepEqual(d.posts[len(d.posts)-1], map[string]any{"active": true}) || len(d.posts) != posts+2 {
		t.Fatal("must reactivate without changing products", s, d.posts[posts:])
	}

	if _, err := change("4810015"); err == nil || errors.Is(err, providers.ErrGrantedAtSignIn) {
		t.Fatal("reactivating would give back GED Academy", err)
	}
	if s := d.students["4810015"]; s.active || !reflect.DeepEqual(s.products, []string{"GED_ACADEMY"}) {
		t.Fatal("the account changed", s)
	}
}

func TestDeactivateEndsEverythingWithoutAProductList(t *testing.T) {
	d, a := writableDistrict(t)
	d.apiRefuses = map[string]bool{"TABE1314_PRACTICE_ACADEMY": true}
	s := d.students["4810011"]
	s.products = append(s.products, "TABE1314_PRACTICE_ACADEMY")
	ctx := context.Background()
	if _, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: "4810011", CourseID: "GED_ACADEMY", EnrollmentID: "GED_ACADEMY:4810011", State: "inactive"}); err == nil {
		t.Fatal("the fake must refuse a list holding the practice product")
	}
	got, err := a.DeactivateStudent(ctx, providers.StudentRef{StudentID: "4810011"})
	if err != nil || !got.Confirmed || s.active || len(s.products) != 3 {
		t.Fatal(got, err, s)
	}
	if !reflect.DeepEqual(d.posts[len(d.posts)-1], map[string]any{"active": false}) {
		t.Fatal(d.posts)
	}
	posts := len(d.posts)
	if got, err := a.DeactivateStudent(ctx, providers.StudentRef{StudentID: "4810011"}); err != nil || !got.Confirmed || len(d.posts) != posts {
		t.Fatal("an account already off must not be changed", got, err)
	}
	if _, err := a.DeactivateStudent(ctx, providers.StudentRef{StudentID: "x"}); err == nil {
		t.Fatal("invalid student accepted")
	}
}

// TestWithdrawalRefusedForAProductOnlyASignInCanAdd checks that the API's
// 422 for a list holding a sign-in-only product is reported as a refused
// withdrawal, and that nothing changed.
func TestWithdrawalRefusedForAProductOnlyASignInCanAdd(t *testing.T) {
	const practice = "TABE1314_PRACTICE_ACADEMY"
	d, a := writableDistrict(t)
	d.apiRefuses = map[string]bool{practice: true}
	s := d.students["4810011"]
	s.products = append(s.products, practice)
	ctx := context.Background()
	_, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: "4810011", CourseID: "GED_ACADEMY", EnrollmentID: "GED_ACADEMY:4810011", State: "inactive"})
	if !errors.Is(err, providers.ErrPlatformRefusedWithdrawal) {
		t.Fatal(err)
	}
	if !s.active || !reflect.DeepEqual(s.products, []string{"GED_ACADEMY", "WORK_ESSENTIALS", practice}) {
		t.Fatal("the account changed", s)
	}
	// Removing the practice product itself sends a list without it, which
	// the API takes.
	got, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: "4810011", CourseID: practice, EnrollmentID: practice + ":4810011", State: "inactive"})
	if err != nil || got.State != "inactive" || !reflect.DeepEqual(s.products, []string{"GED_ACADEMY", "WORK_ESSENTIALS"}) {
		t.Fatal(got, err, s)
	}
}

// TestOtherRefusalsStayGenericErrors checks a 422 on adding a product, or
// another status on a withdrawal, isn't taken for a refused withdrawal.
func TestOtherRefusalsStayGenericErrors(t *testing.T) {
	status := http.StatusUnprocessableEntity
	d, _ := writableDistrict(t)
	serve := d.serve(t)
	a := NewAdapter(client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, `[{"code":"INVALID_VALUE","context":"name"}]`)
			return
		}
		serve(w, r)
	}))
	ctx := context.Background()
	if _, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: "4810011", CourseID: "MONEY_ESSENTIALS", State: "active"}); err == nil || errors.Is(err, providers.ErrPlatformRefusedWithdrawal) || errors.Is(err, providers.ErrGrantedAtSignIn) {
		t.Fatal(err)
	}
	status = http.StatusInternalServerError
	if _, err := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: "4810011", CourseID: "GED_ACADEMY", State: "inactive"}); err == nil || errors.Is(err, providers.ErrPlatformRefusedWithdrawal) {
		t.Fatal(err)
	}
}
