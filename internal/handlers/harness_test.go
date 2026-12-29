package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	_ "github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

var dbCounter atomic.Int64

// testDB returns a fresh migrated database: the provider role's pool, its
// lock pool and the owner's connection.
func testDB(t *testing.T) (*gorm.DB, *sql.DB, *sql.DB) {
	t.Helper()
	admin := os.Getenv("PLATFORM_PROVIDER_TEST_DSN")
	if admin == "" {
		t.Skip("PLATFORM_PROVIDER_TEST_DSN not set")
	}
	ctx := context.Background()
	root, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	name := fmt.Sprintf("handlers_test_%d_%d", os.Getpid(), dbCounter.Add(1))
	if _, err := root.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()
	raw, err := database.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{
		`CREATE TABLE public.facilities (id serial PRIMARY KEY, name text NOT NULL, timezone text NOT NULL DEFAULT 'America/Chicago', deleted_at timestamptz)`,
		`CREATE TABLE public.users (id serial PRIMARY KEY, username text NOT NULL, name_first text NOT NULL, name_last text NOT NULL, email text NOT NULL DEFAULT '', role text NOT NULL, kratos_id text, facility_id int, doc_id text, deactivated_at timestamp, deleted_at timestamptz)`,
		// Stand-ins for core's tables in public, which migration 00001 moves
		// into the provider schema.
		`CREATE TABLE public.provider_platforms (id serial PRIMARY KEY, created_at timestamptz, updated_at timestamptz, deleted_at timestamptz, type varchar(100), name varchar(255), account_id varchar(64), access_key varchar(255), base_url varchar(255), state varchar(100), external_auth_provider_id varchar(128), create_user_id integer REFERENCES public.users(id), update_user_id integer REFERENCES public.users(id))`,
		`CREATE TABLE public.provider_user_mappings (id serial PRIMARY KEY, created_at timestamptz, updated_at timestamptz, deleted_at timestamptz, user_id integer NOT NULL REFERENCES public.users(id), provider_platform_id integer NOT NULL REFERENCES public.provider_platforms(id), external_user_id varchar(255) NOT NULL, external_username varchar(255) NOT NULL, authentication_provider_status varchar(255) NOT NULL DEFAULT 'none', external_login_id varchar(255), create_user_id integer REFERENCES public.users(id), update_user_id integer REFERENCES public.users(id))`,
		`CREATE TABLE public.oidc_clients (id serial PRIMARY KEY, created_at timestamptz, updated_at timestamptz, deleted_at timestamptz, provider_platform_id integer REFERENCES public.provider_platforms(id), client_id varchar(255), client_name varchar(255), client_secret varchar(255), redirect_uris varchar(255), scopes varchar(255), create_user_id integer REFERENCES public.users(id), update_user_id integer REFERENCES public.users(id))`,
		`CREATE TABLE public.courses (id serial PRIMARY KEY)`,
		`CREATE TABLE public.user_enrollments (id serial PRIMARY KEY)`,
		`CREATE TABLE public.milestones (id serial PRIMARY KEY)`,
		`CREATE TABLE public.outcomes (id serial PRIMARY KEY)`,
		`CREATE TABLE public.activities (id serial PRIMARY KEY)`,
		`CREATE TABLE public.user_course_activity_totals (id serial PRIMARY KEY)`,
		`CREATE TABLE public.cron_jobs (id serial PRIMARY KEY)`,
		`CREATE TABLE public.runnable_tasks (id serial PRIMARY KEY)`,
		`CREATE PROCEDURE public.insert_daily_activity_canvas() LANGUAGE sql AS 'SELECT 1'`,
		`CREATE PROCEDURE public.insert_daily_activity_brightspace() LANGUAGE sql AS 'SELECT 1'`,
		`CREATE PROCEDURE public.insert_daily_activity_kolibri() LANGUAGE sql AS 'SELECT 1'`,
	} {
		if _, err := raw.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	gdb, err := database.OpenAs(ctx, dsn, database.Role)
	if err != nil {
		t.Fatal(err)
	}
	locks, err := database.OpenLocks(ctx, dsn, database.Role)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s, err := gdb.DB(); err == nil {
			_ = s.Close()
		}
		_ = locks.Close()
		_ = raw.Close()
		_, _ = root.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	return gdb, locks, raw
}

// coreExec runs SQL as the database owner, for fixtures in core's tables.
func coreExec(t *testing.T, owner *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := owner.Exec(q, args...); err != nil {
		t.Fatal(q, err)
	}
}

// fakePlatform is an in-memory platform registered only by these tests.
type fakePlatform struct {
	providers.Unimplemented
	mu          sync.Mutex
	ops         []providers.Operation
	courses     []providers.Course
	enrollments []providers.Enrollment
	students    map[string]string // external ID → platform user ID
	// roles is each enrollment's role, from the restriction reference it
	// was made under. Like Canvas, making one under another role active
	// concludes it ("completed", no longer listed) and enrolls again.
	roles      map[string]string
	created    int
	changes    int
	failEnroll bool
	failCreate bool
	// drift is what RestrictionsChanged reports as changed on the platform.
	drift      []string
	failChange bool
	// failChangeFor fails state changes to this one enrollment only.
	failChangeFor string
	loseReply     bool
	launchURL     string
	progress      providers.LearningProgress
	restriction   providers.RestrictionResult
	// duringApply, when set, runs while the platform applies restrictions.
	duringApply func()
	// duringList, when set, runs while the platform lists enrollments.
	duringList func()
	// duringCall, when set, runs as the platform creates a student, lists
	// courses or enrollments, or creates or changes an enrollment.
	duringCall  func(providers.Operation)
	lastEnroll  providers.EnrollmentRequest
	nextID      int
	lastSetup   providers.SetupRequest
	lastStudent providers.StudentRequest
	lastLaunch  providers.LaunchRequest
	signIn      *providers.SignInForm
	// duringCheck, when set, runs while a connection test is in progress.
	duringCheck func(context.Context)
	// wrapped, when set, is the connector the registry opens in its place:
	// the fake with another connector interface added.
	wrapped providers.Connector
}

func newFakePlatform() *fakePlatform {
	return &fakePlatform{
		ops: []providers.Operation{
			providers.OpCheckConfiguration, providers.OpCreateStudent, providers.OpListCourses, providers.OpListEnrollments,
			providers.OpCreateEnrollment, providers.OpChangeEnrollmentState, providers.OpLaunchStudent, providers.OpReadProgress,
			providers.OpApplyRestrictions,
		},
		courses:   []providers.Course{{ID: "5", Name: "Carpentry"}, {ID: "6", Name: "Welding"}},
		students:  map[string]string{},
		roles:     map[string]string{},
		launchURL: "https://platform.example.org/courses/5",
		nextID:    100,
	}
}

func (f *fakePlatform) during(op providers.Operation) {
	if f.duringCall != nil {
		f.duringCall(op)
	}
}

func (f *fakePlatform) SupportedOperations() []providers.Operation { return f.ops }

func (f *fakePlatform) CheckConfiguration(ctx context.Context, r providers.SetupRequest) ([]providers.SetupCheck, error) {
	f.mu.Lock()
	during := f.duringCheck
	f.mu.Unlock()
	if during != nil {
		during(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSetup = r
	return []providers.SetupCheck{{ID: "api", Label: "Platform API", Status: "pass", Message: "Reached"}}, nil
}

func (f *fakePlatform) CreateStudent(_ context.Context, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	f.during(providers.OpCreateStudent)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastStudent = r
	if f.failCreate {
		return providers.ProvisionedUser{}, errors.New("secret upstream create failure")
	}
	if id, ok := f.students[r.ExternalID]; ok {
		return providers.ProvisionedUser{ID: id}, nil
	}
	f.created++
	f.nextID++
	id := fmt.Sprint(f.nextID)
	f.students[r.ExternalID] = id
	return providers.ProvisionedUser{ID: id, LoginID: r.Username}, nil
}

func (f *fakePlatform) ListCourses(context.Context, providers.CourseQuery) ([]providers.Course, error) {
	f.during(providers.OpListCourses)
	return append([]providers.Course{}, f.courses...), nil
}

func (f *fakePlatform) ListEnrollments(_ context.Context, q providers.EnrollmentQuery) ([]providers.Enrollment, error) {
	f.during(providers.OpListEnrollments)
	if f.duringList != nil {
		f.duringList()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []providers.Enrollment{}
	for _, e := range f.enrollments {
		if e.CourseID == q.CourseID && e.State != "completed" && e.State != "deleted" {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakePlatform) CreateEnrollment(_ context.Context, r providers.EnrollmentRequest) (providers.Enrollment, error) {
	f.during(providers.OpCreateEnrollment)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEnroll = r
	if f.failEnroll {
		return providers.Enrollment{}, errors.New("upstream said: secret-token-123 rejected")
	}
	role := r.Options[RestrictionReferenceOption]
	for i, e := range f.enrollments {
		if e.StudentID == r.StudentID && e.CourseID == r.CourseID && e.State != "completed" && e.State != "deleted" {
			// Like Canvas: an invitation is replaced, an enrollment under
			// another role converted, and an inactive one reactivated.
			if e.State == "invited" {
				f.enrollments[i].State = "deleted"
				break
			}
			if f.convert(i, role) {
				break
			}
			f.enrollments[i].State = "active"
			return f.enrollments[i], nil
		}
	}
	return f.addEnrollment(r.StudentID, r.CourseID, role), nil
}

// convert concludes enrollment i when it was made under a role other than
// role, as the Canvas connector does before enrolling again.
func (f *fakePlatform) convert(i int, role string) bool {
	old := f.roles[f.enrollments[i].ID]
	if role == "" || old == "" || old == role {
		return false
	}
	f.enrollments[i].State = "completed"
	return true
}

func (f *fakePlatform) addEnrollment(student, course, role string) providers.Enrollment {
	f.nextID++
	e := providers.Enrollment{ID: fmt.Sprint(f.nextID), StudentID: student, CourseID: course, State: "active"}
	f.enrollments = append(f.enrollments, e)
	f.roles[e.ID] = role
	return e
}

func (f *fakePlatform) ChangeEnrollmentState(_ context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	f.during(providers.OpChangeEnrollmentState)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failChange || (f.failChangeFor != "" && r.EnrollmentID == f.failChangeFor) {
		return providers.Enrollment{}, errors.New("upstream offline")
	}
	role := ""
	if r.State == "active" {
		role = r.Options[RestrictionReferenceOption]
	}
	for i := range f.enrollments {
		if f.enrollments[i].ID == r.EnrollmentID && f.enrollments[i].StudentID == r.StudentID {
			if f.enrollments[i].State == "completed" {
				// A conversion cut short after concluding finishes; a
				// concluded enrollment is never reactivated.
				if role == "" || f.roles[r.EnrollmentID] == role {
					return providers.Enrollment{}, providers.ErrEnrollmentNotFound
				}
				f.changes++
				return f.addEnrollment(r.StudentID, r.CourseID, role), nil
			}
			if f.convert(i, role) {
				f.changes++
				if f.failEnroll {
					return providers.Enrollment{}, errors.New("upstream offline after concluding")
				}
				return f.addEnrollment(r.StudentID, r.CourseID, role), nil
			}
			f.enrollments[i].State = r.State
			f.changes++
			if f.loseReply {
				return providers.Enrollment{}, errors.New("response lost after change")
			}
			return f.enrollments[i], nil
		}
	}
	return providers.Enrollment{}, providers.ErrEnrollmentNotFound
}

func (f *fakePlatform) LaunchStudent(_ context.Context, r providers.LaunchRequest) (providers.LaunchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastLaunch = r
	return providers.LaunchResult{URL: f.launchURL, SignIn: f.signIn}, nil
}

func (f *fakePlatform) RestrictionsChanged(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drift, nil
}

func (f *fakePlatform) SignsInWithPassword() {}

func (f *fakePlatform) ReadProgress(context.Context, providers.LearningRecordQuery) (providers.LearningProgress, error) {
	return f.progress, nil
}

func (f *fakePlatform) ApplyRestrictions(context.Context, providers.RestrictionRequest) (providers.RestrictionResult, error) {
	if f.duringApply != nil {
		f.duringApply()
	}
	return f.restriction, nil
}

func (f *fakePlatform) state(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.enrollments {
		if e.ID == id {
			return e.State
		}
	}
	return ""
}

// fixture has facilities 1 and 2, platform 1 (canvas_oss), residents 101 and
// 102 at facility 1 and 103 at facility 2, and admins 9 (system) and 8
// (facility 1).
type fixture struct {
	t      *testing.T
	db     *gorm.DB
	owner  *sql.DB
	remote *fakePlatform
	h      http.Handler
	cfg    Config
}

const platformOrigin = "https://platform.example.org"

const testAppKey = "test-app-key"

func (f *fixture) setPlatform(id uint, changes map[string]any) {
	f.t.Helper()
	if err := f.db.Model(&models.Platform{}).Where("id = ?", id).Updates(changes).Error; err != nil {
		f.t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, locks, owner := testDB(t)
	coreExec(t, owner, "INSERT INTO public.facilities(id,name) VALUES (1,'BCF'),(2,'Potosi')")
	coreExec(t, owner, `INSERT INTO public.users(id,username,name_first,name_last,role,kratos_id,facility_id) VALUES
		(9,'central','Central','Office','system_admin','k-9',1),
		(8,'warden','Facility','Admin','facility_admin','k-8',1),
		(101,'residentone','Resident','One','student','k-101',1),
		(102,'residenttwo','Resident','Two','student','k-102',1),
		(103,'residentthree','Resident','Three','student','k-103',2)`)
	remote := newFakePlatform()
	registry, err := providers.NewRegistry(providers.Registration{
		Descriptor: providers.Descriptor{ID: "canvas_oss", Name: "Test connector", Status: providers.StatusAvailable, Operations: remote.ops},
		Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) {
			if remote.wrapped != nil {
				return remote.wrapped, nil
			}
			return remote, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Platforms 1 and 2, stored as Provider Platforms stored them.
	for _, p := range []models.Platform{
		{Type: providerplatforms.CanvasOSS, Name: "Demo Platform", BaseURL: platformOrigin, AccessKey: "secret-key", AccountID: "1", State: stateEnabled},
		{Type: providerplatforms.EssentialEd, Name: "Other Platform", BaseURL: "https://ee.example.org", AccessKey: "other-key", State: stateEnabled},
	} {
		key, err := encryptAccessKey(testAppKey, p.AccessKey)
		if err != nil {
			t.Fatal(err)
		}
		p.AccessKey = key
		if err := db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Token: "svc", Store: fakeStore{}, Registry: registry, DB: db, Locks: locks, AppKey: testAppKey, AllowedOrigins: []string{platformOrigin, "https://ee.example.org"}}
	return &fixture{t: t, db: db, owner: owner, remote: remote, h: Handler(cfg), cfg: cfg}
}

var (
	central     = &identity.Claims{UserID: 9, Role: users.SystemAdmin, FacilityID: 1}
	warden      = &identity.Claims{UserID: 8, Role: users.FacilityAdmin, FacilityID: 1}
	residentOne = &identity.Claims{UserID: 101, Role: users.Student, FacilityID: 1}
)

func (f *fixture) call(claims *identity.Claims, method, path string, body any) (int, string, json.RawMessage) {
	f.t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Authorization", "Bearer svc")
	if err := identity.SetClaimsHeader(req, claims); err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	var out struct {
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if w.Header().Get("Content-Type") == "application/json" {
		_ = json.Unmarshal(w.Body.Bytes(), &out)
	} else {
		out.Data = w.Body.Bytes()
	}
	return w.Code, out.Message, out.Data
}

func (f *fixture) raw(claims *identity.Claims, method, path string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer svc")
	if err := identity.SetClaimsHeader(req, claims); err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

func (f *fixture) ok(claims *identity.Claims, method, path string, body any) json.RawMessage {
	f.t.Helper()
	code, msg, data := f.call(claims, method, path, body)
	if code != http.StatusOK && code != http.StatusCreated {
		f.t.Fatalf("%s %s: %d %s", method, path, code, msg)
	}
	return data
}

func (f *fixture) refused(claims *identity.Claims, method, path string, body any, want string) {
	f.t.Helper()
	code, msg, _ := f.call(claims, method, path, body)
	if code == http.StatusOK || (want != "" && msg != want) {
		f.t.Fatalf("%s %s: got %d %q, want refusal %q", method, path, code, msg, want)
	}
}

// fieldRefused checks a form is refused with want as the error of each named
// field.
func (f *fixture) fieldRefused(claims *identity.Claims, method, path string, body any, want string, fields ...string) {
	f.t.Helper()
	code, _, data := f.call(claims, method, path, body)
	var out struct {
		FieldErrors map[string]string `json:"field_errors"`
	}
	_ = json.Unmarshal(data, &out)
	if code != http.StatusBadRequest {
		f.t.Fatalf("%s %s: got %d, want 400 with field errors", method, path, code)
	}
	for _, field := range fields {
		if out.FieldErrors[field] != want {
			f.t.Errorf("%s %s: %s error %q, want %q", method, path, field, out.FieldErrors[field], want)
		}
	}
}

func day(offset int) *time.Time {
	t := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, offset)
	return &t
}

// subscribe saves a subscription for platform 1 covering both facilities and
// returns a 2-seat allocation at facility 1.
func (f *fixture) subscribe(policy string, quantity int) uint {
	f.t.Helper()
	sub := map[string]any{
		"provider_id": 1, "product": "Courses", "quantity": quantity, "policy": policy,
		"customer_reference": "CUST-1", "contract_reference": "PO-1", "counting_rules": "one per resident",
		"reassignment_rules": "per term", "evidence_reference": "signed order", "vendor_confirmed": true,
		"verified_on": day(-1), "starts_at": day(-30), "ends_at": day(300), "covered_facility_ids": []uint{1, 2},
	}
	var saved models.Subscription
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/subscriptions", sub), &saved)
	var a models.Allocation
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/allocations", map[string]any{"provider_id": 1, "facility_id": 1, "quantity": 2, "enabled": true, "subscription_id": saved.ID}), &a)
	f.restricted(a.ID)
	return a.ID
}

// restricted records verified resident restrictions for allocation, which
// Canvas and Kolibri need before residents are enrolled or launch.
func (f *fixture) restricted(allocation uint) {
	f.t.Helper()
	now := time.Now()
	if err := f.db.Create(&models.ResidentPolicy{AllocationID: allocation, Discussions: "off", Revision: 1, RoleID: "student-restricted", Status: "verified", ActorID: 9, UpdatedAt: now, VerifiedAt: &now}).Error; err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) approve(course string) {
	f.t.Helper()
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/"+course+"/approval", map[string]string{"decision": "approved"})
}

func (f *fixture) enroll(user uint, course string) (int, string, json.RawMessage) {
	f.t.Helper()
	return f.call(warden, "POST", "/api/platform-provider/providers/1/enroll", map[string]any{"user_id": user, "course_id": course})
}

func (f *fixture) worker() *Worker { return NewWorker(f.cfg) }

func (f *fixture) count(table, where string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.db.Table(table).Where(where, args...).Count(&n).Error; err != nil {
		f.t.Fatal(err)
	}
	return n
}

type providersEnrollmentT = providers.Enrollment

func providersEnrollment(id, student, course, state string) providers.Enrollment {
	return providers.Enrollment{ID: id, StudentID: student, CourseID: course, State: state}
}

func providers_RestrictionResult(ref string, enforced, unsupported []string, verified bool) providers.RestrictionResult {
	return providers.RestrictionResult{Reference: ref, Enforced: enforced, Unsupported: unsupported, Verified: verified}
}

func providersProgress(available bool, completed, total *int) providers.LearningProgress {
	return providers.LearningProgress{Available: available, Completed: completed, Total: total}
}

func itoa(n uint) string { return fmt.Sprint(n) }

func (f *fakePlatform) Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: "canvas_oss", Name: "Test connector", Status: providers.StatusAvailable, Operations: f.ops}
}

func (f *fixture) link(provider, user uint, external string) {
	f.t.Helper()
	m := models.UserMapping{ProviderPlatformID: provider, UserID: user, ExternalUserID: external, ExternalUsername: fmt.Sprint("user-", user)}
	if err := f.db.Create(&m).Error; err != nil {
		f.t.Fatal(err)
	}
}
