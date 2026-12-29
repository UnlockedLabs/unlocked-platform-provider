package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// removingPlatform has no suspended enrollment, like Kolibri.
type removingPlatform struct{ *fakePlatform }

func (l removingPlatform) CreateEnrollment(_ context.Context, r providers.EnrollmentRequest) (providers.Enrollment, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := providers.Enrollment{ID: r.CourseID + ":" + r.StudentID, StudentID: r.StudentID, CourseID: r.CourseID, State: "active"}
	for _, x := range l.enrollments {
		if x.ID == e.ID {
			return x, nil
		}
	}
	l.enrollments = append(l.enrollments, e)
	return e, nil
}

func (l removingPlatform) ChangeEnrollmentState(_ context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.changes++
	e := providers.Enrollment{ID: r.EnrollmentID, StudentID: r.StudentID, CourseID: r.CourseID, State: r.State}
	kept := l.enrollments[:0]
	for _, x := range l.enrollments {
		if x.ID != r.EnrollmentID {
			kept = append(kept, x)
		}
	}
	l.enrollments = kept
	if r.State == "active" {
		l.enrollments = append(l.enrollments, e)
	}
	return e, nil
}

func (l removingPlatform) SuspendedEnrollment(student, course string) providers.Enrollment {
	return providers.Enrollment{ID: course + ":" + student, StudentID: student, CourseID: course, State: "inactive"}
}

func useRemovingPlatform(f *fixture) removingPlatform {
	f.t.Helper()
	l := removingPlatform{f.remote}
	registry, err := providers.NewRegistry(providers.Registration{
		Descriptor: f.remote.Descriptor(),
		Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) {
			return l, nil
		},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.cfg.Registry = registry
	f.h = Handler(f.cfg)
	return l
}

func TestResumeRecreatesARemovedEnrollment(t *testing.T) {
	f := newFixture(t)
	l := useRemovingPlatform(f)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if status, msg, _ := f.enroll(101, "5"); status != http.StatusOK {
		t.Fatal(status, msg)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	var a models.CourseAssignment
	f.db.Where("user_id=101").Take(&a)
	if a.Observed != "inactive" || l.state(a.EnrollmentID) != "" {
		t.Fatalf("not suspended: %+v", a)
	}
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='resume'").Take(&op)
	if op.Status != "confirmed" {
		t.Fatalf("resume: %+v", op)
	}
	f.db.Where("user_id=101").Take(&a)
	if a.Desired != "active" || a.Observed != "active" || l.state(a.EnrollmentID) != "active" {
		t.Fatalf("not resumed: %+v remote=%q", a, l.state(a.EnrollmentID))
	}
	if f.count("platform_course_assignments", "user_id=101") != 1 {
		t.Fatal("resume added a second assignment")
	}
}

func TestResumeOnARemovingPlatformNeedsTheResidentsAccount(t *testing.T) {
	f := newFixture(t)
	useRemovingPlatform(f)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	w := f.worker()
	w.ProcessOne(context.Background())
	// The account link is gone (unlinked by an administrator).
	f.db.Exec("UPDATE provider.provider_user_mappings SET deleted_at=now() WHERE user_id=101")
	f.approve("5")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	w.ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='resume'").Take(&op)
	if op.Status != "failed" || op.Message != "Resident enrollment no longer found in this facility" {
		t.Fatalf("%+v", op)
	}
}
