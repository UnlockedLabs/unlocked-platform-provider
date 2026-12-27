package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// lockHeld reports whether another session holds the advisory lock on key.
func lockHeld(t *testing.T, owner *sql.DB, key string) bool {
	t.Helper()
	ctx := context.Background()
	conn, err := owner.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	var got bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1,0))", key).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got {
		_, _ = conn.ExecContext(ctx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", key)
	}
	return !got
}

// TestEnrollAndEndAccessCallThePlatformWithNoFacilityLock checks enrolling,
// ending access and enrolling again make their platform calls holding the
// resident's lock but not the facility's scope lock.
func TestEnrollAndEndAccessCallThePlatformWithNoFacilityLock(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	calls := map[providers.Operation]int{}
	var underFacilityLock, withoutResidentLock []providers.Operation
	f.remote.duringCall = func(op providers.Operation) {
		calls[op]++
		if lockHeld(t, f.owner, "platform-access/1/1") {
			underFacilityLock = append(underFacilityLock, op)
		}
		if !lockHeld(t, f.owner, "platform-resident/1/101") {
			withoutResidentLock = append(withoutResidentLock, op)
		}
	}
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", nil)
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	for _, op := range []providers.Operation{providers.OpCreateStudent, providers.OpCreateEnrollment, providers.OpListCourses, providers.OpListEnrollments, providers.OpChangeEnrollmentState} {
		if calls[op] == 0 {
			t.Errorf("%s not called", op)
		}
	}
	// End access suspends, and enrolling again reactivates.
	if calls[providers.OpChangeEnrollmentState] != 2 {
		t.Errorf("enrollment state changed %d times, want 2", calls[providers.OpChangeEnrollmentState])
	}
	if len(underFacilityLock) > 0 || len(withoutResidentLock) > 0 {
		t.Fatalf("called with the facility lock held: %v; without the resident's lock: %v", underFacilityLock, withoutResidentLock)
	}
}

// TestEnrollmentWithdrawnDuringThePlatformCallIsRecorded checks an
// enrollment the platform made while the course was withdrawn is recorded as
// unwanted, not lost, and the worker then closes it.
func TestEnrollmentWithdrawnDuringThePlatformCallIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpCreateEnrollment {
			f.remote.duringCall = nil
			f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
		}
	}
	code, msg, _ := f.enroll(101, "5")
	if code != http.StatusBadRequest || !strings.HasPrefix(msg, "The course must be approved for this facility. The platform enrolled the resident") {
		t.Fatalf("got %d %q", code, msg)
	}
	var a models.CourseAssignment
	if err := f.db.Where("user_id=101 AND course_id='5'").Take(&a).Error; err != nil {
		t.Fatal("platform enrollment not recorded: ", err)
	}
	if a.Desired != "inactive" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("%+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
	if f.count("platform_enrollment_requests", "user_id=101 AND status='failed' AND message=?", msg) != 1 {
		t.Fatal("request not failed with the refusal")
	}
	// The platform may have enrolled the resident, so the seat stays held.
	if f.count("platform_seat_assignments", "user_id=101 AND status='reserved'") != 1 {
		t.Fatal("seat given back")
	}
	f.worker().ProcessOne(context.Background())
	if f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatal("withdrawal didn't suspend the recorded enrollment")
	}
}

// TestEndAccessKeepsWhatClosedBeforeAFailure checks a platform failure
// partway through End access keeps the enrollments already suspended
// recorded, and a retry finishes the rest.
func TestEndAccessKeepsWhatClosedBeforeAFailure(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.approve("6")
	for _, course := range []string{"5", "6"} {
		if code, msg, _ := f.enroll(101, course); code != http.StatusOK {
			t.Fatal(code, msg)
		}
	}
	var first, second models.CourseAssignment
	f.db.Where("user_id=101 AND course_id='5'").Take(&first)
	f.db.Where("user_id=101 AND course_id='6'").Take(&second)
	f.remote.failChangeFor = second.EnrollmentID
	end := "/api/platform-provider/providers/1/residents/101/end-access"
	f.refused(warden, "POST", end, nil, "Platform suspension is not confirmed; the seat remains assigned")
	f.db.Where("id=?", first.ID).Take(&first)
	f.db.Where("id=?", second.ID).Take(&second)
	if f.remote.state(first.EnrollmentID) != "inactive" || first.Observed != "inactive" {
		t.Fatalf("first suspension not recorded: %+v remote=%q", first, f.remote.state(first.EnrollmentID))
	}
	if second.Observed != "active" || f.count("platform_seat_assignments", "user_id=101 AND status='ending'") != 1 {
		t.Fatalf("seat closed though a suspension failed: %+v", second)
	}
	f.remote.failChangeFor = ""
	f.ok(warden, "POST", end, nil)
	f.db.Where("id=?", second.ID).Take(&second)
	if second.Observed != "inactive" || f.count("platform_seat_assignments", "user_id=101 AND status='consumed'") != 1 {
		t.Fatalf("retry didn't finish: %+v", second)
	}
}

// TestEnrollmentDatabaseFailureIsNotAUserMessage checks a table that can't
// be read answers 500, not the 400 for a row that isn't there.
func TestEnrollmentDatabaseFailureIsNotAUserMessage(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	if _, msg, _ := f.enroll(101, "5"); msg != "The course must be approved for this facility" {
		t.Fatalf("got %q", msg)
	}
	end := "/api/platform-provider/providers/1/residents/102/end-access"
	f.refused(warden, "POST", end, nil, "Resident has no assigned seat")
	coreExec(t, f.owner, "ALTER TABLE provider.platform_course_policies RENAME TO platform_course_policies_gone")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusInternalServerError || msg == "The course must be approved for this facility" {
		t.Fatalf("enroll: got %d %q, want a 500", code, msg)
	}
	coreExec(t, f.owner, "ALTER TABLE provider.platform_seat_assignments RENAME TO platform_seat_assignments_gone")
	if code, msg, _ := f.call(warden, "POST", end, nil); code != http.StatusInternalServerError || msg == "Resident has no assigned seat" {
		t.Fatalf("end access: got %d %q, want a 500", code, msg)
	}
}

// TestWorkerCallsThePlatformWithNoFacilityLock checks the worker's suspend
// and resume make their platform calls holding the resident's lock but not
// the facility's scope lock.
func TestWorkerCallsThePlatformWithNoFacilityLock(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	calls := map[providers.Operation]int{}
	var underFacilityLock, withoutResidentLock []providers.Operation
	f.remote.duringCall = func(op providers.Operation) {
		calls[op]++
		if lockHeld(t, f.owner, "platform-access/1/1") {
			underFacilityLock = append(underFacilityLock, op)
		}
		if op == providers.OpChangeEnrollmentState && !lockHeld(t, f.owner, "platform-resident/1/101") {
			withoutResidentLock = append(withoutResidentLock, op)
		}
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	w.ProcessOne(context.Background())
	if n := f.count("platform_course_operations", "status='confirmed'"); n != 2 {
		t.Fatalf("%d operations confirmed, want 2", n)
	}
	if calls[providers.OpChangeEnrollmentState] != 2 || calls[providers.OpListEnrollments] != 2 {
		t.Fatalf("calls: %v", calls)
	}
	if len(underFacilityLock) > 0 || len(withoutResidentLock) > 0 {
		t.Fatalf("called with the facility lock held: %v; without the resident's lock: %v", underFacilityLock, withoutResidentLock)
	}
}

// TestResumeWithdrawnDuringThePlatformCallIsRecorded checks a resume the
// platform made while the course was withdrawn is recorded, not lost, and
// cancelled; the withdrawal's suspension then closes it.
func TestResumeWithdrawnDuringThePlatformCallIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpChangeEnrollmentState {
			f.remote.duringCall = nil
			f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
		}
	}
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='resume'").Take(&op)
	if op.Status != "cancelled" {
		t.Fatalf("resume: %+v", op)
	}
	var a models.CourseAssignment
	f.db.Where("user_id=101 AND course_id='5'").Take(&a)
	if a.Desired != "inactive" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("platform's resume not recorded: %+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
	w.ProcessOne(context.Background())
	f.db.Where("id=?", a.ID).Take(&a)
	if a.Observed != "inactive" || f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatalf("withdrawal didn't suspend the resumed enrollment: %+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
}

// TestWorkerDatabaseFailureIsNotAUserMessage checks a table the worker can't
// read is stored as the generic retry message, not the message for a course
// decision that isn't there.
func TestWorkerDatabaseFailureIsNotAUserMessage(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	coreExec(t, f.owner, "ALTER TABLE provider.platform_course_policies RENAME TO platform_course_policies_gone")
	if !f.worker().ProcessOne(context.Background()) {
		t.Fatal("no operation processed")
	}
	var op models.CourseOperation
	f.db.Where("action='suspend'").Take(&op)
	if op.Status != "failed" || op.Message != "The operation could not be completed; retry required" {
		t.Fatalf("%+v", op)
	}
}

// TestConcurrentEnrollmentsDontExhaustThePool checks more enrollments at once
// than either pool has connections all finish: resident locks, held and
// waited on, take connections from the lock pool, never the queries'.
func TestConcurrentEnrollmentsDontExhaustThePool(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.approve("6")
	queries, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	queries.SetMaxOpenConns(2)
	f.cfg.Locks.SetMaxOpenConns(2)
	const n = 8
	codes := make(chan string, n)
	for i := range n {
		user, course := uint(101+i%2), []string{"5", "6"}[i/2%2]
		go func() {
			code, msg, _ := f.enroll(user, course)
			codes <- fmt.Sprint(code, " ", msg)
		}()
	}
	deadline := time.After(30 * time.Second)
	for range n {
		select {
		case got := <-codes:
			if !strings.HasPrefix(got, "200 ") {
				t.Error(got)
			}
		case <-deadline:
			t.Fatal("concurrent enrollments didn't finish")
		}
	}
}

// setAllocationEnabled turns the allocation on or off, as Platform Setup
// does.
func (f *fixture) setAllocationEnabled(allocation uint, enabled bool) {
	f.t.Helper()
	if err := f.db.Model(&models.Allocation{}).Where("id=?", allocation).Update("enabled", enabled).Error; err != nil {
		f.t.Fatal(err)
	}
}

// platformAssignment is the resident's assignment to the course on platform 1.
func (f *fixture) platformAssignment(user uint, course string) models.CourseAssignment {
	f.t.Helper()
	var a models.CourseAssignment
	if err := f.db.Where("provider_id=1 AND facility_id=1 AND user_id=? AND course_id=?", user, course).Take(&a).Error; err != nil {
		f.t.Fatal(user, course, err)
	}
	return a
}

// TestEnrollmentRefusedDuringThePlatformCallIsClosed checks an enrollment
// the platform made while its allocation was disabled is recorded, closed
// by the worker, and doesn't stop the resident being enrolled again.
func TestEnrollmentRefusedDuringThePlatformCallIsClosed(t *testing.T) {
	f := newFixture(t)
	allocation := f.subscribe("non_reusable", 3)
	f.approve("5")
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpCreateEnrollment {
			f.remote.duringCall = nil
			f.setAllocationEnabled(allocation, false)
		}
	}
	code, msg, _ := f.enroll(101, "5")
	if code != http.StatusBadRequest || msg != "Seats must be allocated for this platform and facility. The platform enrolled the resident before this changed; that enrollment is recorded and queued to be closed." {
		t.Fatalf("got %d %q", code, msg)
	}
	a := f.platformAssignment(101, "5")
	if a.Desired != "inactive" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("%+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
	if f.count("platform_course_operations", "action='suspend' AND user_id=101 AND course_id='5' AND status='pending'") != 1 {
		t.Fatal("no suspension queued for the resident")
	}
	f.worker().ProcessOne(context.Background())
	if a = f.platformAssignment(101, "5"); a.Observed != "inactive" || f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatalf("not closed: %+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
	f.setAllocationEnabled(allocation, true)
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	if a = f.platformAssignment(101, "5"); a.Desired != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("not enrolled again: %+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
}

// TestEnrollmentUnderAStaleRestrictionRoleIsClosed checks an enrollment made
// under the restriction role restrictions replaced while the platform call
// ran is recorded and closed, not kept.
func TestEnrollmentUnderAStaleRestrictionRoleIsClosed(t *testing.T) {
	f := newFixture(t)
	allocation := f.subscribe("non_reusable", 3)
	f.approve("5")
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpCreateEnrollment {
			f.remote.duringCall = nil
			// An apply that verified another role, counting no enrollments
			// since this one isn't recorded yet.
			if err := f.db.Model(&models.ResidentPolicy{}).Where("allocation_id=?", allocation).Updates(map[string]any{"role_id": "student-restricted-2", "revision": 2}).Error; err != nil {
				t.Error(err)
			}
		}
	}
	code, msg, _ := f.enroll(101, "5")
	if code != http.StatusBadRequest || !strings.HasPrefix(msg, "The resident restrictions changed. The platform enrolled the resident") {
		t.Fatalf("got %d %q", code, msg)
	}
	if role := f.remote.lastEnroll.Options[RestrictionReferenceOption]; role != "student-restricted" {
		t.Fatalf("enrolled under %q", role)
	}
	a := f.platformAssignment(101, "5")
	if a.Desired != "inactive" || f.count("platform_course_operations", "action='suspend' AND user_id=101 AND status='pending'") != 1 {
		t.Fatalf("not queued to close: %+v", a)
	}
	f.worker().ProcessOne(context.Background())
	if f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatal("stale enrollment not closed")
	}
}

// TestDismissedSuspensionOfAStaleRoleEnrollmentMovesIt checks that when
// staff dismiss the failed suspension of an enrollment made under a
// restriction role replaced during the platform call, the enrollment they
// keep is moved to the current role, and the resident, whose seat another
// course holds, can't open it until it is.
func TestDismissedSuspensionOfAStaleRoleEnrollmentMovesIt(t *testing.T) {
	f := newFixture(t)
	allocation := f.subscribe("non_reusable", 3)
	f.approve("5")
	f.approve("6")
	if code, msg, _ := f.enroll(101, "6"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpCreateEnrollment {
			f.remote.duringCall = nil
			if err := f.db.Model(&models.ResidentPolicy{}).Where("allocation_id=?", allocation).Updates(map[string]any{"role_id": "student-restricted-2", "revision": 2}).Error; err != nil {
				t.Error(err)
			}
		}
	}
	if code, _, _ := f.enroll(101, "5"); code != http.StatusBadRequest {
		t.Fatal("enrollment not refused", code)
	}
	f.remote.failChange = true
	f.worker().ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend' AND user_id=101").Take(&op)
	if op.Status != "failed" {
		t.Fatalf("%+v", op)
	}
	f.ok(warden, "POST", "/api/platform-provider/providers/1/operations/"+itoa(op.ID)+"/dismiss", nil)
	a := f.platformAssignment(101, "5")
	if a.Desired != "active" || a.Observed != "active" {
		t.Fatalf("%+v", a)
	}
	if f.count("platform_course_operations", "action='move_role' AND user_id=101 AND course_id='5' AND status='pending'") != 1 {
		t.Fatal("no move to the current role queued")
	}
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	launch := "/api/platform-provider/providers/1/courses/5/launch"
	if w := f.raw(residentOne, "GET", launch); w.Code == http.StatusSeeOther || !strings.Contains(w.Body.String(), ruleMessages[database.ErrRoleMovePending]) {
		t.Fatalf("launched under the old role: %d %s", w.Code, w.Body.String())
	}
	f.remote.failChange = false
	f.drain()
	a = f.platformAssignment(101, "5")
	if a.Desired != "active" || a.Observed != "active" || f.remote.roles[a.EnrollmentID] != "student-restricted-2" {
		t.Fatalf("not moved: %+v role=%q", a, f.remote.roles[a.EnrollmentID])
	}
	if w := f.raw(residentOne, "GET", launch); w.Code != http.StatusSeeOther {
		t.Fatalf("not launched after the move: %d %s", w.Code, w.Body.String())
	}
}

// TestResumeSupersededDuringThePlatformCallIsClosed checks a resume the
// platform applied after the resident's allocation was disabled is
// recorded, cancelled and closed again by a suspension of its own.
func TestResumeSupersededDuringThePlatformCallIsClosed(t *testing.T) {
	f := newFixture(t)
	allocation := f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpChangeEnrollmentState {
			f.remote.duringCall = nil
			f.setAllocationEnabled(allocation, false)
		}
	}
	w.ProcessOne(context.Background())
	var resume models.CourseOperation
	if err := f.db.Where("action='resume'").Take(&resume).Error; err != nil {
		t.Fatal(err)
	}
	a := f.platformAssignment(101, "5")
	if resume.Status != "cancelled" || a.Desired != "inactive" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("resume %+v, assignment %+v remote=%q", resume, a, f.remote.state(a.EnrollmentID))
	}
	if f.count("platform_course_operations", "action='suspend' AND user_id=101 AND status='pending'") != 1 {
		t.Fatal("no suspension queued for the resident")
	}
	w.ProcessOne(context.Background())
	if a = f.platformAssignment(101, "5"); a.Observed != "inactive" || f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatalf("not closed: %+v remote=%q", a, f.remote.state(a.EnrollmentID))
	}
}

// TestPasswordLaunchWaitsForEndingAccess checks a launch that sets a
// one-time password (Kolibri) waits for the resident's lock and checks the
// course again: access that ended meanwhile, which replaced the password to
// sign the resident out, isn't followed by a new working password.
func TestPasswordLaunchWaitsForEndingAccess(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	f.remote.signIn = &providers.SignInForm{Action: platformOrigin + "/api/auth/session/", Fields: map[string]string{"username": "ue101", "password": "pw"}}

	held, err := f.owner.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	if _, err := held.ExecContext(t.Context(), `SELECT pg_advisory_lock(hashtextextended('platform-resident/1/101',0))`); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch") }()
	time.Sleep(500 * time.Millisecond)
	f.remote.mu.Lock()
	early := f.remote.lastLaunch.StudentID
	f.remote.mu.Unlock()
	if early != "" {
		t.Fatal("the password was set while another held the resident's lock")
	}
	// Access ends while the launch waits.
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	_, _ = held.ExecContext(t.Context(), `SELECT pg_advisory_unlock(hashtextextended('platform-resident/1/101',0))`)
	w := <-done
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "This course has not been approved and assigned to you") || f.remote.lastLaunch.StudentID != "" {
		t.Fatalf("%d %s launched=%q", w.Code, w.Body, f.remote.lastLaunch.StudentID)
	}
}
