package platpro

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// A resident whose access ended is enrolled again from Resident Enrollment:
// on an LMS that keeps suspended enrollments (Canvas) the old one is
// reactivated, on one that removes them (Kolibri) it is created again. A
// consumed seat (one resident per seat) is the resident's own and is reopened
// without using another.
func TestResidentIsEnrolledAgainAfterAccessEnded(t *testing.T) {
	for _, policy := range []string{"non_reusable", "term_reusable"} {
		for _, removing := range []bool{false, true} {
			name := policy + "/keeps"
			if removing {
				name = policy + "/removes"
			}
			t.Run(name, func(t *testing.T) {
				f := newFixture(t)
				state := f.lms.state
				if removing {
					state = useRemovingLMS(f).state
				}
				f.subscribe(policy, 3)
				// One seat at the facility.
				f.db.Exec("UPDATE lms_allocations SET quantity=1")
				f.approve("5")
				if status, msg, _ := f.enroll(101, "5"); status != http.StatusOK {
					t.Fatal(status, msg)
				}
				var ended map[string]string
				_ = json.Unmarshal(f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", nil), &ended)
				if ended["status"] != map[string]string{"non_reusable": "consumed", "term_reusable": "released"}[policy] {
					t.Fatalf("%v", ended)
				}
				if policy == "non_reusable" {
					if _, msg, _ := f.enroll(102, "5"); msg != "No seats remain in this facility's allocation" {
						t.Fatalf("consumed seat given to another resident: %q", msg)
					}
				}
				if status, msg, _ := f.enroll(101, "5"); status != http.StatusOK {
					t.Fatal(status, msg)
				}
				var a courseAssignment
				f.db.Where("user_id=101").Take(&a)
				if a.Desired != "active" || a.Observed != "active" || state(a.EnrollmentID) != "active" {
					t.Fatalf("not enrolled again: %+v lms=%q", a, state(a.EnrollmentID))
				}
				if f.count("lms_course_assignments", "user_id=101") != 1 || f.count("lms_seat_assignments", "user_id=101") != 1 {
					t.Fatal("enrolling again added a second assignment or seat")
				}
				if f.count("lms_seat_assignments", "user_id=101 AND status='active'") != 1 {
					t.Fatal("seat not active")
				}
				if f.count("lms_enrollment_requests", "user_id=101 AND status='succeeded'") != 1 {
					t.Fatal("request not succeeded")
				}
			})
		}
	}
}

// After a withdrawn course is approved again, enrolling the resident gives
// them back the suspended enrollment, as a resume would.
func TestEnrollingAgainAfterWithdrawalReactivates(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	f.approve("5")
	if status, msg, _ := f.enroll(101, "5"); status != http.StatusOK {
		t.Fatal(status, msg)
	}
	var a courseAssignment
	f.db.Where("user_id=101").Take(&a)
	if a.Desired != "active" || a.Observed != "active" || f.lms.state(a.EnrollmentID) != "active" {
		t.Fatalf("%+v", a)
	}
}

// A failed attempt to enroll again is recorded on the resident's request,
// though an earlier attempt succeeded.
func TestFailedReenrollmentIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.subscribe("term_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", nil)
	f.lms.failChange = true
	if status, _, _ := f.enroll(101, "5"); status == http.StatusOK {
		t.Fatal("enrolled though the LMS refused")
	}
	if f.count("lms_enrollment_requests", "user_id=101 AND status='failed'") != 1 {
		t.Fatal("failure not recorded")
	}
}
