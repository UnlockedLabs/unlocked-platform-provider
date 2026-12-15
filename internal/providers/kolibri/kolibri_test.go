package kolibri

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const (
	facility = "0123456789abcdef0123456789abcdef"
	other    = "fedcba9876543210fedcba9876543210"
	class1   = "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"
	identity = "0b9d3c1e-6a0f-4c1a-9a55-2f5f8f9b7e21"
)

type fakeUser struct {
	ID, Username, FullName, Facility, IDNumber, Password string
	Superuser                                            bool
	Roles                                                []string
}

// fake is an in-memory Kolibri 0.19 facility API.
type fake struct {
	mu                                      sync.Mutex
	users                                   []*fakeUser
	classes                                 map[string]string
	members                                 map[string][2]string
	dataset                                 map[string]bool
	guest                                   bool
	landing                                 string
	seq                                     int
	csrfMissing                             int
	loseCreate, forbidDevice, ignoreDataset bool
	// sessionNeedsCSRF makes the sign-in refuse a form post from another
	// site.
	version                      string
	sessionNeedsCSRF             bool
	unassigned, ignoreUnassigned bool
	adminKind                    []string
	canManage                    bool
	summaries                    map[string]map[string]any
	// failPassword refuses password changes.
	failPassword bool
}

func newFake() *fake {
	f := &fake{
		classes: map[string]string{class1: facility, "c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2": other},
		members: map[string][2]string{},
		dataset: map[string]bool{"learner_can_login_with_no_password": true, "learner_can_sign_up": false, "learner_can_edit_username": false,
			"learner_can_edit_name": false, "learner_can_edit_password": false, "learner_can_delete_account": false},
		guest: true, landing: "learn", unassigned: true, adminKind: []string{"superuser", "admin"}, canManage: true, version: "0.19.5",
	}
	f.users = append(f.users, &fakeUser{ID: f.id(), Username: "svc", Facility: facility, Password: "pw", Superuser: true, Roles: []string{"admin"}})
	return f
}

func (f *fake) id() string { f.seq++; return fmt.Sprintf("%032x", f.seq) }

func (f *fake) listUser(u *fakeUser) map[string]any {
	roles := []map[string]string{}
	for _, r := range u.Roles {
		roles = append(roles, map[string]string{"kind": r})
	}
	return map[string]any{"id": u.ID, "username": u.Username, "full_name": u.FullName, "facility": u.Facility, "id_number": u.IDNumber, "is_superuser": u.Superuser, "roles": roles}
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	write := func(code int, v any) {
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	var body map[string]any
	rawBody, _ := io.ReadAll(r.Body)
	formPost := strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
	if formPost {
		v, _ := url.ParseQuery(string(rawBody))
		body = map[string]any{}
		for k := range v {
			body[k] = v.Get(k)
		}
	} else {
		_ = json.Unmarshal(rawBody, &body)
	}
	// Kolibri's sign-in takes no CSRF token; everything else does.
	signInPost := r.URL.Path == "/api/auth/session/" && r.Method == http.MethodPost && !f.sessionNeedsCSRF
	if r.Method != http.MethodGet && !signInPost {
		ck, err := r.Cookie("kolibri_csrftoken")
		if err != nil || r.Header.Get("X-CSRFToken") != ck.Value || r.Header.Get("Referer") == "" {
			f.csrfMissing++
			write(403, nil)
			return
		}
	}
	signedIn := false
	if ck, err := r.Cookie("kolibri"); err == nil && ck.Value == "session" {
		signedIn = true
	}
	p, q := r.URL.Path, r.URL.Query()
	switch {
	case p == "/api/public/info/":
		write(200, map[string]any{"application": "kolibri", "kolibri_version": f.version})
		return
	case p == "/api/auth/session/" && r.Method == http.MethodGet:
		http.SetCookie(w, &http.Cookie{Name: "kolibri_csrftoken", Value: "tok", Path: "/"})
		write(405, nil)
		return
	case p == "/api/auth/session/" && r.Method == http.MethodPost:
		if formPost {
			// A browser's sign-in: any account with its password.
			for _, u := range f.users {
				if u.Username == body["username"] && u.Password == body["password"] && body["facility"] == u.Facility {
					write(200, map[string]any{"user_id": u.ID})
					return
				}
			}
			write(400, []map[string]any{{"id": "NOT_FOUND"}})
			return
		}
		if body["username"] != "svc" || body["password"] != "pw" || body["facility"] != facility {
			write(400, nil)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "kolibri", Value: "session", Path: "/"})
		write(200, map[string]any{"user_id": f.users[0].ID, "kind": f.adminKind, "can_manage_content": f.canManage, "facility_id": facility})
		return
	}
	if !signedIn {
		write(403, nil)
		return
	}
	switch {
	case p == "/api/auth/facilityuser/" && r.Method == http.MethodGet:
		var all []map[string]any
		for _, u := range f.users {
			if u.Facility == q.Get("member_of") {
				all = append(all, f.listUser(u))
			}
		}
		page, size := atoi(q.Get("page")), atoi(q.Get("page_size"))
		start := (page - 1) * size
		if page < 1 || (start >= len(all) && page > 1) {
			write(404, nil)
			return
		}
		end := min(start+size, len(all))
		write(200, map[string]any{"count": len(all), "results": all[start:end]})
	case p == "/api/auth/facilityuser/" && r.Method == http.MethodPost:
		for _, u := range f.users {
			if strings.EqualFold(u.Username, fmt.Sprint(body["username"])) {
				write(400, nil)
				return
			}
		}
		u := &fakeUser{ID: f.id(), Username: fmt.Sprint(body["username"]), FullName: fmt.Sprint(body["full_name"]), Facility: fmt.Sprint(body["facility"]), IDNumber: fmt.Sprint(body["id_number"]), Password: fmt.Sprint(body["password"])}
		f.users = append(f.users, u)
		if f.loseCreate {
			write(502, nil)
			return
		}
		write(201, f.listUser(u))
	case strings.HasPrefix(p, "/api/auth/facilityuser/") && r.Method == http.MethodPatch:
		id := strings.Trim(strings.TrimPrefix(p, "/api/auth/facilityuser/"), "/")
		for _, u := range f.users {
			if u.ID == id {
				if _, ok := body["password"]; ok && f.failPassword {
					write(500, nil)
					return
				}
				if pw, ok := body["password"].(string); ok {
					u.Password = pw
				}
				if n, ok := body["id_number"].(string); ok {
					u.IDNumber = n
				}
				write(200, f.listUser(u))
				return
			}
		}
		write(404, nil)
	case strings.HasPrefix(p, "/api/auth/facilityuser/"):
		id := strings.Trim(strings.TrimPrefix(p, "/api/auth/facilityuser/"), "/")
		for _, u := range f.users {
			if u.ID == id {
				write(200, f.listUser(u))
				return
			}
		}
		write(404, nil)
	case p == "/api/auth/classroom/":
		list := []map[string]string{}
		for id, parent := range f.classes {
			if parent == q.Get("parent") {
				list = append(list, map[string]string{"id": id, "name": "Class " + id[:2], "parent": parent})
			}
		}
		write(200, list)
	case strings.HasPrefix(p, "/api/auth/classroom/"):
		id := strings.Trim(strings.TrimPrefix(p, "/api/auth/classroom/"), "/")
		if parent, ok := f.classes[id]; ok {
			write(200, map[string]string{"id": id, "name": "Class", "parent": parent})
			return
		}
		write(404, nil)
	case p == "/api/auth/membership/" && r.Method == http.MethodGet:
		list := []map[string]string{}
		for id, m := range f.members {
			if (q.Get("collection") == "" || m[1] == q.Get("collection")) && (q.Get("user") == "" || q.Get("user") == m[0]) {
				list = append(list, map[string]string{"id": id, "user": m[0], "collection": m[1]})
			}
		}
		write(200, list)
	case p == "/api/auth/membership/" && r.Method == http.MethodPost:
		f.members[f.id()] = [2]string{fmt.Sprint(body["user"]), fmt.Sprint(body["collection"])}
		write(201, nil)
	case strings.HasPrefix(p, "/api/auth/membership/") && r.Method == http.MethodDelete:
		delete(f.members, strings.Trim(strings.TrimPrefix(p, "/api/auth/membership/"), "/"))
		write(204, nil)
	case p == "/api/auth/facility/"+facility+"/":
		ds := map[string]any{"id": "dddddddddddddddddddddddddddddddd"}
		for k, v := range f.dataset {
			ds[k] = v
		}
		write(200, map[string]any{"id": facility, "dataset": ds})
	case p == "/api/auth/facilitydataset/dddddddddddddddddddddddddddddddd/" && r.Method == http.MethodPatch:
		if !f.ignoreDataset {
			for k, v := range body {
				f.dataset[k], _ = v.(bool)
			}
		}
		write(200, nil)
	case p == "/api/device/devicesettings/" && r.Method == http.MethodGet:
		write(200, map[string]any{"landing_page": f.landing, "allow_guest_access": f.guest, "allow_learner_unassigned_resource_access": f.unassigned})
	case p == "/api/device/devicesettings/" && r.Method == http.MethodPatch:
		if f.forbidDevice {
			write(403, nil)
			return
		}
		f.guest, _ = body["allow_guest_access"].(bool)
		f.landing, _ = body["landing_page"].(string)
		if v, ok := body["allow_learner_unassigned_resource_access"].(bool); ok && !f.ignoreUnassigned {
			f.unassigned = v
		}
		write(200, nil)
	case strings.HasPrefix(p, "/coach/api/classsummary/") && r.Method == http.MethodGet:
		if !signedIn {
			write(403, nil)
			return
		}
		if sum, ok := f.summaries[strings.TrimSuffix(strings.TrimPrefix(p, "/coach/api/classsummary/"), "/")]; ok {
			write(200, sum)
			return
		}
		write(404, nil)
	default:
		write(404, nil)
	}
}

func atoi(s string) int {
	n := 0
	_, _ = fmt.Sscan(s, &n)
	return n
}

func setup(t *testing.T) (*fake, *Client) {
	t.Helper()
	f := newFake()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, "svc", "pw", facility, srv.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fake) add(u *fakeUser) *fakeUser {
	f.mu.Lock()
	defer f.mu.Unlock()
	u.ID = f.id()
	if u.Facility == "" {
		u.Facility = facility
	}
	f.users = append(f.users, u)
	return u
}

var student = providers.StudentRequest{ExternalID: identity, UserNumber: "42", FirstName: "Lilly", LastName: "Gislason"}

func TestNewClientValidation(t *testing.T) {
	for _, base := range []string{"", "http://kolibri:8000", "ftp://k", "https://", "https://k/path", "https://u@k", "https://k?x=1", "https://k#f"} {
		if _, err := NewClient(base, "svc", "pw", facility, nil); err == nil {
			t.Errorf("base %q accepted", base)
		}
	}
	for _, c := range [][3]string{{"", "pw", facility}, {"svc", "", facility}, {"svc", "pw", ""}, {"svc", "pw", "nothex"}, {"svc\n", "pw", facility}} {
		if _, err := NewClient("https://kolibri", c[0], c[1], c[2], nil); err == nil {
			t.Errorf("settings %q accepted", c)
		}
	}
	if _, err := NewClient("https://kolibri:8448/", "svc", "pw", facility, nil); err != nil {
		t.Error(err)
	}
}

func TestCredentials(t *testing.T) {
	enc, err := Credentials{Username: " svc ", Password: "pw"}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseCredentials(enc)
	if err != nil || c.Username != "svc" || c.Password != "pw" {
		t.Fatal(c, err)
	}
	for _, bad := range []string{"", "{}", `{"username":"svc"}`, `{"username":"svc","password":"pw","x":1}`, `{"username":"svc","password":"pw"}{}`} {
		if _, err := parseCredentials(bad); err == nil {
			t.Errorf("%q parsed", bad)
		} else if strings.Contains(err.Error(), "pw") {
			t.Errorf("error repeats the secret: %v", err)
		}
	}
	if _, err := (Credentials{Username: "svc", Password: strings.Repeat("x", 200)}).Encode(); err == nil {
		t.Error("oversized credentials accepted")
	}
}

func TestSignInRefused(t *testing.T) {
	f := newFake()
	srv := httptest.NewTLSServer(f)
	defer srv.Close()
	c, _ := NewClient(srv.URL, "svc", "wrong", facility, srv.Client().Transport)
	if _, err := c.Classes(context.Background()); !errors.Is(err, errNotAuthorized) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(fmt.Sprint(c.Classes(context.Background())), "wrong") {
		t.Fatal("error repeats the password")
	}
}

func TestCreateStudent(t *testing.T) {
	f, c := setup(t)
	ctx := context.Background()
	got, err := c.CreateStudent(ctx, student)
	if err != nil {
		t.Fatal(err)
	}
	u := f.users[len(f.users)-1]
	if got.ID != u.ID || u.Username != "ue42" || u.FullName != "Lilly Gislason" || u.IDNumber != "unlocked:"+identity || u.Facility != facility || len(u.Password) < 40 {
		t.Fatalf("created %+v, returned %+v", u, got)
	}
	again, err := c.CreateStudent(ctx, student)
	if err != nil || again.ID != got.ID || len(f.users) != 2 {
		t.Fatalf("second create: %v %v users=%d", again, err, len(f.users))
	}
	if f.csrfMissing != 0 {
		t.Fatalf("%d writes without CSRF token", f.csrfMissing)
	}
}

func TestCreateStudentFindsRenamedAccount(t *testing.T) {
	f, c := setup(t)
	u := f.add(&fakeUser{Username: "renamed", IDNumber: "unlocked:" + identity})
	got, err := c.CreateStudent(context.Background(), student)
	if err != nil || got.ID != u.ID || len(f.users) != 2 {
		t.Fatalf("got %v %v users=%d", got, err, len(f.users))
	}
}

func TestCreateStudentLostResponse(t *testing.T) {
	f, c := setup(t)
	f.loseCreate = true
	got, err := c.CreateStudent(context.Background(), student)
	if err != nil || got.ID != f.users[len(f.users)-1].ID {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestCreateStudentRefusals(t *testing.T) {
	cases := map[string]func(f *fake){
		"username taken": func(f *fake) { f.add(&fakeUser{Username: "UE42"}) },
		"two marked": func(f *fake) {
			f.add(&fakeUser{Username: "a", IDNumber: "unlocked:" + identity})
			f.add(&fakeUser{Username: "b", IDNumber: "unlocked:" + identity})
		},
		"marked coach": func(f *fake) {
			f.add(&fakeUser{Username: "a", IDNumber: "unlocked:" + identity, Roles: []string{"coach"}})
		},
		"marked superuser": func(f *fake) { f.add(&fakeUser{Username: "a", IDNumber: "unlocked:" + identity, Superuser: true}) },
	}
	for name, prep := range cases {
		t.Run(name, func(t *testing.T) {
			f, c := setup(t)
			prep(f)
			n := len(f.users)
			_, err := c.CreateStudent(context.Background(), student)
			if err == nil {
				t.Fatal("accepted")
			}
			if name == "username taken" && !strings.Contains(err.Error(), "already uses the username ue42") {
				t.Fatal("unclear refusal:", err)
			}
			if len(f.users) != n {
				t.Fatal("created an account anyway")
			}
		})
	}
	_, c := setup(t)
	for name, r := range map[string]providers.StudentRequest{
		"no identity":  {UserNumber: "42", FirstName: "A"},
		"bad identity": {ExternalID: "lilly.gislason305", UserNumber: "42", FirstName: "A"},
		"no number":    {ExternalID: identity, FirstName: "A"},
		"bad number":   {ExternalID: identity, UserNumber: "4.2", FirstName: "A"},
		"zero number":  {ExternalID: identity, UserNumber: "0", FirstName: "A"},
		"long number":  {ExternalID: identity, UserNumber: strings.Repeat("9", 21), FirstName: "A"},
		"no name":      {ExternalID: identity, UserNumber: "42"},
		"blank name":   {ExternalID: identity, UserNumber: "42", DisplayName: "  "},
	} {
		if _, err := c.CreateStudent(context.Background(), r); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestLongNameTruncated(t *testing.T) {
	f, c := setup(t)
	r := student
	r.DisplayName = strings.Repeat("é", 130)
	if _, err := c.CreateStudent(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(f.users[len(f.users)-1].FullName)); n != maxFullName {
		t.Fatalf("full name has %d characters", n)
	}
}

func TestEnrollment(t *testing.T) {
	f, c := setup(t)
	ctx := context.Background()
	u, err := c.CreateStudent(ctx, student)
	if err != nil {
		t.Fatal(err)
	}
	e, err := c.Enroll(ctx, class1, u.ID)
	if err != nil || e.State != "active" || e.ID != class1+":"+u.ID || len(f.members) != 1 {
		t.Fatal(e, err, f.members)
	}
	if _, err := c.Enroll(ctx, class1, u.ID); err != nil || len(f.members) != 1 {
		t.Fatal("second enroll", err, f.members)
	}
	list, err := c.Enrollments(ctx, class1)
	if err != nil || len(list) != 1 || list[0].StudentID != u.ID {
		t.Fatal(list, err)
	}
	mine, err := c.StudentEnrollments(ctx, u.ID)
	if err != nil || len(mine) != 1 || mine[0] != (providers.Enrollment{ID: class1 + ":" + u.ID, StudentID: u.ID, CourseID: class1, State: "active"}) {
		t.Fatal(mine, err)
	}
	req := providers.EnrollmentStateRequest{StudentID: u.ID, CourseID: class1, EnrollmentID: class1 + ":" + u.ID, State: "inactive"}
	if e, err := c.SetEnrollmentState(ctx, req); err != nil || e.State != "inactive" || len(f.members) != 0 {
		t.Fatal(e, err, f.members)
	}
	req.State = "active"
	if e, err := c.SetEnrollmentState(ctx, req); err != nil || e.State != "active" || len(f.members) != 1 {
		t.Fatal(e, err, f.members)
	}
	for _, bad := range []providers.EnrollmentStateRequest{
		{StudentID: u.ID, CourseID: class1, EnrollmentID: "x", State: "inactive"},
		{StudentID: u.ID, CourseID: class1, EnrollmentID: class1 + ":" + u.ID, State: "suspended"},
		{StudentID: "bad", CourseID: class1, EnrollmentID: class1 + ":bad", State: "inactive"},
	} {
		if _, err := c.SetEnrollmentState(ctx, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestEnrollRefusals(t *testing.T) {
	f, c := setup(t)
	ctx := context.Background()
	u, _ := c.CreateStudent(ctx, student)
	coach := f.add(&fakeUser{Username: "coach", IDNumber: "unlocked:x", Roles: []string{"coach"}})
	plain := f.add(&fakeUser{Username: "plain"})
	elsewhere := f.add(&fakeUser{Username: "ue9", IDNumber: "unlocked:y", Facility: other})
	for name, pair := range map[string][2]string{
		"other facility's class":         {"c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2", u.ID},
		"unknown class":                  {"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3", u.ID},
		"coach":                          {class1, coach.ID},
		"account UnlockEd didn't create": {class1, plain.ID},
		"other facility's account":       {class1, elsewhere.ID},
		"unknown account":                {class1, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},
		"malformed":                      {"x", u.ID},
	} {
		if _, err := c.Enroll(ctx, pair[0], pair[1]); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if len(f.members) != 0 {
		t.Fatal("memberships created", f.members)
	}
	// Removal is refused for accounts UnlockEd didn't create.
	f.members["m"] = [2]string{plain.ID, class1}
	if _, err := c.Unenroll(ctx, class1, plain.ID); err == nil || len(f.members) != 1 {
		t.Fatal("removed a non-resident", err)
	}
}

func TestClasses(t *testing.T) {
	_, c := setup(t)
	list, err := c.Classes(context.Background())
	if err != nil || len(list) != 1 || list[0].ID != class1 {
		t.Fatal(list, err)
	}
}

func allRestrictions() map[string]string {
	return map[string]string{"discussions": "off", "messaging": "off", "roster": "off", "collaborations": "off", "conferences": "off"}
}

func TestApplyRestrictions(t *testing.T) {
	f, c := setup(t)
	res, err := c.ApplyRestrictions(context.Background(), providers.RestrictionRequest{ScopeID: "1", Restrictions: allRestrictions()})
	if err != nil || !res.Verified || len(res.Enforced) != 5 || len(res.Unsupported) != 0 {
		t.Fatal(res, err)
	}
	for k, v := range f.dataset {
		if v {
			t.Errorf("%s still on", k)
		}
	}
	if f.guest || f.landing != "sign-in" {
		t.Fatal("guest access still on", f.guest, f.landing)
	}
	if f.unassigned {
		t.Fatal("learners can still browse unassigned resources")
	}
}

func TestApplyRestrictionsNotVerified(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t)
	f.ignoreDataset = true
	res, err := c.ApplyRestrictions(ctx, providers.RestrictionRequest{Restrictions: allRestrictions()})
	if err != nil || res.Verified {
		t.Fatal("verified although a setting read back unsafe", res, err)
	}
	f, c = setup(t)
	f.ignoreUnassigned = true
	res, err = c.ApplyRestrictions(ctx, providers.RestrictionRequest{Restrictions: allRestrictions()})
	if err != nil || res.Verified {
		t.Fatal("verified although learners can still browse unassigned resources", res, err)
	}
	f, c = setup(t)
	f.forbidDevice = true
	if _, err := c.ApplyRestrictions(ctx, providers.RestrictionRequest{Restrictions: allRestrictions()}); !errors.Is(err, errForbidden) {
		t.Fatal(err)
	}
	_, c = setup(t)
	r := allRestrictions()
	r["recordings"] = "off"
	r["messaging"] = "sometimes"
	res, err = c.ApplyRestrictions(ctx, providers.RestrictionRequest{Restrictions: r})
	if err != nil || res.Verified || strings.Join(res.Unsupported, ",") != "messaging,recordings" {
		t.Fatal(res, err)
	}
}

func TestUnsafeLandingPage(t *testing.T) {
	s := settings{learner: map[string]bool{}, landing: "learn"}
	for _, k := range learnerSettings {
		s.learner[k] = false
	}
	if got := s.unsafe(); len(got) != 1 {
		t.Fatal("a Learn landing page implies guest access:", got)
	}
	s.landing = landingSignIn
	if got := s.unsafe(); len(got) != 0 {
		t.Fatal(got)
	}
	s.unassigned = true
	if got := s.unsafe(); len(got) != 1 {
		t.Fatal("browsing unassigned resources must count as unsafe:", got)
	}
	s.unassigned = false
	delete(s.learner, "learner_can_sign_up")
	if got := s.unsafe(); len(got) != 1 {
		t.Fatal("a missing setting must count as unsafe:", got)
	}
}

func checkStatuses(checks []providers.SetupCheck) map[string]string {
	m := map[string]string{}
	for _, c := range checks {
		m[c.ID] = c.Status
	}
	return m
}

func TestCheckSetup(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t)
	got := checkStatuses(c.CheckSetup(ctx))
	want := map[string]string{"connection": "pass", "facility_admin": "pass", "device_permissions": "pass", "sign_in_settings": "fail", "kolibri_version": "pass", "resident_sign_in": "pass"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatal(got)
	}
	if _, err := c.ApplyRestrictions(ctx, providers.RestrictionRequest{Restrictions: allRestrictions()}); err != nil {
		t.Fatal(err)
	}
	if got := checkStatuses(c.CheckSetup(ctx)); got["sign_in_settings"] != "pass" {
		t.Fatal(got)
	}
	// A Kolibri version UnlockEd wasn't tested with, and a sign-in that
	// refuses posts from other sites, fail.
	f.version = "0.20.0"
	f.sessionNeedsCSRF = true
	if got := checkStatuses(c.CheckSetup(ctx)); got["kolibri_version"] != "fail" || got["resident_sign_in"] != "fail" {
		t.Fatal(got)
	}
	f.version, f.sessionNeedsCSRF = "0.19.5", false
	f.adminKind, f.canManage = []string{"coach"}, false
	_, c = setupWith(t, f)
	if got := checkStatuses(c.CheckSetup(ctx)); got["facility_admin"] != "fail" || got["device_permissions"] != "fail" {
		t.Fatal(got)
	}
	_, c = setup(t)
	c.password = "wrong"
	if got := checkStatuses(c.CheckSetup(ctx)); got["connection"] != "fail" || len(got) != 1 {
		t.Fatal(got)
	}
}

func setupWith(t *testing.T, f *fake) (*fake, *Client) {
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	c, _ := NewClient(srv.URL, "svc", "pw", facility, srv.Client().Transport)
	return f, c
}

func TestSignInOtherFacility(t *testing.T) {
	f := newFake()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/session/" && r.Method == http.MethodPost {
			http.SetCookie(w, &http.Cookie{Name: "kolibri", Value: "session", Path: "/"})
			_ = json.NewEncoder(w).Encode(map[string]any{"user_id": f.users[0].ID, "kind": []string{"admin"}, "facility_id": other})
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c, _ := NewClient(srv.URL, "svc", "pw", facility, srv.Client().Transport)
	if _, err := c.Classes(context.Background()); !errors.Is(err, errNotAuthorized) {
		t.Fatal(err)
	}
}

func TestSignInLaunch(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t)
	a := NewAdapter(c)
	created, err := a.CreateStudent(ctx, student)
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.LaunchStudent(ctx, providers.LaunchRequest{StudentID: created.ID, CourseID: class1, Options: providers.ProviderOptions{OptionBrowserOrigin: "http://127.0.0.1:8000/"}})
	if err != nil || got.SignIn == nil {
		t.Fatal(got, err)
	}
	if got.URL != "http://127.0.0.1:8000/learn/#/home/classes/"+class1 || got.SignIn.Action != "http://127.0.0.1:8000/api/auth/session/" {
		t.Fatal(got.URL, got.SignIn.Action)
	}
	var mine *fakeUser
	for _, u := range f.users {
		if u.ID == created.ID {
			mine = u
		}
	}
	fields := got.SignIn.Fields
	if fields["username"] != "ue42" || fields["facility"] != facility || fields["password"] == "" || fields["password"] != mine.Password {
		t.Fatal("the form must carry the account's new password", fields)
	}
	// The next launch replaces the password; until then the session the
	// form started keeps working.
	used := fields["password"]
	again, err := a.LaunchStudent(ctx, providers.LaunchRequest{StudentID: created.ID, Options: providers.ProviderOptions{OptionBrowserOrigin: "https://kolibri.example"}})
	if err != nil || again.SignIn.Fields["password"] == used || mine.Password != again.SignIn.Fields["password"] || again.URL != "https://kolibri.example/learn/#/home" {
		t.Fatal(again, err)
	}
	// The service's own account, a bad address and bad IDs are refused.
	for _, bad := range []providers.LaunchRequest{
		{StudentID: f.users[0].ID, Options: providers.ProviderOptions{OptionBrowserOrigin: "https://kolibri.example"}},
		{StudentID: created.ID, Options: providers.ProviderOptions{OptionBrowserOrigin: "https://kolibri.example/sub"}},
		{StudentID: created.ID, CourseID: "../x", Options: providers.ProviderOptions{OptionBrowserOrigin: "https://kolibri.example"}},
	} {
		if _, err := a.LaunchStudent(ctx, bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestAdapterUnconfigured(t *testing.T) {
	a := NewAdapter(nil)
	if len(a.SupportedOperations()) != 0 {
		t.Fatal("unconfigured adapter advertises operations")
	}
	if _, err := a.CreateStudent(context.Background(), student); !errors.Is(err, providers.ErrNotImplemented) {
		t.Fatal(err)
	}
}

// dashed is id as Provider Platforms saved it.
func dashed(id string) string {
	return id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
}

var oldStudent = providers.StudentRequest{ExternalID: identity, UserNumber: "42", Username: "lilly.gislason"}

func TestAdoptStudent(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t)
	old := f.add(&fakeUser{Username: "lilly.gislason", IDNumber: "42", Password: "NOT_SPECIFIED"})
	// Before it is taken over, the connector refuses the account.
	if _, err := c.Enroll(ctx, class1, old.ID); err == nil {
		t.Fatal("enrolled an account UnlockEd hasn't taken over")
	}
	got, err := c.AdoptStudent(ctx, dashed(old.ID), oldStudent)
	if err != nil || got.ID != old.ID {
		t.Fatal(got, err)
	}
	if old.IDNumber != "unlocked:"+identity || old.Username != "lilly.gislason" {
		t.Fatalf("adopted %+v", old)
	}
	if again, err := c.AdoptStudent(ctx, old.ID, oldStudent); err != nil || again.ID != old.ID {
		t.Fatal("adopting again:", again, err)
	}
	if _, err := c.Enroll(ctx, class1, old.ID); err != nil {
		t.Fatal(err)
	}
	launch, err := NewAdapter(c).LaunchStudent(ctx, providers.LaunchRequest{StudentID: old.ID, Options: providers.ProviderOptions{OptionBrowserOrigin: "https://kolibri.example"}})
	if err != nil || launch.SignIn.Fields["username"] != "lilly.gislason" || launch.SignIn.Fields["password"] != old.Password {
		t.Fatal(launch, err)
	}
	// Creating the resident's account finds the adopted one.
	if created, err := c.CreateStudent(ctx, providers.StudentRequest{ExternalID: identity, UserNumber: "42", FirstName: "Lilly"}); err != nil || created.ID != old.ID {
		t.Fatal(created, err)
	}
	if f.csrfMissing != 0 {
		t.Fatalf("%d writes without CSRF token", f.csrfMissing)
	}
}

func TestAdoptStudentRefusesAnotherResidentsAccount(t *testing.T) {
	for name, u := range map[string]*fakeUser{
		"other user number": {Username: "lilly.gislason", IDNumber: "43"},
		"other username":    {Username: "someone.else", IDNumber: "42"},
		"no identifier":     {Username: "lilly.gislason"},
		"other marker":      {Username: "lilly.gislason", IDNumber: "unlocked:1b9d3c1e-6a0f-4c1a-9a55-2f5f8f9b7e21"},
		"other facility":    {Username: "lilly.gislason", IDNumber: "42", Facility: other},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := setup(t)
			idNumber := u.IDNumber
			f.add(u)
			_, err := c.AdoptStudent(context.Background(), dashed(u.ID), oldStudent)
			if !errors.Is(err, providers.ErrAccountNotResidents) {
				t.Fatal(err)
			}
			if u.IDNumber != idNumber {
				t.Fatal("changed the account", u.IDNumber)
			}
		})
	}
	// An account that already carries the resident's marker is another
	// account of theirs.
	f, c := setup(t)
	old := f.add(&fakeUser{Username: "lilly.gislason", IDNumber: "42"})
	f.add(&fakeUser{Username: "ue42", IDNumber: "unlocked:" + identity})
	if _, err := c.AdoptStudent(context.Background(), dashed(old.ID), oldStudent); err == nil || old.IDNumber != "42" {
		t.Fatal("adopted a second account", err)
	}
}

func TestAdoptStudentRefusesNonLearners(t *testing.T) {
	for name, u := range map[string]*fakeUser{
		"coach":     {Username: "lilly.gislason", IDNumber: "42", Roles: []string{"coach"}},
		"admin":     {Username: "lilly.gislason", IDNumber: "42", Roles: []string{"admin"}},
		"superuser": {Username: "lilly.gislason", IDNumber: "42", Superuser: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := setup(t)
			f.add(u)
			if _, err := c.AdoptStudent(context.Background(), dashed(u.ID), oldStudent); !errors.Is(err, providers.ErrAccountNotLearner) || u.IDNumber != "42" {
				t.Fatal(err, u.IDNumber)
			}
		})
	}
	f, c := setup(t)
	svc := f.users[0]
	r := oldStudent
	r.Username = "svc"
	if _, err := c.AdoptStudent(context.Background(), dashed(svc.ID), r); !errors.Is(err, providers.ErrAccountNotLearner) {
		t.Fatal("the service's own account:", err)
	}
	for name, bad := range map[string]string{"short": "abc", "not hex": dashed(strings.Repeat("z", 32))} {
		if _, err := c.AdoptStudent(context.Background(), bad, oldStudent); err == nil {
			t.Error(name, "accepted")
		}
	}
}

// TestSuspendingTheLastClassSignsTheResidentOut checks that removing a
// resident from their last class replaces the launch's password, which
// signs them out of Kolibri, while removing one of several leaves it.
func TestSuspendingTheLastClassSignsTheResidentOut(t *testing.T) {
	f, c := setup(t)
	ctx := context.Background()
	const class3 = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
	f.classes[class3] = facility
	u, err := c.CreateStudent(ctx, student)
	if err != nil {
		t.Fatal(err)
	}
	for _, class := range []string{class1, class3} {
		if _, err := c.Enroll(ctx, class, u.ID); err != nil {
			t.Fatal(err)
		}
	}
	// A learner group isn't a class.
	f.members[f.id()] = [2]string{u.ID, "g1g1g1g1g1g1g1g1g1g1g1g1g1g1g1g1"}
	launch, err := NewAdapter(c).LaunchStudent(ctx, providers.LaunchRequest{StudentID: u.ID, CourseID: class1, Options: providers.ProviderOptions{OptionBrowserOrigin: "https://kolibri.example"}})
	if err != nil {
		t.Fatal(err)
	}
	password := func() string {
		for _, x := range f.users {
			if x.ID == u.ID {
				return x.Password
			}
		}
		t.Fatal("no account")
		return ""
	}
	if password() != launch.SignIn.Fields["password"] {
		t.Fatal("launch password not set")
	}
	if _, err := c.Unenroll(ctx, class1, u.ID); err != nil || password() != launch.SignIn.Fields["password"] {
		t.Fatal("signed out while still in a class", err)
	}
	// When the sign-out fails, the last class stays, so the retry still
	// lists it and signs them out.
	f.failPassword = true
	if _, err := c.Unenroll(ctx, class3, u.ID); err == nil || password() != launch.SignIn.Fields["password"] {
		t.Fatal("removal succeeded without signing out", err)
	}
	if list, err := c.Enrollments(ctx, class3); err != nil || len(list) != 1 {
		t.Fatal("last class removed before the sign-out", list, err)
	}
	f.failPassword = false
	if _, err := c.Unenroll(ctx, class3, u.ID); err != nil || password() == launch.SignIn.Fields["password"] {
		t.Fatal("launch password still works with no class left", err)
	}
	if list, err := c.Enrollments(ctx, class3); err != nil || len(list) != 0 {
		t.Fatal("last class not removed", list, err)
	}
	// A retry finds no membership and leaves them signed out.
	if _, err := c.Unenroll(ctx, class3, u.ID); err != nil {
		t.Fatal(err)
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("dial tcp 10.0.0.7:8448 for %s: connection refused", r.URL)
}

// TestCheckSetupHidesNetworkErrors checks the connection test saves its own
// message when Kolibri can't be reached, not the network error, which names
// Kolibri's internal address.
func TestCheckSetupHidesNetworkErrors(t *testing.T) {
	c, err := NewClient("https://kolibri.internal:8448", "svc", "pw", facility, failingTransport{})
	if err != nil {
		t.Fatal(err)
	}
	checks := c.CheckSetup(context.Background())
	if len(checks) != 1 || checks[0].Status != "fail" || checks[0].Message != "Kolibri connection failed" {
		t.Fatalf("%+v", checks)
	}
}
