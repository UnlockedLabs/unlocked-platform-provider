package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// signInPlatform creates a student's account at their first sign-in, like
// Essential Education.
type signInPlatform struct {
	*orgPlatform
	accounts map[string]string   // UnlockEd identity → account ID
	products map[string][]string // account ID → products
	inactive map[string]bool     // deactivated accounts
	changes  int                 // ChangeEnrollmentState calls
	// signInOnly are products the platform adds only at a sign-in.
	signInOnly map[string]bool
}

func (l *signInPlatform) signIn(identity, product string) string {
	id, ok := l.accounts[identity]
	if !ok {
		id = fmt.Sprint(4810000 + len(l.accounts) + 1)
		l.accounts[identity] = id
	}
	if !slices.Contains(l.products[id], product) {
		l.products[id] = append(l.products[id], product)
	}
	return id
}

func (l *signInPlatform) FindStudent(_ context.Context, identity string) (providers.User, bool, error) {
	id, ok := l.accounts[identity]
	return providers.User{ID: id, Username: identity + "@ee.unlockedlabs.org"}, ok, nil
}

func (l *signInPlatform) EnrollmentID(student, course string) string { return course + ":" + student }

func (l *signInPlatform) StudentEnrollments(_ context.Context, student string) ([]providers.Enrollment, error) {
	var out []providers.Enrollment
	for _, p := range l.products[student] {
		state := "active"
		if l.inactive[student] {
			state = "inactive"
		}
		out = append(out, providers.Enrollment{ID: l.EnrollmentID(student, p), StudentID: student, CourseID: p, State: state})
	}
	return out, nil
}

func (l *signInPlatform) ListEnrollments(ctx context.Context, q providers.EnrollmentQuery) ([]providers.Enrollment, error) {
	var out []providers.Enrollment
	for _, id := range l.accounts {
		list, _ := l.StudentEnrollments(ctx, id)
		for _, e := range list {
			if e.CourseID == q.CourseID {
				out = append(out, e)
			}
		}
	}
	return out, nil
}

func (l *signInPlatform) ChangeEnrollmentState(_ context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	l.changes++
	if _, ok := l.products[r.StudentID]; !ok {
		return providers.Enrollment{}, fmt.Errorf("no account %s", r.StudentID)
	}
	if r.State == "active" && l.signInOnly[r.CourseID] && !slices.Contains(l.products[r.StudentID], r.CourseID) {
		return providers.Enrollment{}, providers.ErrGrantedAtSignIn
	}
	if r.State != "active" && slices.ContainsFunc(l.products[r.StudentID], func(p string) bool { return p != r.CourseID && l.signInOnly[p] }) {
		// The remaining list would hold a product the API refuses.
		return providers.Enrollment{}, providers.ErrPlatformRefusedWithdrawal
	}
	if r.State == "active" {
		if !slices.Contains(l.products[r.StudentID], r.CourseID) {
			l.products[r.StudentID] = append(l.products[r.StudentID], r.CourseID)
		}
		l.inactive[r.StudentID] = false
	} else {
		l.products[r.StudentID] = slices.DeleteFunc(l.products[r.StudentID], func(p string) bool { return p == r.CourseID })
	}
	return providers.Enrollment{ID: l.EnrollmentID(r.StudentID, r.CourseID), StudentID: r.StudentID, CourseID: r.CourseID, State: r.State}, nil
}

func (l *signInPlatform) DeactivateStudent(_ context.Context, r providers.StudentRef) (providers.OperationResult, error) {
	l.changes++
	if _, ok := l.products[r.StudentID]; !ok {
		return providers.OperationResult{}, fmt.Errorf("no account %s", r.StudentID)
	}
	l.inactive[r.StudentID] = true
	return providers.OperationResult{Confirmed: true}, nil
}

func (l *signInPlatform) has(id, product string) bool {
	return slices.Contains(l.products[id], product)
}

// signInFixture registers signInPlatform as platform 2, with facility 1 in school
// 6592, two approved products and 5 seats.
func signInFixture(t *testing.T) (*fixture, *signInPlatform) {
	f, org := orgFixture(t)
	org.schools["6592"] = []providers.Course{{ID: "GED_ACADEMY", Name: "GED Academy"}, {ID: "WORK_ESSENTIALS", Name: "Work Essentials"}}
	remote := &signInPlatform{orgPlatform: org, accounts: map[string]string{}, products: map[string][]string{}, inactive: map[string]bool{}}
	registry, err := providers.NewRegistry(
		providers.Registration{Descriptor: providers.Descriptor{ID: "canvas_oss", Name: "Test connector", Status: providers.StatusAvailable, Operations: f.remote.ops},
			Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) { return f.remote, nil }},
		providers.Registration{Descriptor: providers.Descriptor{ID: "essential_ed", Name: "Test sign-in platform", Status: providers.StatusAvailable, Operations: org.ops},
			Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) { return remote, nil }},
	)
	if err != nil {
		t.Fatal(err)
	}
	if f.cfg.SAML, err = LoadOrCreateSAMLKey(context.Background(), database.NewDB(f.db, f.cfg.Locks), testAppKey); err != nil {
		t.Fatal(err)
	}
	f.cfg.Registry = registry
	f.cfg.AppURL = "https://unlocked.example"
	f.h = Handler(f.cfg)

	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6592"})
	for _, product := range []string{"GED_ACADEMY", "WORK_ESSENTIALS"} {
		f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/"+product+"/approval?facility_id=1", map[string]string{"decision": "approved"})
	}
	coreExec(t, f.owner, `INSERT INTO provider.platform_allocations(provider_id,facility_id,quantity,policy,enabled,actor_id) VALUES (2,1,5,'unverified',true,9)`)
	return f, remote
}

func (f *fixture) assignment(user uint, course string) models.CourseAssignment {
	f.t.Helper()
	var a models.CourseAssignment
	if err := f.db.Where("provider_id=2 AND facility_id=1 AND user_id=? AND course_id=?", user, course).First(&a).Error; err != nil {
		f.t.Fatal(user, course, err)
	}
	return a
}

func (f *fixture) drain() {
	w := f.worker()
	for w.ProcessOne(context.Background()) {
	}
}

const (
	enrollEE    = "/api/platform-provider/providers/2/enroll"
	launchGED   = "/api/platform-provider/providers/2/courses/GED_ACADEMY/launch"
	signInSetup = "/api/platform-provider/providers/2/saml"
)

func TestFirstSignInCreatesTheAccountAndLinksIt(t *testing.T) {
	f, remote := signInFixture(t)
	ged := map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"}

	// Enrolling needs student sign-in, which is how accounts are created.
	f.refused(warden, "POST", enrollEE, ged, "Set up student sign-in for this platform in Platform Setup before enrolling residents")
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})

	// A resident who has never signed in is enrolled without touching the
	// platform, and can launch.
	var req models.EnrollmentRequest
	_ = json.Unmarshal(f.ok(warden, "POST", enrollEE, ged), &req)
	if req.Status != "succeeded" || req.Message != "Enrolled. The resident's platform account and course access are created the first time they open the course from UnlockEd." {
		t.Fatal(req)
	}
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != database.ObservedAwaitingSignIn || a.EnrollmentID != "GED_ACADEMY:awaiting-sign-in:101" || a.Desired != "active" {
		t.Fatal(a)
	}
	if remote.changes != 0 || len(remote.accounts) != 0 || f.count("provider_user_mappings", "provider_platform_id=2") != 0 {
		t.Fatal("enrolling a resident who hasn't signed in changed the platform")
	}
	if rec := f.raw(residentOne, "GET", launchGED); rec.Code != http.StatusOK {
		t.Fatalf("awaiting resident can't launch: %d %s", rec.Code, rec.Body)
	}
	var mine struct {
		Courses []struct {
			CourseID string `json:"course_id"`
		} `json:"courses"`
	}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &mine)
	if len(mine.Courses) != 1 || mine.Courses[0].CourseID != "GED_ACADEMY" {
		t.Fatal("My Learning must list the course awaiting sign-in", mine)
	}

	// Until the resident signs in, the sweep leaves it waiting.
	f.worker().Sweep(context.Background())
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != database.ObservedAwaitingSignIn {
		t.Fatal(a)
	}

	// The first sign-in creates the account; the sweep links it and
	// confirms the course.
	account := remote.signIn("k-101", "GED_ACADEMY")
	f.worker().Sweep(context.Background())
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != "active" || a.EnrollmentID != "GED_ACADEMY:"+account {
		t.Fatal(a)
	}
	var link models.UserMapping
	if f.db.Where("provider_platform_id=2 AND user_id=101").First(&link).Error != nil || link.ExternalUserID != account || link.ExternalLoginID == nil || *link.ExternalLoginID != "k-101@ee.unlockedlabs.org" {
		t.Fatal(link)
	}
	if f.count("platform_course_events", "provider_id=2 AND user_id=101 AND action='sign_in_verified'") != 1 {
		t.Fatal("confirmation not recorded")
	}

	// With an account, the next product is added to it directly.
	_ = json.Unmarshal(f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "WORK_ESSENTIALS"}), &req)
	if req.Message != "Enrollment verified on the platform" || !remote.has(account, "WORK_ESSENTIALS") || !remote.has(account, "GED_ACADEMY") {
		t.Fatal(req, remote.products)
	}
	if a := f.assignment(101, "WORK_ESSENTIALS"); a.Observed != "active" || a.EnrollmentID != "WORK_ESSENTIALS:"+account {
		t.Fatal(a)
	}

	// Ending access removes the resident's products from their account.
	f.ok(warden, "POST", "/api/platform-provider/providers/2/residents/101/end-access", map[string]any{})
	if len(remote.products[account]) != 0 {
		t.Fatal("products remain", remote.products[account])
	}
	if f.count("platform_course_assignments", "provider_id=2 AND user_id=101 AND (desired<>'inactive' OR observed<>'inactive')") != 0 {
		t.Fatal("assignments not closed")
	}
	f.refused(residentOne, "GET", launchGED, nil, "This course has not been approved and assigned to you")
}

func TestResidentWhoNeverSignedInLeavesNothingBehind(t *testing.T) {
	f, remote := signInFixture(t)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 102, "course_id": "GED_ACADEMY"})

	f.ok(warden, "POST", "/api/platform-provider/providers/2/residents/102/end-access", map[string]any{})
	if a := f.assignment(102, "GED_ACADEMY"); a.Desired != "inactive" || a.Observed != "inactive" {
		t.Fatal(a)
	}
	if remote.changes != 0 || f.count("provider_user_mappings", "provider_platform_id=2") != 0 {
		t.Fatal("the platform was changed for a resident without an account")
	}
	var seat models.Seat
	f.db.Joins("JOIN provider.platform_allocations al ON al.id=platform_seat_assignments.allocation_id").Where("al.provider_id=2 AND platform_seat_assignments.user_id=102").First(&seat)
	// The seat gave no access, so it's free again whatever the policy.
	if seat.Status != "released" {
		t.Fatal("seat not released", seat)
	}
}

func TestWithdrawingAndResumingACourseAwaitingSignIn(t *testing.T) {
	f, remote := signInFixture(t)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	ged := "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1"

	// Resident One has signed in; Resident Two hasn't.
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 102, "course_id": "GED_ACADEMY"})
	account := remote.signIn("k-101", "GED_ACADEMY")

	// Withdrawing the course removes it from the account that exists, and
	// closes the one that was never created.
	f.ok(warden, "PATCH", ged, map[string]string{"decision": "withdrawn"})
	f.drain()
	if remote.has(account, "GED_ACADEMY") {
		t.Fatal("product not removed", remote.products)
	}
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != "inactive" || a.EnrollmentID != "GED_ACADEMY:"+account {
		t.Fatal(a)
	}
	if a := f.assignment(102, "GED_ACADEMY"); a.Observed != "inactive" || a.Desired != "inactive" {
		t.Fatal(a)
	}
	if n := f.count("platform_course_operations", "provider_id=2 AND status<>'confirmed'"); n != 0 {
		var ops []models.CourseOperation
		f.db.Where("provider_id=2").Find(&ops)
		t.Fatal("withdrawal not confirmed", ops)
	}

	// Approving again and resuming restores each the same way.
	f.ok(warden, "PATCH", ged, map[string]string{"decision": "approved"})
	f.ok(warden, "POST", "/api/platform-provider/providers/2/courses/GED_ACADEMY/resume/101?facility_id=1", map[string]any{})
	f.ok(warden, "POST", "/api/platform-provider/providers/2/courses/GED_ACADEMY/resume/102?facility_id=1", map[string]any{})
	f.drain()
	if !remote.has(account, "GED_ACADEMY") {
		t.Fatal("product not restored", remote.products)
	}
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != "active" || a.Desired != "active" {
		t.Fatal(a)
	}
	if a := f.assignment(102, "GED_ACADEMY"); a.Observed != database.ObservedAwaitingSignIn || a.Desired != "active" {
		t.Fatal(a)
	}
	if _, ok := remote.accounts["k-102"]; ok {
		t.Fatal("an account was created for a resident who never signed in")
	}
}

func TestSAMLPlatformSetupChecksItsSignIn(t *testing.T) {
	f, _ := signInFixture(t)
	check := func() providers.SetupCheck {
		t.Helper()
		var out struct {
			Checks []providers.SetupCheck `json:"checks"`
		}
		_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/subscriptions/test", map[string]any{"provider_id": 2, "product": "Connection check", "quantity": 0, "policy": "unverified", "covered_facility_ids": []uint{}}), &out)
		for _, c := range out.Checks {
			if c.ID == "sso_registration" {
				return c
			}
		}
		t.Fatal(out.Checks)
		return providers.SetupCheck{}
	}
	if c := check(); c.Status != "fail" || c.Label != signInCheckLabel {
		t.Fatal(c)
	}
	f.ok(central, "PUT", "/api/platform-provider/providers/2/saml", map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	if c := check(); c.Status != "pass" {
		t.Fatal(c)
	}
}

// TestCourseOnlyASignInCanAdd checks that such a course waits for an
// existing account's next sign-in under its real enrollment ID.
func TestCourseOnlyASignInCanAdd(t *testing.T) {
	f, remote := signInFixture(t)
	remote.schools["6592"] = append(remote.schools["6592"], providers.Course{ID: "TABE1314_PRACTICE_ACADEMY", Name: "TABE Practice"})
	remote.signInOnly = map[string]bool{"TABE1314_PRACTICE_ACADEMY": true}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/TABE1314_PRACTICE_ACADEMY/approval?facility_id=1", map[string]string{"decision": "approved"})
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"})
	account := remote.signIn("k-101", "GED_ACADEMY")
	f.worker().Sweep(context.Background())

	var req models.EnrollmentRequest
	_ = json.Unmarshal(f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "TABE1314_PRACTICE_ACADEMY"}), &req)
	if req.Status != "succeeded" || req.Message != "Enrolled. The platform adds this course to the resident's account the next time they open a course on it from UnlockEd." {
		t.Fatal(req)
	}
	if a := f.assignment(101, "TABE1314_PRACTICE_ACADEMY"); a.Observed != database.ObservedAwaitingSignIn || a.EnrollmentID != "TABE1314_PRACTICE_ACADEMY:"+account || a.Desired != "active" {
		t.Fatal(a)
	}
	if remote.has(account, "TABE1314_PRACTICE_ACADEMY") {
		t.Fatal("the platform was given a course it only adds at sign-in")
	}
	var mine struct {
		Courses []struct {
			CourseID    string `json:"course_id"`
			LaunchReady bool   `json:"launch_ready"`
		} `json:"courses"`
	}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &mine)
	if len(mine.Courses) != 2 || !mine.Courses[0].LaunchReady || !mine.Courses[1].LaunchReady {
		t.Fatal("both courses must be listed and launchable", mine)
	}
	f.worker().Sweep(context.Background())
	if a := f.assignment(101, "TABE1314_PRACTICE_ACADEMY"); a.Observed != database.ObservedAwaitingSignIn {
		t.Fatal("confirmed before the sign-in", a)
	}
	remote.signIn("k-101", "TABE1314_PRACTICE_ACADEMY")
	f.worker().Sweep(context.Background())
	if a := f.assignment(101, "TABE1314_PRACTICE_ACADEMY"); a.Observed != "active" || a.EnrollmentID != "TABE1314_PRACTICE_ACADEMY:"+account {
		t.Fatal(a)
	}

	// The platform now refuses to remove GED Academy alone (the list left
	// would hold the practice product). Without account deactivation, ending
	// access holds the seat and says why; with it, the account is switched
	// off in one change and access ends.
	f.refused(warden, "POST", "/api/platform-provider/providers/2/residents/101/end-access", map[string]any{}, msgEndAccessRefused)
	if f.count("platform_seat_assignments", "user_id=101 AND status='ending'") != 1 || remote.inactive[account] {
		t.Fatal("access ended without the platform confirming it")
	}
	remote.ops = append(remote.ops, providers.OpDeactivateStudent)
	f.ok(warden, "POST", "/api/platform-provider/providers/2/residents/101/end-access", map[string]any{})
	if !remote.inactive[account] || f.count("platform_seat_assignments", "user_id=101 AND status IN ('consumed','released')") != 1 {
		t.Fatal("account not switched off or seat not closed", remote.inactive)
	}
	if f.count("platform_course_assignments", "provider_id=2 AND user_id=101 AND (desired<>'inactive' OR observed<>'inactive')") != 0 {
		t.Fatal("assignments not closed")
	}
	f.refused(residentOne, "GET", launchGED, nil, "This course has not been approved and assigned to you")
}

// TestOneResidentsSignInFailureHoldsUpNoOneElse checks a resident whose
// sign-in can't be confirmed, here because they have two account links,
// doesn't stop the sweep confirming others or a withdrawal of the course.
func TestOneResidentsSignInFailureHoldsUpNoOneElse(t *testing.T) {
	f, remote := signInFixture(t)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 102, "course_id": "GED_ACADEMY"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"})
	for _, id := range []string{"x1", "x2"} {
		coreExec(t, f.owner, `INSERT INTO provider.provider_user_mappings(user_id,provider_platform_id,external_user_id,external_username) VALUES (102,2,$1,$1)`, id)
	}
	account := remote.signIn("k-101", "GED_ACADEMY")
	f.worker().Sweep(context.Background())
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != "active" || a.EnrollmentID != "GED_ACADEMY:"+account {
		t.Fatal("another resident's failure stopped this sign-in being confirmed", a)
	}
	// A withdrawal still ends the access of everyone it can check. The
	// resident whose sign-in couldn't be checked may have signed in, so
	// their course stays awaiting, not marked ended, and the withdrawal
	// fails to be retried.
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != "inactive" {
		t.Fatal("another resident's failure stopped this withdrawal", a)
	}
	if a := f.assignment(102, "GED_ACADEMY"); a.Observed != database.ObservedAwaitingSignIn {
		t.Fatal("an unchecked resident's course was marked ended", a)
	}
	var op models.CourseOperation
	f.db.Where("action='suspend' AND provider_id=2").Take(&op)
	if op.Status != "failed" || !strings.Contains(op.Message, "couldn't be checked") {
		t.Fatalf("withdrawal didn't report the unchecked resident: %+v", op)
	}
	// Once the resident's links are fixed, a retry finishes it.
	coreExec(t, f.owner, `DELETE FROM provider.provider_user_mappings WHERE user_id=102 AND external_user_id='x2'`)
	f.ok(warden, "POST", "/api/platform-provider/providers/2/operations/"+itoa(op.ID)+"/retry?facility_id=1", nil)
	f.worker().ProcessOne(context.Background())
	f.db.Where("id=?", op.ID).Take(&op)
	if op.Status != "confirmed" {
		t.Fatalf("retry didn't finish the withdrawal: %+v", op)
	}
}

// TestUncheckedSignInFailsOnlyItsOwnCourse checks a resident whose sign-in
// can't be checked holds up only the withdrawal of a course they're waiting
// on, not another course's at the same facility.
func TestUncheckedSignInFailsOnlyItsOwnCourse(t *testing.T) {
	f, _ := signInFixture(t)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 102, "course_id": "GED_ACADEMY"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "WORK_ESSENTIALS"})
	for _, id := range []string{"x1", "x2"} {
		coreExec(t, f.owner, `INSERT INTO provider.provider_user_mappings(user_id,provider_platform_id,external_user_id,external_username) VALUES (102,2,$1,$1)`, id)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/WORK_ESSENTIALS/approval?facility_id=1", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend' AND provider_id=2 AND course_id='WORK_ESSENTIALS'").Take(&op)
	if op.Status != "confirmed" {
		t.Fatalf("another course's unchecked resident failed this withdrawal: %+v", op)
	}
}

// refusingAccount sets up Resident One signed in with GED Academy and a
// practice product the platform adds only at sign-in, which the facility
// hasn't approved, on a platform that can switch accounts off.
func refusingAccount(t *testing.T) (*fixture, *signInPlatform, string) {
	f, remote := signInFixture(t)
	remote.signInOnly = map[string]bool{"TABE1314_PRACTICE_ACADEMY": true}
	remote.ops = append(remote.ops, providers.OpDeactivateStudent)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"})
	account := remote.signIn("k-101", "GED_ACADEMY")
	remote.signIn("k-101", "TABE1314_PRACTICE_ACADEMY")
	f.worker().Sweep(context.Background())
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != "active" {
		t.Fatal(a)
	}
	return f, remote, account
}

// TestEndAccessKeepsAnAccountAnotherFacilityStillUses checks that ending a
// resident's access at one facility removes that facility's course but
// doesn't switch off an account another facility still has a course on.
func TestEndAccessKeepsAnAccountAnotherFacilityStillUses(t *testing.T) {
	f, remote := signInFixture(t)
	remote.ops = append(remote.ops, providers.OpDeactivateStudent)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"})
	account := remote.signIn("k-101", "GED_ACADEMY")
	f.worker().Sweep(context.Background())
	// Facility 2 has its own course on the same account.
	remote.signIn("k-101", "WORK_ESSENTIALS")
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed,updated_at) VALUES (2,2,'WORK_ESSENTIALS',101,$1,'active','active',now())`, remote.EnrollmentID(account, "WORK_ESSENTIALS"))

	f.ok(warden, "POST", "/api/platform-provider/providers/2/residents/101/end-access", map[string]any{})
	if remote.inactive[account] {
		t.Fatal("switched off an account facility 2 still uses")
	}
	if remote.has(account, "GED_ACADEMY") || !remote.has(account, "WORK_ESSENTIALS") {
		t.Fatal(remote.products[account])
	}
	if f.count("platform_seat_assignments", "user_id=101 AND status IN ('consumed','released')") != 1 {
		t.Fatal("seat not closed")
	}
}

// TestEndAccessKeepsAnAccountAnotherFacilityIsWaitingOn checks that an
// account isn't switched off while another facility's course on it still
// waits for the resident's sign-in: that course isn't on the account yet.
func TestEndAccessKeepsAnAccountAnotherFacilityIsWaitingOn(t *testing.T) {
	f, remote := signInFixture(t)
	remote.ops = append(remote.ops, providers.OpDeactivateStudent)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"})
	account := remote.signIn("k-101", "GED_ACADEMY")
	f.worker().Sweep(context.Background())
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed,updated_at) VALUES (2,2,'WORK_ESSENTIALS',101,'WORK_ESSENTIALS:awaiting-sign-in:101','active',$1,now())`, database.ObservedAwaitingSignIn)

	f.ok(warden, "POST", "/api/platform-provider/providers/2/residents/101/end-access", map[string]any{})
	if remote.inactive[account] {
		t.Fatal("switched off an account facility 2 is waiting on")
	}
	if remote.has(account, "GED_ACADEMY") {
		t.Fatal(remote.products[account])
	}
}

// TestEndAccessSaysWhyEssentialEducationKeepsTheCourse checks that when
// another facility's course on the account is one only a sign-in can add,
// so Essential Education won't remove this facility's course on its own and
// the account can't be switched off, End access says so instead of
// reporting an unconfirmed change, and the seat stays assigned.
func TestEndAccessSaysWhyEssentialEducationKeepsTheCourse(t *testing.T) {
	f, remote := signInFixture(t)
	remote.signInOnly = map[string]bool{"TABE1314_PRACTICE_ACADEMY": true}
	remote.ops = append(remote.ops, providers.OpDeactivateStudent)
	f.ok(central, "PUT", signInSetup, map[string]string{"entity_id": "https://ee.example.org/saml", "acs_url": "https://ee.example.org/saml/acs"})
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "GED_ACADEMY"})
	account := remote.signIn("k-101", "GED_ACADEMY")
	f.worker().Sweep(context.Background())
	remote.signIn("k-101", "TABE1314_PRACTICE_ACADEMY")
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed,updated_at) VALUES (2,2,'TABE1314_PRACTICE_ACADEMY',101,$1,'active','active',now())`, remote.EnrollmentID(account, "TABE1314_PRACTICE_ACADEMY"))

	end := "/api/platform-provider/providers/2/residents/101/end-access"
	f.refused(warden, "POST", end, map[string]any{}, msgEndAccessRefusedElsewhere)
	if remote.inactive[account] || !remote.has(account, "GED_ACADEMY") || !remote.has(account, "TABE1314_PRACTICE_ACADEMY") {
		t.Fatal(remote.inactive[account], remote.products[account])
	}
	if f.count("platform_seat_assignments", "user_id=101 AND status='ending' AND end_error=?", msgEndAccessRefusedElsewhere) != 1 {
		t.Fatal("seat not left ending with the reason")
	}
}

// TestRefusedWithdrawalSwitchesOffAnAccountWithNothingElseApproved checks
// that when the platform won't remove a withdrawn course on its own and the
// account holds nothing else the facility approves, the account is switched
// off, as End access does, and that's recorded.
func TestRefusedWithdrawalSwitchesOffAnAccountWithNothingElseApproved(t *testing.T) {
	f, remote, account := refusingAccount(t)
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "withdrawn"})
	f.drain()
	if !remote.inactive[account] {
		t.Fatal("account not switched off")
	}
	if a := f.assignment(101, "GED_ACADEMY"); a.Observed != "inactive" || a.Desired != "inactive" {
		t.Fatal(a)
	}
	if f.count("platform_course_operations", "provider_id=2 AND course_id='GED_ACADEMY' AND status='confirmed'") != 1 {
		t.Fatal("withdrawal not confirmed")
	}
	if f.count("platform_course_events", "provider_id=2 AND user_id=101 AND course_id='GED_ACADEMY' AND action='platform_account_deactivated'") != 1 {
		t.Fatal("switching the account off not recorded")
	}
}

// TestRefusedWithdrawalFailsOnceWhileTheAccountKeepsApprovedCourses checks
// that a refused withdrawal from an account that still holds an approved
// course fails once, with no retries, telling staff what to do, and that
// ending the resident's access then closes it, so a deleted resident's links
// aren't kept forever by it.
func TestRefusedWithdrawalFailsOnceWhileTheAccountKeepsApprovedCourses(t *testing.T) {
	f, remote, account := refusingAccount(t)
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "WORK_ESSENTIALS"})
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "withdrawn"})
	f.drain()
	var op models.CourseOperation
	if err := f.db.Where("provider_id=2 AND course_id='GED_ACADEMY' AND action='suspend'").First(&op).Error; err != nil {
		t.Fatal(err)
	}
	want := "Essential Education won't remove this course while the resident has a course only a sign-in can add. End the resident's access, or ask Essential Education to remove the course."
	if op.Status != "failed" || op.Message != want || op.Attempts != 5 {
		t.Fatal(op)
	}
	if remote.inactive[account] || !remote.has(account, "GED_ACADEMY") || !remote.has(account, "WORK_ESSENTIALS") {
		t.Fatal("the account changed", remote.products, remote.inactive)
	}
	changes := remote.changes
	coreExec(t, f.owner, `UPDATE provider.platform_course_operations SET next_at=now() - interval '1 hour' WHERE id=$1`, op.ID)
	if f.worker().ProcessOne(context.Background()) || remote.changes != changes {
		t.Fatal("a refused withdrawal was retried")
	}

	// A resident's own suspension refused the same way is cancelled once
	// their access ends, which switches the account off, so a deleted
	// resident's account link can then go.
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_operations(operation_key,provider_id,facility_id,course_id,user_id,action,revision,actor_id,status,attempts,message,next_at) VALUES ('suspend/101/1',2,1,'GED_ACADEMY',101,'suspend',1,9,'failed',5,$1,now())`, want)
	coreExec(t, f.owner, "UPDATE public.users SET deleted_at=now() WHERE id=101")
	f.worker().EndDepartedAccess(context.Background())
	if !remote.inactive[account] || f.count("platform_seat_assignments", "user_id=101 AND status IN ('consumed','released')") != 1 {
		t.Fatal("access not ended", remote.inactive)
	}
	if f.count("platform_course_operations", "user_id=101 AND status='cancelled' AND message='Cancelled because the resident''s platform access ended'") != 1 {
		t.Fatal("the resident's refused suspension not cancelled")
	}
	if f.count("provider_user_mappings", "provider_platform_id=2 AND user_id=101 AND deleted_at IS NULL") != 0 {
		t.Fatal("deleted resident's link kept")
	}
}

// TestRefusedWithdrawalIsRetriedWhileEnrollmentsAreUnlinked checks that a
// refused withdrawal that also met an account nobody is linked to is
// retried, since linking that account lets a retry close it.
func TestRefusedWithdrawalIsRetriedWhileEnrollmentsAreUnlinked(t *testing.T) {
	f, remote, _ := refusingAccount(t)
	f.ok(warden, "POST", enrollEE, map[string]any{"user_id": 101, "course_id": "WORK_ESSENTIALS"})
	remote.signIn("k-nobody", "GED_ACADEMY")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	var op models.CourseOperation
	if err := f.db.Where("provider_id=2 AND course_id='GED_ACADEMY' AND action='suspend'").First(&op).Error; err != nil {
		t.Fatal(err)
	}
	if op.Status != "failed" || op.Attempts >= 5 || op.Unresolved != 1 {
		t.Fatalf("not left to retry: %+v", op)
	}
}
