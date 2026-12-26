package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// suspendedUnderOldRole enrolls resident 101 in course 5, withdraws the
// course so the worker suspends the enrollment, then gives the facility a
// new resident role, as applying restrictions again does. It returns the
// suspended enrollment's ID.
func suspendedUnderOldRole(t *testing.T, f *fixture) string {
	t.Helper()
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if status, msg, _ := f.enroll(101, "5"); status != http.StatusOK {
		t.Fatal(status, msg)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	var a models.CourseAssignment
	f.db.Where("user_id=101").Take(&a)
	if a.Observed != "inactive" || f.remote.state(a.EnrollmentID) != "inactive" {
		t.Fatalf("not suspended: %+v", a)
	}
	f.db.Exec("UPDATE platform_resident_policies SET role_id='student-restricted-2'")
	f.approve("5")
	return a.EnrollmentID
}

// convertedTo checks resident 101's one assignment to course 5 is the
// enrollment the platform made under the new role, active, and the old one is
// concluded and no longer recorded.
func convertedTo(t *testing.T, f *fixture, old string) {
	t.Helper()
	var rows []models.CourseAssignment
	f.db.Where("user_id=101 AND course_id='5'").Find(&rows)
	if len(rows) != 1 {
		t.Fatalf("assignments: %+v", rows)
	}
	a := rows[0]
	if a.EnrollmentID == old || a.Desired != "active" || a.Observed != "active" || f.remote.state(a.EnrollmentID) != "active" || f.remote.roles[a.EnrollmentID] != "student-restricted-2" {
		t.Fatalf("not converted: %+v remote=%q role=%q", a, f.remote.state(a.EnrollmentID), f.remote.roles[a.EnrollmentID])
	}
	if f.remote.state(old) != "completed" || f.count("platform_course_assignments", "enrollment_id=?", old) != 0 {
		t.Fatalf("old enrollment %s left: remote=%q", old, f.remote.state(old))
	}
}

// TestEnrollingAgainConvertsAnEnrollmentUnderAnOldRole checks re-enrolling
// after the resident role changed records the platform's new enrollment instead
// of reactivating the one under the old role.
func TestEnrollingAgainConvertsAnEnrollmentUnderAnOldRole(t *testing.T) {
	f := newFixture(t)
	old := suspendedUnderOldRole(t, f)
	if status, msg, _ := f.enroll(101, "5"); status != http.StatusOK {
		t.Fatal(status, msg)
	}
	convertedTo(t, f, old)
}

// TestResumeConvertsAnEnrollmentUnderAnOldRole checks the worker's resume
// does the same, and a retry after the platform concluded the old enrollment but
// didn't make the new one finishes the conversion.
func TestResumeConvertsAnEnrollmentUnderAnOldRole(t *testing.T) {
	for _, cutShort := range []bool{false, true} {
		name := "converts"
		if cutShort {
			name = "retry after a failed create"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			old := suspendedUnderOldRole(t, f)
			f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
			w := f.worker()
			var op models.CourseOperation
			if cutShort {
				f.remote.failEnroll = true
				w.ProcessOne(context.Background())
				f.remote.failEnroll = false
				f.db.Where("action='resume'").Take(&op)
				if op.Status != "failed" || f.remote.state(old) != "completed" {
					t.Fatalf("%+v remote=%q", op, f.remote.state(old))
				}
				f.ok(warden, "POST", "/api/platform-provider/providers/1/operations/"+itoa(op.ID)+"/retry", nil)
			}
			w.ProcessOne(context.Background())
			f.db.Where("action='resume'").Take(&op)
			if op.Status != "confirmed" {
				t.Fatalf("resume: %+v", op)
			}
			convertedTo(t, f, old)
		})
	}
}

// TestEnrollingConvertsAnEnrollmentMadeOutsideUnlockEd checks a resident
// already in the course under another role, invited or suspended there,
// is enrolled under the resident role and only the new enrollment is
// recorded.
func TestEnrollingConvertsAnEnrollmentMadeOutsideUnlockEd(t *testing.T) {
	for _, state := range []string{"invited", "inactive"} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			f.subscribe("non_reusable", 3)
			f.approve("5")
			f.link(1, 101, "777")
			f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("70", "777", "5", state))
			f.remote.roles["70"] = "student"
			if status, msg, _ := f.enroll(101, "5"); status != http.StatusOK {
				t.Fatal(status, msg)
			}
			var rows []models.CourseAssignment
			f.db.Where("user_id=101 AND course_id='5'").Find(&rows)
			if len(rows) != 1 || rows[0].EnrollmentID == "70" || rows[0].Observed != "active" || f.remote.roles[rows[0].EnrollmentID] != "student-restricted" {
				t.Fatalf("%+v", rows)
			}
			if old := f.remote.state("70"); old != "completed" && old != "deleted" {
				t.Fatalf("old enrollment left %q", old)
			}
		})
	}
}
