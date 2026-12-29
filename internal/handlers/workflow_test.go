package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/users"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

func TestRoutesKeepTheOriginalAccessLevels(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"/api/platform-provider/subscriptions", "/api/platform-provider/allocations", "/api/platform-provider/launch-configs"} {
		if code, _, _ := f.call(warden, "GET", path, nil); code != http.StatusForbidden {
			t.Fatalf("facility admin reached central office route %s: %d", path, code)
		}
		if code, _, _ := f.call(central, "GET", path, nil); code != http.StatusOK {
			t.Fatalf("system admin refused %s: %d", path, code)
		}
	}
	for _, path := range []string{"/api/platform-provider/institution", "/api/platform-provider/providers/1/access"} {
		if code, _, _ := f.call(residentOne, "GET", path, nil); code != http.StatusForbidden {
			t.Fatalf("resident reached admin route %s: %d", path, code)
		}
	}
	f.refused(warden, "GET", "/api/platform-provider/my-learning", nil, "Resident access only")
}

func TestFacilityAdminCannotActOnAnotherFacility(t *testing.T) {
	f := newFixture(t)
	f.refused(warden, "GET", "/api/platform-provider/providers/1/access?facility_id=2", nil, "Facility is outside your scope")
	f.refused(warden, "GET", "/api/platform-provider/institution?facility_id=2", nil, "Facility is outside your scope")
	f.ok(central, "GET", "/api/platform-provider/providers/1/access?facility_id=2", nil)
	noFacility := &identity.Claims{UserID: 9, Role: users.SystemAdmin}
	f.refused(noFacility, "GET", "/api/platform-provider/providers/1/access", nil, "Select a facility")
}

func TestSubscriptionSharesPurchasedLimitAcrossInstitutions(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	var subs []models.Subscription
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/subscriptions", nil), &subs)
	if len(subs) != 1 || subs[0].Allocated != 2 || len(subs[0].CoveredFacilityIDs) != 2 {
		t.Fatalf("%+v", subs)
	}
	f.refused(central, "PUT", "/api/platform-provider/allocations", map[string]any{"provider_id": 1, "facility_id": 2, "quantity": 2, "subscription_id": subs[0].ID, "enabled": true},
		"Facility allocations would exceed the agreement's purchased quantity")
	// A covered institution must be given seats: zero is refused, available
	// or paused.
	for _, enabled := range []bool{true, false} {
		f.refused(central, "PUT", "/api/platform-provider/allocations", map[string]any{"provider_id": 1, "facility_id": 2, "quantity": 0, "subscription_id": subs[0].ID, "enabled": enabled},
			"Assign at least 1 seat to this facility")
	}
	f.ok(central, "PUT", "/api/platform-provider/allocations", map[string]any{"provider_id": 1, "facility_id": 2, "quantity": 1, "subscription_id": subs[0].ID, "enabled": true})
	sub := subs[0]
	sub.Quantity = 2
	f.refused(central, "PUT", "/api/platform-provider/subscriptions", sub, "Purchased quantity cannot be smaller than the total facility allocations, including disabled allocations")
}

func TestSubscriptionVerificationRequiresTermCoverageAndConfirmation(t *testing.T) {
	f := newFixture(t)
	f.fieldRefused(central, "PUT", "/api/platform-provider/subscriptions", map[string]any{"provider_id": 1, "product": "Courses", "quantity": 1, "policy": "non_reusable"},
		"Confirm that the rules were checked against vendor evidence.", "vendor_confirmed")
	f.refused(central, "PUT", "/api/platform-provider/subscriptions", map[string]any{"provider_id": 99, "product": "Courses", "quantity": 1}, "Platform not found")
	f.ok(central, "PUT", "/api/platform-provider/subscriptions", map[string]any{"provider_id": 1, "product": "Courses", "quantity": 1})
}

func TestSetupCheckReportsWithoutSaving(t *testing.T) {
	f := newFixture(t)
	var out struct {
		Status      string            `json:"status"`
		FieldErrors map[string]string `json:"field_errors"`
		Checks      []struct{ ID, Status string }
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/subscriptions/test", map[string]any{"provider_id": 1, "policy": "term_reusable"}), &out)
	if out.Status != "needs_attention" || out.FieldErrors["product"] != "" || out.FieldErrors["starts_at"] == "" || out.FieldErrors["vendor_confirmed"] == "" {
		t.Fatalf("%+v", out)
	}
	found := false
	for _, c := range out.Checks {
		if c.ID == "api" && c.Status == "pass" {
			found = true
		}
	}
	if !found {
		t.Fatalf("connector configuration check missing: %+v", out.Checks)
	}
	if f.count("platform_subscriptions", "true") != 0 {
		t.Fatal("setup check saved an agreement")
	}
}

func TestEnrollmentCreatesAccountOnceAndRecordsEverything(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.approve("6")
	code, msg, data := f.enroll(101, "5")
	if code != 200 {
		t.Fatal(code, msg)
	}
	var req models.EnrollmentRequest
	_ = json.Unmarshal(data, &req)
	if req.Status != "succeeded" || req.EnrollmentID == "" {
		t.Fatalf("%+v", req)
	}
	var account models.UserMapping
	f.db.Where("provider_platform_id=1 AND user_id=101").Take(&account)
	var username string
	f.db.Raw("SELECT username FROM users WHERE id=101").Scan(&username)
	if account.ExternalUserID == "" || account.ExternalUsername != username || account.AuthenticationProviderStatus != "none" || account.CreateUserID == nil || *account.CreateUserID != warden.UserID || f.remote.created != 1 {
		t.Fatalf("%+v created=%d", account, f.remote.created)
	}
	if f.count("platform_seat_assignments", "user_id=101 AND status='active'") != 1 || f.count("platform_course_assignments", "user_id=101 AND observed='active'") != 1 {
		t.Fatal("seat or assignment not recorded")
	}
	if code, msg, _ := f.enroll(101, "6"); code != 200 {
		t.Fatal(code, msg)
	}
	if f.remote.created != 1 || f.count("platform_seat_assignments", "user_id=101") != 1 {
		t.Fatal("second course created another account or seat")
	}
}

func TestNewAccountUsesThePlatformsSignOnProvider(t *testing.T) {
	f := newFixture(t)
	f.setPlatform(1, map[string]any{"external_auth_provider_id": "4"})
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(code, msg)
	}
	if r := f.remote.lastStudent; r.ExternalID != "k-101" || r.Username != "residentone" || r.Options["authentication_provider_id"] != "4" {
		t.Fatalf("%+v", r)
	}
	var account models.UserMapping
	f.db.Where("provider_platform_id=1 AND user_id=101").Take(&account)
	// Provider Platforms' status column has no SAML value, so it keeps its
	// default; the login ID is what launches use.
	if account.AuthenticationProviderStatus != "none" || account.ExternalLoginID == nil {
		t.Fatalf("sign-in login not recorded: %+v", account)
	}
}

func TestEnrollmentUsesExistingAccountLink(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	// Links Provider Platforms already wrote: a deleted one, one at another
	// platform, and the live one.
	f.link(1, 101, "old")
	f.db.Exec("UPDATE provider_user_mappings SET deleted_at=now() WHERE external_user_id='old'")
	f.link(2, 101, "other")
	f.link(1, 101, "777")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(code, msg)
	}
	if f.remote.created != 0 || f.remote.lastEnroll.StudentID != "777" || f.count("provider_user_mappings", "user_id=101") != 3 {
		t.Fatalf("created=%d enrolled=%s", f.remote.created, f.remote.lastEnroll.StudentID)
	}
}

func TestAmbiguousAccountLinksAreRefused(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.link(1, 101, "a")
	f.link(1, 101, "b")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusBadRequest || !strings.Contains(msg, "more than one account link") {
		t.Fatal(code, msg)
	}
	// An account the platform returns that already belongs to another resident.
	f.link(1, 103, "1")
	f.remote.nextID = 0
	if code, msg, _ := f.enroll(102, "5"); code != http.StatusBadRequest || !strings.Contains(msg, "ambiguous") {
		t.Fatal(code, msg)
	}
	if f.remote.created != 1 || f.count("provider_user_mappings", "user_id=102") != 0 {
		t.Fatal("shared account was linked")
	}
}

func TestFailedEnrollmentKeepsAccountAndSeatAndRetriesCleanly(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.remote.failEnroll = true
	code, msg, _ := f.enroll(101, "5")
	if code != http.StatusBadRequest || msg != "The platform enrollment could not be created" {
		t.Fatal(code, msg)
	}
	if strings.Contains(msg, "secret") {
		t.Fatal("provider error leaked")
	}
	var req models.EnrollmentRequest
	f.db.Where("user_id=101").Take(&req)
	if req.Status != "failed" || req.Message != msg {
		t.Fatalf("%+v", req)
	}
	// The platform refused the enrollment itself, so it may have partly
	// happened there: the account link and the seat are kept for the retry
	// or End access (a failure before the platform is asked gives the seat
	// back; see TestSeatsAreNotStrandedByFailedEnrollments).
	if f.count("provider_user_mappings", "user_id=101") != 1 || f.count("platform_seat_assignments", "user_id=101 AND status='reserved'") != 1 {
		t.Fatal("account link or reserved seat lost on failure")
	}
	f.remote.failEnroll = false
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(code, msg)
	}
	if f.remote.created != 1 {
		t.Fatal("retry created a second platform account", f.remote.created)
	}
}

func TestEnrollmentRefusals(t *testing.T) {
	f := newFixture(t)
	if code, msg, _ := f.enroll(101, "5"); code == 200 || msg != "The course must be approved for this facility" {
		t.Fatal(code, msg)
	}
	f.approve("5")
	if _, msg, _ := f.enroll(101, "5"); msg != "Seats must be allocated for this platform and facility" {
		t.Fatal(msg)
	}
	f.subscribe("non_reusable", 3)
	if _, msg, _ := f.enroll(103, "5"); msg != "Choose an active resident at this facility" {
		t.Fatal(msg)
	}
	coreExec(t, f.owner, "UPDATE public.users SET kratos_id=NULL WHERE id=102")
	if _, msg, _ := f.enroll(102, "5"); msg != "Resident has no UnlockEd login identity" {
		t.Fatal(msg)
	}
	coreExec(t, f.owner, "UPDATE public.users SET kratos_id='k-102' WHERE id=102")
	coreExec(t, f.owner, "INSERT INTO public.users(id,username,name_first,name_last,role,kratos_id,facility_id) VALUES (104,'r4','R','Four','student','k-104',1)")
	for _, user := range []uint{101, 102} {
		if code, msg, _ := f.enroll(user, "5"); code != 200 {
			t.Fatal(msg)
		}
	}
	if _, msg, _ := f.enroll(104, "5"); msg != "No seats remain in this facility's allocation" {
		t.Fatal(msg)
	}
}

func TestEnrollmentWithoutConnectorFailsVisibly(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.setPlatform(1, map[string]any{"type": "brightspace"})
	code, msg, _ := f.enroll(101, "5")
	if code != http.StatusBadRequest || msg != "No connector is available for this platform type yet." {
		t.Fatal(code, msg)
	}
	var req models.EnrollmentRequest
	f.db.Where("user_id=101").Take(&req)
	if req.Status != "failed" {
		t.Fatalf("%+v", req)
	}
}

func TestDisallowedOriginIsNeverContacted(t *testing.T) {
	f := newFixture(t)
	f.setPlatform(1, map[string]any{"base_url": "https://elsewhere.example.org"})
	f.refused(warden, "POST", "/api/platform-provider/providers/1/courses", nil, "This platform's address isn't on this deployment's list of allowed platform addresses. Whoever runs the deployment adds it to UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS and restarts the platform provider service.")
}

func TestDisabledPlatformIsRefused(t *testing.T) {
	f := newFixture(t)
	f.setPlatform(1, map[string]any{"state": "disabled"})
	f.refused(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "approved"}, "Enabled provider not found")
	f.refused(warden, "POST", "/api/platform-provider/providers/1/courses", nil, "Enable the learning platform before querying courses")
}

func TestApprovalRequiresPublishedCourse(t *testing.T) {
	f := newFixture(t)
	f.refused(warden, "PATCH", "/api/platform-provider/providers/1/courses/404/approval", map[string]string{"decision": "approved"}, "Published course not found")
}

func TestWithdrawalSuspendsMatchingEnrollmentsOnly(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	// Resident 103 at facility 2 also takes course 5 in the platform.
	f.link(1, 103, "900")
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("900x", "900", "5", "active"))
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	if !w.ProcessOne(context.Background()) {
		t.Fatal("no operation processed")
	}
	var op models.CourseOperation
	f.db.Where("action='suspend'").Take(&op)
	if op.Status != "confirmed" {
		t.Fatalf("%+v", op)
	}
	var a models.CourseAssignment
	f.db.Where("user_id=101").Take(&a)
	if a.Observed != "inactive" || f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatalf("%+v", a)
	}
	if f.remote.state("900x") != "active" {
		t.Fatal("suspended another facility's resident")
	}
}

// TestUnmappedEnrollmentBlocksOnlyItsOwnOperations checks another student's
// unmapped enrollment doesn't fail one resident's resume, while a withdrawal
// of the whole course still reports it.
func TestUnmappedEnrollmentBlocksOnlyItsOwnOperations(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	// Someone UnlockEd doesn't know takes course 5 in the platform.
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("999x", "999", "5", "active"))
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='resume'").Take(&op)
	if op.Status != "confirmed" || op.Unresolved != 0 {
		t.Fatalf("one resident's resume failed on another's enrollment: %+v", op)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w.ProcessOne(context.Background())
	var suspend models.CourseOperation
	f.db.Where("action='suspend'").Order("id DESC").Take(&suspend)
	if suspend.Status != "failed" || suspend.Unresolved != 1 {
		t.Fatalf("whole-course withdrawal didn't report the unmapped enrollment: %+v", suspend)
	}
}

// TestUnmappedEnrollmentApprovedElsewhereDoesntBlockAWithdrawal checks the
// worker treats an unmapped enrollment as the review does: when another
// facility approves the course it may be that facility's, so it doesn't
// fail this facility's withdrawal, as it doesn't block enabling here.
func TestUnmappedEnrollmentApprovedElsewhereDoesntBlockAWithdrawal(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(central, "PATCH", "/api/platform-provider/providers/1/courses/5/approval?facility_id=2", map[string]string{"decision": "approved"})
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("999x", "999", "5", "active"))
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend'").Take(&op)
	if op.Status != "confirmed" || op.Unresolved != 0 {
		t.Fatalf("an enrollment that may be another facility's failed the withdrawal: %+v", op)
	}
	var a models.CourseAssignment
	f.db.Where("user_id=101").Take(&a)
	if a.Observed != "inactive" || f.remote.state("999x") != "active" {
		t.Fatalf("%+v unmapped=%q", a, f.remote.state("999x"))
	}
}

// TestAmbiguousEnrollmentAtAnotherFacility checks a platform enrollment linked
// to more than one resident doesn't fail a facility's withdrawal when every
// one of them is at another facility, and does when one is at this one.
func TestAmbiguousEnrollmentAtAnotherFacility(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	// platform account 777 is linked twice, both times to resident 103, at
	// facility 2; 888 to residents 101 and 102, at facility 1.
	f.link(1, 103, "777")
	f.link(1, 103, "777")
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("777x", "777", "5", "active"))
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend'").Order("id DESC").Take(&op)
	if op.Status != "confirmed" || op.Unresolved != 0 {
		t.Fatalf("another facility's ambiguous enrollment failed the withdrawal: %+v", op)
	}
	f.link(1, 101, "888")
	f.link(1, 102, "888")
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("888x", "888", "5", "active"))
	f.approve("5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w.ProcessOne(context.Background())
	var again models.CourseOperation
	f.db.Where("action='suspend'").Order("id DESC").Take(&again)
	if again.ID == op.ID || again.Status != "failed" || again.Unresolved != 1 {
		t.Fatalf("this facility's ambiguous enrollment wasn't reported: %+v", again)
	}
}

// TestAmbiguousEnrollmentWithNoFacility checks a withdrawal counts an
// enrollment linked to several residents, none of them at a facility, as
// enabling enforcement does, instead of confirming with it still active.
func TestAmbiguousEnrollmentWithNoFacility(t *testing.T) {
	f := newFixture(t)
	coreExec(t, f.owner, `INSERT INTO public.users(id,username,name_first,name_last,role,kratos_id) VALUES
		(104,'residentfour','Resident','Four','student','k-104'),
		(105,'residentfive','Resident','Five','student','k-105')`)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.link(1, 104, "999")
	f.link(1, 105, "999")
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("999x", "999", "5", "active"))
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend'").Order("id DESC").Take(&op)
	if op.Status != "failed" || op.Unresolved != 1 {
		t.Fatalf("an ambiguous enrollment with no facility didn't hold the withdrawal: %+v", op)
	}
}

// TestResumeSaysWhyTheSeatCantBeUsed checks a resume on an active seat
// whose agreement has ended says so, instead of claiming there's no seat.
func TestResumeSaysWhyTheSeatCantBeUsed(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	f.approve("5")
	f.db.Exec("UPDATE platform_subscriptions SET starts_at=now()-interval '400 days', ends_at=now()-interval '1 day', verified_on=now()-interval '400 days'")
	f.refused(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil,
		"The resident's seat is outside its license or agreement term, so access can't be resumed.")
	f.db.Exec("UPDATE platform_seat_assignments SET status='released'")
	f.refused(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil,
		"This resident has no active seat. Enroll them in the course again instead.")
}

// TestOneFailedSuspensionDoesNotStopTheOthers checks a withdrawal suspends
// every other resident's enrollment when one resident's change fails, and
// still reports the failure.
func TestOneFailedSuspensionDoesNotStopTheOthers(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.enroll(102, "5")
	var first, second models.CourseAssignment
	f.db.Where("user_id=101").Take(&first)
	f.db.Where("user_id=102").Take(&second)
	f.remote.mu.Lock()
	f.remote.failChangeFor = first.EnrollmentID
	f.remote.mu.Unlock()
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	if f.remote.state(second.EnrollmentID) != "inactive" {
		t.Fatal("one resident's failure stopped another's suspension")
	}
	var op models.CourseOperation
	f.db.Where("action='suspend'").Take(&op)
	if op.Status != "failed" {
		t.Fatalf("failure not reported: %+v", op)
	}
}

// TestOldFailedWithdrawalDoesNotBlockEnrolling checks a withdrawal that
// failed before the course was approved again doesn't stop enrolling in it.
func TestOldFailedWithdrawalDoesNotBlockEnrolling(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.remote.mu.Lock()
	f.remote.failChange = true
	f.remote.mu.Unlock()
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	if f.count("platform_course_operations", "action='suspend' AND status='failed'") != 1 {
		t.Fatal("withdrawal didn't fail")
	}
	f.remote.mu.Lock()
	f.remote.failChange = false
	f.remote.mu.Unlock()
	f.approve("5")
	if code, msg, _ := f.enroll(102, "5"); code != 200 {
		t.Fatal("an old failed withdrawal blocked enrolling:", msg)
	}
}

func TestLostReplyReconcilesWithoutRepeatingTheChange(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.remote.loseReply = true
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend'").Take(&op)
	if op.Status != "failed" || strings.Contains(op.Message, "lost") {
		t.Fatalf("%+v", op)
	}
	f.remote.loseReply = false
	f.ok(warden, "POST", "/api/platform-provider/providers/1/operations/"+itoa(op.ID)+"/retry", nil)
	w.ProcessOne(context.Background())
	f.db.Where("action='suspend'").Take(&op)
	if op.Status != "confirmed" || f.remote.changes != 1 {
		t.Fatalf("retry repeated a successful change: %+v changes=%d", op, f.remote.changes)
	}
}

func TestInterruptedWorkerLeaseIsRecovered(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.db.Exec("UPDATE platform_course_operations SET status='running', updated_at=now()-interval '4 minutes'")
	w := f.worker()
	w.Sweep(context.Background())
	if !w.ProcessOne(context.Background()) {
		t.Fatal("interrupted operation not recovered")
	}
	if f.count("platform_course_operations", "status='confirmed'") != 1 {
		t.Fatal("not confirmed")
	}
}

func TestResumeRequiresActiveSeatAndCancelsWhenWithdrawn(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	// Withdrawn again before the resume runs: the resume is cancelled.
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w.ProcessOne(context.Background())
	if f.count("platform_course_operations", "action='resume' AND status='cancelled'") != 1 {
		var ops []models.CourseOperation
		f.db.Find(&ops)
		t.Fatalf("resume not cancelled: %+v", ops)
	}
	f.approve("5")
	for _, state := range []string{"ending", "consumed", "released"} {
		f.db.Exec("UPDATE platform_seat_assignments SET status=?", state)
		f.refused(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil, "")
	}
}

func TestEndAccessSuspendsThenConsumesOrReleases(t *testing.T) {
	for policy, want := range map[string]string{"non_reusable": "consumed", "term_reusable": "released"} {
		t.Run(policy, func(t *testing.T) {
			f := newFixture(t)
			f.subscribe(policy, 3)
			f.approve("5")
			f.enroll(101, "5")
			f.remote.failChange = true
			f.refused(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", nil, "Platform suspension is not confirmed; the seat remains assigned")
			if f.count("platform_seat_assignments", "user_id=101 AND status='ending'") != 1 {
				t.Fatal("seat not held while closing")
			}
			if _, msg, _ := f.enroll(101, "6"); msg != "The course must be approved for this facility" {
				t.Fatal(msg)
			}
			f.remote.failChange = false
			var out map[string]string
			_ = json.Unmarshal(f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", nil), &out)
			if out["status"] != want || f.count("platform_course_assignments", "user_id=101 AND observed='inactive'") != 1 {
				t.Fatalf("%v", out)
			}
		})
	}
}

func TestReviewAndEnableEnforcement(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.link(1, 101, "500")
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "500", "5", "active"), providersEnrollment("e2", "unknown", "6", "active")}
	var rv review
	_ = json.Unmarshal(f.ok(warden, "POST", "/api/platform-provider/providers/1/access/review", nil), &rv)
	if rv.Unresolved != 1 || rv.Token == "" {
		t.Fatalf("%+v", rv)
	}
	f.refused(warden, "POST", "/api/platform-provider/providers/1/access/enable", map[string]any{"token": "stale", "confirm": true}, "Course approvals or enrollments changed; review again")
	f.refused(warden, "POST", "/api/platform-provider/providers/1/access/enable", map[string]any{"token": rv.Token, "confirm": true}, "resolve unmapped or ambiguous platform enrollments before enabling enforcement")
	f.remote.enrollments = f.remote.enrollments[:1]
	f.approve("5")
	_ = json.Unmarshal(f.ok(warden, "POST", "/api/platform-provider/providers/1/access/review", nil), &rv)
	f.ok(warden, "POST", "/api/platform-provider/providers/1/access/enable", map[string]any{"token": rv.Token, "confirm": true})
	if f.count("platform_course_assignments", "user_id=101 AND enrollment_id='e1' AND desired='active'") != 1 {
		t.Fatal("approved enrollment not adopted")
	}
	// Restrictions are already verified, so the enrollment recorded here
	// is moved to the resident role.
	if f.count("platform_course_operations", "user_id=101 AND course_id='5' AND action='move_role'") != 1 {
		t.Fatal("recorded enrollment not moved to the resident role")
	}
	if f.count("platform_course_policies", "course_id='6' AND decision='withdrawn'") != 1 || f.count("platform_course_operations", "course_id='6' AND action='suspend'") != 1 {
		t.Fatal("unreviewed course not withdrawn")
	}
}

// TestAnotherFacilitysUnresolvedEnrollmentsDontBlockEnabling checks that
// enabling enforcement at a facility is blocked by an ambiguous account link
// that may be one of its own residents or is at no facility, but not by one
// whose residents are all at another facility, nor by an unlinked enrollment in a course another
// facility approves. Both are still listed.
func TestAnotherFacilitysUnresolvedEnrollmentsDontBlockEnabling(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	coreExec(t, f.owner, `INSERT INTO public.users(id,username,name_first,name_last,role,kratos_id,facility_id) VALUES (104,'residentfour','Resident','Four','student','k-104',2),
		(105,'residentfive','Resident','Five','student','k-105',NULL),(106,'residentsix','Resident','Six','student','k-106',NULL)`)
	f.link(1, 105, "800")
	f.link(1, 106, "800")
	f.link(1, 103, "600")
	f.link(1, 104, "600")
	f.link(1, 101, "700")
	f.link(1, 103, "700")
	f.approve("5")
	f.ok(central, "PATCH", "/api/platform-provider/providers/1/courses/6/approval?facility_id=2", map[string]string{"decision": "approved"})
	f.remote.enrollments = []providersEnrollmentT{
		providersEnrollment("e1", "600", "5", "active"),
		providersEnrollment("e2", "700", "5", "active"),
		providersEnrollment("e3", "unknown", "6", "active"),
		providersEnrollment("e4", "800", "5", "active"),
	}
	review := func() review {
		t.Helper()
		var rv review
		_ = json.Unmarshal(f.ok(warden, "POST", "/api/platform-provider/providers/1/access/review", nil), &rv)
		return rv
	}
	rv := review()
	if rv.Unresolved != 2 || rv.Elsewhere != 2 {
		t.Fatalf("%+v", rv)
	}
	f.refused(warden, "POST", "/api/platform-provider/providers/1/access/enable", map[string]any{"token": rv.Token, "confirm": true}, "resolve unmapped or ambiguous platform enrollments before enabling enforcement")

	// With those enrollments gone, the other facility's don't hold it back.
	f.remote.enrollments = []providersEnrollmentT{f.remote.enrollments[0], f.remote.enrollments[2]}
	rv = review()
	if rv.Unresolved != 0 || rv.Elsewhere != 2 {
		t.Fatalf("%+v", rv)
	}
	f.ok(warden, "POST", "/api/platform-provider/providers/1/access/enable", map[string]any{"token": rv.Token, "confirm": true})
	if f.count("platform_course_settings", "provider_id=1 AND facility_id=1 AND enabled") != 1 {
		t.Fatal("enforcement not enabled")
	}
}

// TestReviewReadsThePlatformWithNoFacilityLock checks enabling enforcement
// lists enrollments before its transaction takes the facility's scope lock.
func TestReviewReadsThePlatformWithNoFacilityLock(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.link(1, 101, "500")
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "500", "5", "active")}
	f.approve("5")
	var rv review
	_ = json.Unmarshal(f.ok(warden, "POST", "/api/platform-provider/providers/1/access/review", nil), &rv)
	calls, held := 0, 0
	f.remote.duringList = func() {
		calls++
		tx, err := f.owner.Begin()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = tx.Rollback() }()
		var got bool
		if err := tx.QueryRow("SELECT pg_try_advisory_lock(hashtextextended('platform-access/1/1',0))").Scan(&got); err != nil {
			t.Error(err)
		}
		if got {
			_, _ = tx.Exec("SELECT pg_advisory_unlock(hashtextextended('platform-access/1/1',0))")
		} else {
			held++
		}
	}
	f.ok(warden, "POST", "/api/platform-provider/providers/1/access/enable", map[string]any{"token": rv.Token, "confirm": true})
	if calls == 0 || held != 0 {
		t.Fatalf("enrollments listed %d times, %d with the facility lock held", calls, held)
	}
}

// TestCourseAccessDatabaseFailureIsNotAUserMessage checks a failed
// operation or facility that can't be read answers 500, not the 400 for
// one that doesn't exist.
func TestCourseAccessDatabaseFailureIsNotAUserMessage(t *testing.T) {
	f := newFixture(t)
	retry := "/api/platform-provider/providers/1/operations/999/retry"
	f.refused(warden, "POST", retry, nil, "Failed operation not found in this facility")
	coreExec(t, f.owner, "ALTER TABLE provider.platform_course_operations RENAME TO platform_course_operations_gone")
	code, msg, _ := f.call(warden, "POST", retry, nil)
	if code != http.StatusInternalServerError || msg == "Failed operation not found in this facility" {
		t.Fatalf("retry: got %d %q, want a 500", code, msg)
	}
	access := "/api/platform-provider/providers/1/access?facility_id=2"
	f.refused(central, "GET", "/api/platform-provider/providers/1/access?facility_id=99", nil, "Facility not found")
	coreExec(t, f.owner, "ALTER TABLE public.facilities RENAME TO facilities_gone")
	code, msg, _ = f.call(central, "GET", access, nil)
	if code != http.StatusInternalServerError || msg == "Facility not found" {
		t.Fatalf("access: got %d %q, want a 500", code, msg)
	}
}

func TestResidentRestrictionsGateEnrollmentAndLaunch(t *testing.T) {
	f := newFixture(t)
	alloc := f.subscribe("non_reusable", 3)
	f.approve("5")
	f.remote.restriction = providers_RestrictionResult("role-7", []string{"discussions", "messaging", "roster", "collaborations"}, []string{"conferences"}, true)
	var p models.ResidentPolicy
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "off"}), &p)
	if p.Status != "needs_attention" || !strings.Contains(p.Message, "cannot enforce the conferences restriction") {
		t.Fatalf("%+v", p)
	}
	if _, msg, _ := f.enroll(101, "5"); msg != "Central office must resolve resident feature restrictions before enrollment or launch" {
		t.Fatal(msg)
	}
	f.remote.restriction = providers_RestrictionResult("role-7", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "read_only"}), &p)
	if p.Status != "verified" || p.RoleID != "role-7" {
		t.Fatalf("%+v", p)
	}
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	if f.remote.lastEnroll.Options[RestrictionReferenceOption] != "role-7" {
		t.Fatalf("restriction reference not passed: %+v", f.remote.lastEnroll)
	}
	// With an enrollment recorded, applying again updates the same role in
	// place, which the enrollment already has, so it stays verified.
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "off"}), &p)
	if p.Status != "verified" || p.RoleID != "role-7" || f.count("platform_resident_policy_events", "true") != 6 {
		t.Fatalf("%+v", p)
	}
	if code, msg, _ := f.enroll(102, "5"); code != 200 {
		t.Fatal("re-applying the same role blocked enrolling:", msg)
	}
	// A different role doesn't reach the enrollments made with the old one,
	// so they're moved to it without holding up the facility.
	f.remote.restriction = providers_RestrictionResult("role-8", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "off"}), &p)
	if p.Status != "verified" || p.RoleID != "role-8" || !strings.Contains(p.Message, "2 existing enrollments are being moved") || f.count("platform_course_operations", "action='move_role'") != 2 {
		t.Fatalf("%+v", p)
	}
	f.remote.restriction = providers_RestrictionResult("role-7", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	f.refused(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "loud"}, "Choose a valid discussion restriction")
	// Platform-wide restrictions (no reference, as Kolibri's) cover existing
	// enrollments, so applying them again with enrollments recorded verifies.
	f.remote.restriction = providers_RestrictionResult("", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "off"}), &p)
	if p.Status != "verified" {
		t.Fatalf("%+v", p)
	}
}

// TestApplyingRestrictionsHoldsNoFacilityLock checks the platform applies
// restrictions with no transaction holding the facility's scope lock, under
// the allocation's policy lock, and that a revision saved meanwhile keeps
// the older apply from being recorded.
func TestApplyingRestrictionsHoldsNoFacilityLock(t *testing.T) {
	f := newFixture(t)
	alloc := f.subscribe("non_reusable", 3)
	f.remote.restriction = providers_RestrictionResult("role-7", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	try := func(key string) bool {
		tx, err := f.owner.Begin()
		if err != nil {
			t.Error(err)
			return false
		}
		defer func() { _ = tx.Rollback() }()
		var got bool
		if err := tx.QueryRow("SELECT pg_try_advisory_lock(hashtextextended($1,0))", key).Scan(&got); err != nil {
			t.Error(err)
		}
		if got {
			_, _ = tx.Exec("SELECT pg_advisory_unlock(hashtextextended($1,0))", key)
		}
		return got
	}
	var scopeFree, policyFree bool
	f.remote.duringApply = func() {
		scopeFree = try("platform-access/1/1")
		policyFree = try("platform-policy/" + itoa(alloc))
	}
	path := "/api/platform-provider/allocations/" + itoa(alloc) + "/resident-policy"
	var p models.ResidentPolicy
	_ = json.Unmarshal(f.ok(central, "PUT", path, map[string]any{"discussions": "off"}), &p)
	if !scopeFree {
		t.Fatal("facility scope lock held during the platform call")
	}
	if policyFree {
		t.Fatal("policy lock not held during the platform call")
	}
	if p.Status != "verified" || p.RoleID != "role-7" {
		t.Fatalf("%+v", p)
	}
	f.remote.duringApply = func() {
		coreExec(t, f.owner, "UPDATE provider.platform_resident_policies SET revision=revision+1 WHERE allocation_id=$1", alloc)
	}
	f.refused(central, "PUT", path, map[string]any{"discussions": "read_only"}, "A newer policy revision is already being applied")
	if f.count("platform_resident_policies", "allocation_id=? AND status='applying'", alloc) != 1 {
		t.Fatal("older apply was recorded over the newer revision")
	}
}

// TestRestrictionsDatabaseFailureIsNotAUserMessage checks an allocation
// that can't be read answers 500, not the 400 for one that doesn't exist.
func TestRestrictionsDatabaseFailureIsNotAUserMessage(t *testing.T) {
	f := newFixture(t)
	alloc := f.subscribe("non_reusable", 3)
	f.refused(central, "GET", "/api/platform-provider/allocations/999/resident-policy", nil, "Facility allocation not found")
	coreExec(t, f.owner, "ALTER TABLE provider.platform_allocations RENAME TO platform_allocations_gone")
	code, msg, _ := f.call(central, "GET", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", nil)
	if code != http.StatusInternalServerError || msg == "Facility allocation not found" {
		t.Fatalf("got %d %q, want a 500", code, msg)
	}
}

func TestMyLearningLaunchAndProgress(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.approve("6")
	f.enroll(101, "5")
	var out struct {
		Courses   []map[string]any `json:"courses"`
		Available []map[string]any `json:"available_courses"`
	}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &out)
	if len(out.Courses) != 1 || out.Courses[0]["course_name"] != "Carpentry" || out.Courses[0]["launch_ready"] != false || out.Courses[0]["platform"] != "Demo Platform" {
		t.Fatalf("%+v", out.Courses)
	}
	if len(out.Available) != 1 || out.Available[0]["course_name"] != "Welding" {
		t.Fatalf("%+v", out.Available)
	}
	f.refused(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch", nil, "Staff must finish configuring platform launch")
	f.refused(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": "http://platform.example.org"}, "Enter the public HTTPS platform origin, without a path; HTTP is accepted only for a local loopback demonstration")
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &out)
	if out.Courses[0]["launch_ready"] != true {
		t.Fatalf("%+v", out.Courses)
	}
	f.setPlatform(1, map[string]any{"external_auth_provider_id": "4"})
	w := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch")
	if o := f.remote.lastLaunch.Options; o["browser_origin"] != platformOrigin || o["authentication_provider_id"] != "4" || f.remote.lastLaunch.CourseID != "5" {
		t.Fatalf("launch options %+v", f.remote.lastLaunch)
	}
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != f.remote.launchURL {
		t.Fatal(w.Code, w.Header())
	}
	f.remote.launchURL = "https://phish.example.net/x"
	f.refused(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch", nil, "Invalid platform launch destination")
	f.refused(residentOne, "GET", "/api/platform-provider/providers/1/courses/6/launch", nil, "This course has not been approved and assigned to you")
	other := &identity.Claims{UserID: 102, Role: users.Student, FacilityID: 1}
	f.refused(other, "GET", "/api/platform-provider/providers/1/courses/5/progress", nil, "This course has not been approved and assigned to you")
	done, total := 3, 4
	f.remote.progress = providersProgress(true, &done, &total)
	var progress courseProgress
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/progress", nil), &progress)
	if !progress.Available || progress.Completed != 3 || progress.Total != 4 {
		t.Fatalf("%+v", progress)
	}
	// A platform that reports a percent (Essential Education) has it passed
	// on, so levels begun but not finished count; one out of range is left
	// out.
	zero, six, pct := 0, 6, 90.0
	f.remote.progress = providersProgress(true, &zero, &six)
	f.remote.progress.Percent = &pct
	progress = courseProgress{}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/progress", nil), &progress)
	if !progress.Available || progress.Completed != 0 || progress.Total != 6 || progress.Percent == nil || *progress.Percent != 90 {
		t.Fatalf("percent not passed on: %+v", progress)
	}
	over := 140.0
	f.remote.progress.Percent = &over
	progress = courseProgress{}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/progress", nil), &progress)
	if !progress.Available || progress.Percent != nil {
		t.Fatalf("out-of-range percent shown: %+v", progress)
	}
	f.remote.progress.Percent = nil
	progress = courseProgress{}
	raw := f.ok(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/progress", nil)
	if strings.Contains(string(raw), "percent") {
		t.Fatal("unknown percent not omitted:", string(raw))
	}
	bad := 9
	f.remote.progress = providersProgress(true, &bad, &total)
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/progress", nil), &progress)
	if progress.Available {
		t.Fatal("inconsistent progress shown")
	}
}

func TestInstitutionView(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	var out struct {
		Platforms []map[string]any `json:"platforms"`
		Residents []map[string]any `json:"residents"`
		Seats     []map[string]any `json:"seats"`
		Requests  []map[string]any `json:"requests"`
	}
	_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/institution", nil), &out)
	if len(out.Platforms) != 1 || out.Platforms[0]["name"] != "Demo Platform" || out.Platforms[0]["used"] != float64(1) || out.Platforms[0]["available"] != float64(1) {
		t.Fatalf("%+v", out.Platforms)
	}
	if len(out.Residents) != 2 || len(out.Seats) != 1 || len(out.Requests) != 1 {
		t.Fatalf("%+v", out)
	}
	if _, leaked := out.Residents[0]["kratos_id"]; leaked {
		t.Fatal("login identity exposed")
	}
	// A seat that no longer gives access isn't listed.
	coreExec(t, f.owner, "UPDATE provider.platform_seat_assignments SET status='consumed' WHERE user_id=101")
	out.Seats = nil
	_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/institution", nil), &out)
	if len(out.Seats) != 0 {
		t.Fatalf("used-up seat listed: %+v", out.Seats)
	}
	var access struct {
		Assignments []map[string]any `json:"assignments"`
		Policies    []map[string]any `json:"policies"`
	}
	_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/providers/1/access", nil), &access)
	if len(access.Assignments) != 1 || access.Assignments[0]["resident_name"] != "Resident One" || access.Assignments[0]["course_id"] != "5" || access.Assignments[0]["user_id"] != float64(101) || len(access.Policies) != 1 {
		t.Fatalf("%+v", access)
	}
	// The used-up seat gives no access; an active one does.
	if access.Assignments[0]["has_seat"] != false {
		t.Fatalf("consumed seat shown as held: %+v", access.Assignments[0])
	}
	coreExec(t, f.owner, "UPDATE provider.platform_seat_assignments SET status='active' WHERE user_id=101")
	_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/providers/1/access", nil), &access)
	if access.Assignments[0]["has_seat"] != true {
		t.Fatalf("active seat not shown: %+v", access.Assignments[0])
	}
}

func TestInternalErrorsAreNotEchoed(t *testing.T) {
	f := newFixture(t)
	// A database failure: its message names the table.
	coreExec(t, f.owner, "REVOKE SELECT ON provider.provider_platforms FROM provider")
	code, msg, _ := f.call(warden, "GET", "/api/platform-provider/providers/1/access", nil)
	if code != http.StatusInternalServerError || strings.Contains(msg, "provider_platforms") || strings.Contains(msg, "permission") {
		t.Fatal(code, msg)
	}
}

func TestProviderRoleCannotWriteCoreTables(t *testing.T) {
	f := newFixture(t)
	if err := f.db.Exec("UPDATE public.users SET name_first='x' WHERE id=101").Error; err == nil {
		t.Fatal("provider role wrote core's users table")
	}
	var schema string
	f.db.Raw("SELECT table_schema FROM information_schema.tables WHERE table_name='platform_allocations'").Scan(&schema)
	if schema != "provider" {
		t.Fatal("workflow tables outside the provider schema:", schema)
	}
}

func TestInstitutionListsActiveEnrollments(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(code, msg)
	}
	var out struct {
		Enrollments []struct {
			ProviderID uint   `json:"provider_id"`
			UserID     uint   `json:"user_id"`
			CourseID   string `json:"course_id"`
		} `json:"enrollments"`
	}
	_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/institution", nil), &out)
	if len(out.Enrollments) != 1 || out.Enrollments[0].ProviderID != 1 || out.Enrollments[0].UserID != 101 || out.Enrollments[0].CourseID != "5" {
		t.Fatalf("%+v", out.Enrollments)
	}
}

// TestPasswordSignInLaunch checks that the launch page posts the one-time
// sign-in form, and that nothing changes the password before the next launch,
// since that would sign the resident out of the session the form started.
func TestPasswordSignInLaunch(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	var mine struct {
		Courses []map[string]any `json:"courses"`
	}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &mine)
	if len(mine.Courses) != 1 || mine.Courses[0]["sign_in_launch"] != true {
		t.Fatal("My Learning must say the launch signs in with a form post", mine.Courses)
	}
	f.remote.signIn = &providers.SignInForm{Action: platformOrigin + "/api/auth/session/", Fields: map[string]string{"username": "ue101", "password": `one"time<pw>`}}
	w := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch")
	body := w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(body, `action="`+platformOrigin+`/api/auth/session/"`) || !strings.Contains(body, `name="username" value="ue101"`) || !strings.Contains(body, "unlocked-platform-launch") || !strings.Contains(body, f.remote.launchURL) {
		t.Fatalf("%d %s", w.Code, body)
	}
	if strings.Contains(body, `one"time<pw>`) || !strings.Contains(body, "one&#34;time&lt;pw&gt;") {
		t.Fatal("the password must be escaped in the page", body)
	}
	// A sign-in form posting anywhere but the platform's browser address is
	// refused.
	f.remote.signIn.Action = "https://phish.example.net/api/auth/session/"
	f.refused(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch", nil, "Invalid platform launch destination")
}

// TestRestrictionsRequiredBeforeEnrollAndLaunch: on a platform whose connector
// applies resident restrictions, residents can't be enrolled or launch until
// the facility's restrictions are saved and verified.
func TestRestrictionsRequiredBeforeEnrollAndLaunch(t *testing.T) {
	f := newFixture(t)
	f.approve("5")
	f.subscribe("non_reusable", 3)
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	f.db.Exec("DELETE FROM platform_resident_policies")
	want := "Apply resident restrictions for this facility on Platform Setup before enrolling residents or opening courses"
	if code, msg, _ := f.enroll(102, "5"); code == 200 || msg != want {
		t.Fatal(code, msg)
	}
	f.refused(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch", nil, want)
}

// TestSeatsAreNotStrandedByFailedEnrollments: a refusal that the enrollment
// would make anyway comes before a seat is reserved, and ending access for a
// resident the platform never enrolled (no account link) releases the seat
// instead of leaving it closing.
func TestSeatsAreNotStrandedByFailedEnrollments(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	// The account can't be created: no link, and the seat comes back.
	f.remote.failCreate = true
	if code, _, _ := f.enroll(101, "5"); code == 200 {
		t.Fatal("enrolled without an account")
	}
	if f.count("platform_seat_assignments", "user_id=101 AND status='reserved'") != 0 {
		t.Fatal("failed enrollment left the seat reserved")
	}
	// A seat left reserved by an older failure, with no account link, is
	// released by End access instead of sticking in "ending".
	coreExec(t, f.owner, "UPDATE provider.platform_seat_assignments SET status='reserved' WHERE user_id=101")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", map[string]any{})
	if f.count("platform_seat_assignments", "user_id=101 AND status='released'") != 1 {
		t.Fatal("End access didn't release a seat that never reached the platform")
	}
	f.remote.failCreate = false
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal("couldn't enroll after the seat was released:", msg)
	}
}

// TestChangedPlatformSettingsPauseEnrollment: when a platform-wide
// restriction setting is changed on the platform itself, the worker's sweep
// marks the facility's restrictions as needing attention, which pauses
// enrollment and launch.
func TestChangedPlatformSettingsPauseEnrollment(t *testing.T) {
	f := newFixture(t)
	f.approve("5")
	f.subscribe("non_reusable", 3)
	ctx := context.Background()
	f.worker().Sweep(ctx)
	if f.count("platform_resident_policies", "status='verified'") != 1 {
		t.Fatal("unchanged settings unverified the restrictions")
	}
	f.remote.drift = []string{"learners can sign in without a password"}
	f.worker().Sweep(ctx)
	if f.count("platform_resident_policies", "status='needs_attention' AND message LIKE '%sign in without a password%'") != 1 {
		t.Fatal("changed settings not caught")
	}
	if f.count("platform_resident_policy_events", "status='needs_attention'") != 1 {
		t.Fatal("change not recorded")
	}
	if _, msg, _ := f.enroll(101, "5"); msg != "Central office must resolve resident feature restrictions before enrollment or launch" {
		t.Fatal(msg)
	}
}

// TestResumeWaitsForRestrictions: a queued resume on a platform whose
// restrictions aren't applied is held back and retried, not cancelled, and a
// manual resume says why.
func TestResumeWaitsForRestrictions(t *testing.T) {
	f := newFixture(t)
	f.approve("5")
	f.subscribe("non_reusable", 3)
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	coreExec(t, f.owner, "DELETE FROM provider.platform_resident_policies")
	coreExec(t, f.owner, "INSERT INTO provider.platform_course_operations(operation_key,provider_id,facility_id,course_id,user_id,action,revision,status,actor_id) VALUES ('test-resume',1,1,'5',101,'resume',1,'pending',9)")
	f.worker().ProcessOne(context.Background())
	if f.count("platform_course_operations", "operation_key='test-resume' AND status='cancelled'") != 0 {
		t.Fatal("missing restrictions cancelled a queued resume")
	}
	want := "Apply resident restrictions for this facility on Platform Setup before enrolling residents or opening courses"
	f.refused(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil, want)
}

// TestInstitutionSaysWhyEnrollingIsBlocked checks Resident Enrollment is
// told when no resident can be enrolled on a platform, such as when its
// agreement has ended, even a resident who still holds a seat.
func TestInstitutionSaysWhyEnrollingIsBlocked(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	type view struct {
		Platforms []struct {
			ProviderID        uint   `json:"provider_id"`
			Available         int    `json:"available"`
			EnrollmentBlocked string `json:"enrollment_blocked"`
		} `json:"platforms"`
	}
	read := func() view {
		var v view
		_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/institution", nil), &v)
		if len(v.Platforms) != 1 {
			t.Fatal(v)
		}
		return v
	}
	if v := read(); v.Platforms[0].EnrollmentBlocked != "" || v.Platforms[0].Available == 0 {
		t.Fatal(v)
	}
	f.db.Exec("UPDATE platform_subscriptions SET starts_at=now()-interval '400 days', ends_at=now()-interval '1 day', verified_on=now()-interval '400 days'")
	v := read()
	if v.Platforms[0].Available != 0 || v.Platforms[0].EnrollmentBlocked != "The configured agreement term is not active. Residents can't be enrolled until a system administrator updates it in Platform Setup." {
		t.Fatal(v)
	}
}

// TestEndAccessReleasesASeatNeverUsed checks a seat reserved for an
// enrollment that failed after the resident's account was made is released
// when access ends, not kept as used.
func TestEndAccessReleasesASeatNeverUsed(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.remote.mu.Lock()
	f.remote.failEnroll = true
	f.remote.mu.Unlock()
	if code, _, _ := f.enroll(101, "5"); code == 200 {
		t.Fatal("enrollment should have failed")
	}
	if f.count("provider_user_mappings", "user_id=101") != 1 || f.count("platform_seat_assignments", "user_id=101 AND status='reserved'") != 1 {
		t.Fatal("expected the account link made and the seat still reserved")
	}
	f.remote.mu.Lock()
	f.remote.failEnroll = false
	f.remote.mu.Unlock()
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", map[string]any{})
	if f.count("platform_seat_assignments", "user_id=101 AND status='released'") != 1 {
		var st models.Seat
		f.db.Where("user_id=101").Take(&st)
		t.Fatalf("seat that gave no access not released: %+v", st)
	}
}

// TestEndAccessKeepsAUsedSeatUsed checks a seat whose enrollment was used
// and later removed on the platform (as Kolibri's suspension removes it)
// stays used when access ends, under one-resident-per-seat.
func TestEndAccessKeepsAUsedSeatUsed(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	// The course is withdrawn and its suspension removes the enrollment on
	// the platform, as on Kolibri.
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	if f.count("platform_course_assignments", "user_id=101 AND observed='inactive'") != 1 {
		t.Fatal("withdrawal not applied")
	}
	f.remote.mu.Lock()
	f.remote.enrollments = nil
	f.remote.mu.Unlock()
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", map[string]any{})
	if f.count("platform_seat_assignments", "user_id=101 AND status='consumed'") != 1 {
		var st models.Seat
		f.db.Where("user_id=101").Take(&st)
		t.Fatalf("a used seat was given back: %+v", st)
	}
}

// TestRestrictionsMoveExistingEnrollments checks enrollments made before the
// facility's resident role existed don't block the facility: restrictions
// verify, each old enrollment is moved to the role once, and only its
// resident waits to open courses until it's moved, or a failed move is
// retried.
func TestRestrictionsMoveExistingEnrollments(t *testing.T) {
	f := newFixture(t)
	alloc := f.subscribe("non_reusable", 3)
	f.approve("5")
	coreExec(t, f.owner, `DELETE FROM provider.platform_resident_policies`)
	f.link(1, 101, "777")
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("70", "777", "5", "active"))
	f.remote.roles["70"] = "student"
	// Recorded before any restriction role, as turning on enforcement
	// records existing enrollments.
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed,updated_at) VALUES (1,1,'5',101,'70','active','active',now())`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) VALUES (`+itoa(alloc)+`,101,'active',9)`)
	f.remote.restriction = providers_RestrictionResult("role-9", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	policy := "/api/platform-provider/allocations/" + itoa(alloc) + "/resident-policy"
	for n := 1; n <= 2; n++ {
		var p models.ResidentPolicy
		_ = json.Unmarshal(f.ok(central, "PUT", policy, map[string]any{"discussions": "off"}), &p)
		if p.Status != "verified" || p.RoleID != "role-9" {
			t.Fatalf("apply %d: %+v", n, p)
		}
		if n == 1 && !strings.Contains(p.Message, "1 existing enrollment is being moved to the resident role") {
			t.Fatalf("apply %d: %q", n, p.Message)
		}
	}
	if f.count("platform_course_operations", "action='move_role' AND user_id=101 AND course_id='5'") != 1 {
		t.Fatal("move not queued once")
	}
	// The facility isn't blocked: another resident is enrolled.
	if status, msg, _ := f.enroll(102, "5"); status != http.StatusOK {
		t.Fatal(status, msg)
	}
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	launch := "/api/platform-provider/providers/1/courses/5/launch"
	if w := f.raw(residentOne, "GET", launch); w.Code == http.StatusSeeOther || !strings.Contains(w.Body.String(), ruleMessages[database.ErrRoleMovePending]) {
		t.Fatalf("launched before the move: %d %s", w.Code, w.Body.String())
	}

	// A failed move keeps the resident waiting until it's retried.
	f.remote.mu.Lock()
	f.remote.failChangeFor = "70"
	f.remote.mu.Unlock()
	f.drain()
	var op models.CourseOperation
	f.db.Where("action='move_role'").Take(&op)
	if op.Status != "failed" {
		t.Fatalf("%+v", op)
	}
	ops := "/api/platform-provider/providers/1/operations/"
	f.remote.mu.Lock()
	f.remote.failChangeFor = ""
	f.remote.mu.Unlock()
	f.ok(warden, "POST", ops+itoa(op.ID)+"/retry", nil)
	f.drain()
	f.db.Where("id=?", op.ID).Take(&op)
	if op.Status != "confirmed" {
		t.Fatalf("%+v", op)
	}
	var rows []models.CourseAssignment
	f.db.Where("user_id=101 AND course_id='5'").Find(&rows)
	if len(rows) != 1 || rows[0].EnrollmentID == "70" || rows[0].Desired != "active" || rows[0].Observed != "active" || f.remote.roles[rows[0].EnrollmentID] != "role-9" {
		t.Fatalf("%+v", rows)
	}
	if old := f.remote.state("70"); old != "completed" {
		t.Fatalf("old enrollment left %q", old)
	}
	if w := f.raw(residentOne, "GET", launch); w.Code != http.StatusSeeOther {
		t.Fatalf("not launched after the move: %d %s", w.Code, w.Body.String())
	}
}

// TestDismissingAFailedMoveEndsTheCourse checks staff have a way out of a
// move to the resident role that keeps failing, such as for a resident who
// also teaches the course: dismissing it ends the resident's access to that
// course alone, and they can launch again once its enrollment is closed,
// never while it's open under the unrestricted role.
func TestDismissingAFailedMoveEndsTheCourse(t *testing.T) {
	f := newFixture(t)
	alloc := f.subscribe("non_reusable", 3)
	f.approve("5")
	coreExec(t, f.owner, `DELETE FROM provider.platform_resident_policies`)
	f.link(1, 101, "777")
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("70", "777", "5", "active"))
	f.remote.roles["70"] = "student"
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed,updated_at) VALUES (1,1,'5',101,'70','active','active',now())`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_seat_assignments(allocation_id,user_id,status,actor_id) VALUES (`+itoa(alloc)+`,101,'active',9)`)
	f.remote.restriction = providers_RestrictionResult("role-9", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	f.ok(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "off"})
	f.remote.mu.Lock()
	f.remote.failChangeFor = "70"
	f.remote.mu.Unlock()
	f.drain()
	var move models.CourseOperation
	f.db.Where("action='move_role'").Take(&move)
	if move.Status != "failed" {
		t.Fatalf("%+v", move)
	}
	store := database.NewDB(f.db, nil)
	blocked := func() bool {
		return errors.Is(rules.CheckResidentRestrictions(context.Background(), store, 1, 1, 101), database.ErrRoleMovePending)
	}

	ops := "/api/platform-provider/providers/1/operations/"
	f.ok(warden, "POST", ops+itoa(move.ID)+"/dismiss", map[string]any{"note": "teaches it"})
	var rows []models.CourseAssignment
	f.db.Where("user_id=101 AND course_id='5'").Find(&rows)
	if len(rows) != 1 || rows[0].Desired != "inactive" {
		t.Fatalf("course not ended: %+v", rows)
	}
	// The enrollment is still open under the unrestricted role, and closing
	// it fails at first: the resident still waits.
	f.drain()
	var closing models.CourseOperation
	f.db.Where("action='suspend' AND user_id=101").Take(&closing)
	if closing.Status != "failed" || !blocked() {
		t.Fatalf("launch allowed while the enrollment is open: %+v", closing)
	}
	f.remote.mu.Lock()
	f.remote.failChangeFor = ""
	f.remote.mu.Unlock()
	f.ok(warden, "POST", ops+itoa(closing.ID)+"/retry", nil)
	f.drain()
	f.db.Where("id=?", closing.ID).Take(&closing)
	if closing.Status != "confirmed" || f.remote.state("70") != "inactive" || blocked() {
		t.Fatalf("resident still blocked once the enrollment closed: %+v %q", closing, f.remote.state("70"))
	}
	if f.remote.roles["70"] != "student" {
		t.Fatal("the dismissed move was made anyway")
	}
}

// TestMoveSkipsAnEnrollmentNoLongerActive checks a move finds nothing to do
// for a course suspended since it was queued, and doesn't reactivate it.
func TestMoveSkipsAnEnrollmentNoLongerActive(t *testing.T) {
	f := newFixture(t)
	alloc := f.subscribe("non_reusable", 3)
	f.approve("5")
	coreExec(t, f.owner, `DELETE FROM provider.platform_resident_policies`)
	f.link(1, 101, "777")
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("70", "777", "5", "active"))
	f.remote.roles["70"] = "student"
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed,updated_at) VALUES (1,1,'5',101,'70','active','active',now())`)
	f.remote.restriction = providers_RestrictionResult("role-9", []string{"discussions", "messaging", "roster", "collaborations", "conferences"}, nil, true)
	f.ok(central, "PUT", "/api/platform-provider/allocations/"+itoa(alloc)+"/resident-policy", map[string]any{"discussions": "off"})
	coreExec(t, f.owner, `UPDATE provider.platform_course_assignments SET desired='inactive' WHERE enrollment_id='70'`)
	f.drain()
	var op models.CourseOperation
	f.db.Where("action='move_role'").Take(&op)
	if op.Status != "confirmed" || f.remote.state("70") != "active" || f.remote.roles["70"] != "student" {
		t.Fatalf("%+v %s", op, f.remote.state("70"))
	}
}

// TestFailedOperationCanBeDismissed checks staff can stop a failed
// operation they've given up on: it's cancelled with a note, the worker
// doesn't try it again, and it can't be dismissed twice or retried after.
func TestFailedOperationCanBeDismissed(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	fail := func(on bool) {
		f.remote.mu.Lock()
		f.remote.failChange = on
		f.remote.mu.Unlock()
	}
	ops := "/api/platform-provider/providers/1/operations/"
	fail(true)
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	var suspend models.CourseOperation
	f.db.Where("action='suspend'").Take(&suspend)
	if suspend.Status != "failed" || suspend.UserID != 0 {
		t.Fatalf("%+v", suspend)
	}
	// The withdrawn course is re-checked only through its own suspension.
	f.refused(warden, "POST", ops+itoa(suspend.ID)+"/dismiss", nil, ruleMessages[database.ErrDismissCourseWide])
	fail(false)
	f.ok(warden, "POST", ops+itoa(suspend.ID)+"/retry", nil)
	w.ProcessOne(context.Background())
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	fail(true)
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='resume'").Take(&op)
	if op.Status != "failed" {
		t.Fatalf("%+v", op)
	}
	dismiss := ops + itoa(op.ID) + "/dismiss"
	f.refused(central, "POST", dismiss+"?facility_id=2", nil, "Failed operation not found in this facility")
	f.ok(warden, "POST", dismiss, nil)
	f.db.Where("id=?", op.ID).Take(&op)
	if op.Status != "cancelled" || op.Message != msgOperationDismissed || f.count("platform_course_events", "action='operation_dismissed'") != 1 {
		t.Fatalf("%+v", op)
	}
	// The course is suspended again here, as it is on the platform, so it
	// can be resumed again.
	if f.count("platform_course_assignments", "user_id=101 AND desired='inactive' AND observed='inactive'") != 1 {
		t.Fatal("a dismissed resume left the course wanted active")
	}
	fail(false)
	f.remote.mu.Lock()
	before := f.remote.changes
	f.remote.mu.Unlock()
	f.db.Exec("UPDATE platform_course_operations SET next_at=now()-interval '1 hour'")
	w.ProcessOne(context.Background())
	if f.remote.changes != before {
		t.Fatal("the worker tried a dismissed operation again")
	}
	f.refused(warden, "POST", dismiss, nil, "Failed operation not found in this facility")
	f.refused(warden, "POST", ops+itoa(op.ID)+"/retry", nil, "Failed operation not found in this facility")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	w.ProcessOne(context.Background())
	if f.count("platform_course_assignments", "user_id=101 AND desired='active' AND observed='active'") != 1 {
		t.Fatal("the course couldn't be resumed after a dismissed resume")
	}
}

// TestDismissedSuspensionKeepsTheEnrollment: dismissing a failed suspension
// of one resident's enrollment records it as the platform kept it, wanted
// and active, so the resident can be enrolled again and the worker leaves
// it alone.
func TestDismissedSuspensionKeepsTheEnrollment(t *testing.T) {
	f := newFixture(t)
	allocation := f.subscribe("non_reusable", 3)
	f.approve("5")
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpCreateEnrollment {
			f.remote.duringCall = nil
			f.setAllocationEnabled(allocation, false)
		}
	}
	if code, _, _ := f.enroll(101, "5"); code != http.StatusBadRequest {
		t.Fatal("enrollment not refused", code)
	}
	f.remote.failChange = true
	w := f.worker()
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend' AND user_id=101").Take(&op)
	if op.Status != "failed" {
		t.Fatalf("%+v", op)
	}
	f.ok(warden, "POST", "/api/platform-provider/providers/1/operations/"+itoa(op.ID)+"/dismiss", nil)
	a := f.platformAssignment(101, "5")
	if a.Desired != "active" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("a dismissed suspension left %+v, remote=%q", a, f.remote.state(a.EnrollmentID))
	}
	f.remote.failChange = false
	// The move to the current restriction role the dismissal queues, which
	// keeps the enrollment active.
	f.drain()
	if a := f.platformAssignment(101, "5"); a.Desired != "active" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("the move closed the kept enrollment: %+v", a)
	}
	changes := f.remote.changes
	f.db.Exec("UPDATE platform_course_operations SET next_at=now()-interval '1 hour'")
	if w.ProcessOne(context.Background()) || f.remote.changes != changes {
		t.Fatal("the worker tried a dismissed suspension again")
	}
	var dismissed models.CourseOperation
	f.db.Where("id=?", op.ID).Take(&dismissed)
	if dismissed.Status != "cancelled" {
		t.Fatalf("%+v", dismissed)
	}
	f.setAllocationEnabled(allocation, true)
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal("resident can't be enrolled again after a dismissed suspension:", msg)
	}
	if a := f.platformAssignment(101, "5"); a.Desired != "active" || a.Observed != "active" {
		t.Fatalf("%+v", a)
	}
}

// TestFailedWithdrawalIsRecheckedLater: a withdrawn course's suspension
// that ran out of retries is queued again by the sweep's re-check, and
// closes the enrollment once the platform takes the change.
func TestFailedWithdrawalIsRecheckedLater(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(msg)
	}
	f.remote.failChange = true
	f.withdraw("5")
	w := f.worker()
	for range 5 {
		f.db.Exec("UPDATE platform_course_operations SET next_at=now()-interval '1 hour'")
		w.ProcessOne(context.Background())
	}
	spent := "action='suspend' AND user_id=0 AND status='failed' AND attempts=5"
	if f.count("platform_course_operations", spent) != 1 {
		t.Fatal("suspension didn't run out of retries")
	}
	w.Sweep(context.Background())
	if f.count("platform_course_operations", spent) != 1 {
		t.Fatal("re-checked before the interval")
	}
	f.remote.failChange = false
	f.db.Exec("UPDATE platform_course_operations SET updated_at=now()-interval '1 hour'")
	w.Sweep(context.Background())
	if f.count("platform_course_operations", "action='suspend' AND user_id=0 AND status='pending' AND recheck AND attempts=0") != 1 {
		t.Fatal("failed suspension not queued for a re-check")
	}
	w.ProcessOne(context.Background())
	a := f.platformAssignment(101, "5")
	if f.count("platform_course_operations", "action='suspend' AND user_id=0 AND status='confirmed'") != 1 || a.Observed != "inactive" || f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatalf("re-check didn't close the enrollment: %+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
}

// TestDismissKeepsAnotherQueuedResume checks dismissing an older failed
// resume doesn't undo a newer one still queued.
func TestDismissKeepsAnotherQueuedResume(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	var first models.CourseOperation
	f.db.Where("action='resume'").Order("id").Take(&first)
	f.db.Exec("UPDATE platform_course_operations SET status='failed' WHERE id=?", first.ID)
	f.ok(warden, "POST", "/api/platform-provider/providers/1/operations/"+itoa(first.ID)+"/dismiss", nil)
	if f.count("platform_course_assignments", "user_id=101 AND desired='active'") != 1 {
		t.Fatal("dismissing an older resume undid the one still queued")
	}
}

// TestOldFailedOperationStaysOnTheAccessPage checks that a failed operation
// older than the newest 100 still reaches the page, where staff can retry or
// dismiss it.
func TestOldFailedOperationStaysOnTheAccessPage(t *testing.T) {
	f := newFixture(t)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_operations(operation_key,provider_id,facility_id,course_id,user_id,action,revision,actor_id,status,attempts,message,next_at) VALUES ('old-failed',1,1,'5',101,'suspend',1,9,'failed',5,'old failure',now())`)
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_operations(operation_key,provider_id,facility_id,course_id,user_id,action,revision,actor_id,status,attempts,message,next_at) SELECT 'done-'||n,1,1,'5',101,'suspend',1,9,'confirmed',1,'',now() FROM generate_series(1,120) n`)
	var access struct {
		Operations []struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"operations"`
	}
	_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/providers/1/access", nil), &access)
	if n := len(access.Operations); n != 101 || access.Operations[n-1].Status != "failed" || access.Operations[n-1].Message != "old failure" {
		t.Fatalf("%d operations, last %+v", n, access.Operations[n-1])
	}
}

// TestSaveAndTestSetupAgreeOnARepeatedFacility checks an agreement covering
// one facility twice passes Test setup, as save stores it covering it once.
func TestSaveAndTestSetupAgreeOnARepeatedFacility(t *testing.T) {
	f := newFixture(t)
	sub := map[string]any{"provider_id": 1, "product": "Courses", "quantity": 1, "policy": "unverified", "covered_facility_ids": []uint{2, 2}}
	var tested struct {
		Fields map[string]string      `json:"field_errors"`
		Checks []providers.SetupCheck `json:"checks"`
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/subscriptions/test", sub), &tested)
	facilities := ""
	for _, c := range tested.Checks {
		if c.ID == "facilities" {
			facilities = c.Status
		}
	}
	if len(tested.Fields) > 0 || facilities != "pass" {
		t.Fatalf("Test setup: %+v", tested)
	}
	var saved models.Subscription
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/subscriptions", sub), &saved)
	if len(saved.CoveredFacilityIDs) != 1 || saved.CoveredFacilityIDs[0] != 2 {
		t.Fatalf("saved %+v", saved)
	}
}
