package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/identity"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// TestResidentIsEnrolledAgainAfterAccessEnded covers a platform that keeps
// suspended enrollments and one that removes them. A consumed seat is
// reopened without using another.
func TestResidentIsEnrolledAgainAfterAccessEnded(t *testing.T) {
	for _, policy := range []string{"non_reusable", "term_reusable"} {
		for _, removing := range []bool{false, true} {
			name := policy + "/keeps"
			if removing {
				name = policy + "/removes"
			}
			t.Run(name, func(t *testing.T) {
				f := newFixture(t)
				state := f.remote.state
				if removing {
					state = useRemovingPlatform(f).state
				}
				f.subscribe(policy, 3)
				// One seat at the facility.
				f.db.Exec("UPDATE platform_allocations SET quantity=1")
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
				var a models.CourseAssignment
				f.db.Where("user_id=101").Take(&a)
				if a.Desired != "active" || a.Observed != "active" || state(a.EnrollmentID) != "active" {
					t.Fatalf("not enrolled again: %+v remote=%q", a, state(a.EnrollmentID))
				}
				if f.count("platform_course_assignments", "user_id=101") != 1 || f.count("platform_seat_assignments", "user_id=101") != 1 {
					t.Fatal("enrolling again added a second assignment or seat")
				}
				if f.count("platform_seat_assignments", "user_id=101 AND status='active'") != 1 {
					t.Fatal("seat not active")
				}
				if f.count("platform_enrollment_requests", "user_id=101 AND status='succeeded'") != 1 {
					t.Fatal("request not succeeded")
				}
			})
		}
	}
}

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
	var a models.CourseAssignment
	f.db.Where("user_id=101").Take(&a)
	if a.Desired != "active" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" {
		t.Fatalf("%+v", a)
	}
}

func TestFailedReenrollmentIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.subscribe("term_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", nil)
	f.remote.failChange = true
	if status, _, _ := f.enroll(101, "5"); status == http.StatusOK {
		t.Fatal("enrolled though the platform refused")
	}
	if f.count("platform_enrollment_requests", "user_id=101 AND status='failed'") != 1 {
		t.Fatal("failure not recorded")
	}
}

// TestEnrollmentFailedAfterTheClientLeftIsRecorded checks an enrollment
// that fails after the browser has gone is still recorded as failed and
// gives its seat back, rather than staying pending with the seat held.
func TestEnrollmentFailedAfterTheClientLeftIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.subscribe("term_reusable", 3)
	f.approve("5")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.remote.failCreate = true
	f.remote.duringCall = func(op providers.Operation) {
		if op == providers.OpCreateStudent {
			cancel()
		}
	}
	raw, _ := json.Marshal(map[string]any{"user_id": 101, "course_id": "5"})
	req := httptest.NewRequest("POST", "/api/platform-provider/providers/1/enroll", bytes.NewReader(raw)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer svc")
	if err := identity.SetClaimsHeader(req, warden); err != nil {
		t.Fatal(err)
	}
	f.h.ServeHTTP(httptest.NewRecorder(), req)
	if f.count("platform_enrollment_requests", "user_id=101 AND status='failed'") != 1 {
		t.Fatal("failure not recorded")
	}
	if f.count("platform_seat_assignments", "user_id=101 AND status='reserved'") != 0 {
		t.Fatal("seat still held")
	}
}
