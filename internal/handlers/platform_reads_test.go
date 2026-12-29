package handlers

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// studentListingPlatform is the fake platform listing one student's enrollments in a
// call, as Canvas and Kolibri do.
type studentListingPlatform struct {
	*fakePlatform
	listed int
}

func (l *studentListingPlatform) StudentEnrollments(_ context.Context, student string) ([]providers.Enrollment, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listed++
	out := []providers.Enrollment{}
	for _, e := range l.enrollments {
		if e.StudentID == student && e.State != "completed" && e.State != "deleted" {
			out = append(out, e)
		}
	}
	return out, nil
}

// rosterPlatform is the fake platform listing every course's enrollments in one pass,
// as Essential Education does.
type rosterPlatform struct {
	*fakePlatform
	rosters int
}

func (l *rosterPlatform) RosterEnrollments(context.Context, providers.EnrollmentQuery) (map[string][]providers.Enrollment, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rosters++
	out := map[string][]providers.Enrollment{}
	for _, e := range l.enrollments {
		if e.State != "completed" && e.State != "deleted" {
			out[e.CourseID] = append(out[e.CourseID], e)
		}
	}
	return out, nil
}

// countReads counts the fake platform's course and per-course enrollment lists
// from now on.
func (f *fixture) countReads() (courses, enrollments *atomic.Int32) {
	courses, enrollments = &atomic.Int32{}, &atomic.Int32{}
	f.remote.duringCall = func(op providers.Operation) {
		switch op {
		case providers.OpListCourses:
			courses.Add(1)
		case providers.OpListEnrollments:
			enrollments.Add(1)
		}
	}
	return courses, enrollments
}

// TestEndAccessReadsOnlyTheResidentsEnrollments: on a platform that lists
// one student's enrollments, End access reads those once and no course,
// and ends every one of the resident's courses and nobody else's.
func TestEndAccessReadsOnlyTheResidentsEnrollments(t *testing.T) {
	f := newFixture(t)
	l := &studentListingPlatform{fakePlatform: f.remote}
	f.remote.wrapped = l
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.approve("6")
	for _, e := range []struct {
		user   uint
		course string
	}{{101, "5"}, {101, "6"}, {102, "5"}} {
		if code, msg, _ := f.enroll(e.user, e.course); code != 200 {
			t.Fatal(msg)
		}
	}
	var mine []string
	f.db.Model(&models.CourseAssignment{}).Where("user_id=101").Pluck("enrollment_id", &mine)
	if len(mine) != 2 {
		t.Fatal("want two enrollments", mine)
	}
	courses, enrollments := f.countReads()
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", nil)
	if l.listed != 1 || courses.Load() != 0 || enrollments.Load() != 0 {
		t.Fatalf("End access read %d student lists, %d course lists, %d course enrollment lists", l.listed, courses.Load(), enrollments.Load())
	}
	for _, id := range mine {
		if f.remote.state(id) != "inactive" {
			t.Fatal("enrollment not ended", id)
		}
	}
	if f.count("platform_seat_assignments", "user_id=101 AND status='consumed'") != 1 {
		t.Fatal("seat not closed")
	}
	if f.count("platform_course_assignments", "user_id=102 AND desired='active' AND observed='active'") != 1 {
		t.Fatal("another resident's enrollment changed")
	}
}

// TestRosterPlatformReadsEachStudentOnce: where listing a course reads every
// student, the review reads the roster once for all courses, and the
// re-checks of withdrawn courses share one roster read, still finding a
// new enrollment made at the platform.
func TestRosterPlatformReadsEachStudentOnce(t *testing.T) {
	f := newFixture(t)
	l := &rosterPlatform{fakePlatform: f.remote}
	f.remote.wrapped = l
	f.remote.courses = append(f.remote.courses, providers.Course{ID: "7", Name: "Plumbing"})
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	f.withdraw("6")
	f.withdraw("7")
	f.drain()

	_, enrollments := f.countReads()
	f.ok(warden, "POST", "/api/platform-provider/providers/1/access/review", nil)
	if l.rosters != 1 || enrollments.Load() != 0 {
		t.Fatalf("review read %d rosters and %d course lists", l.rosters, enrollments.Load())
	}

	f.remote.mu.Lock()
	student := f.remote.students["k-101"]
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("950", student, "6", "active"))
	f.remote.mu.Unlock()
	w := f.worker()
	f.ageOperations()
	w.Sweep(context.Background())
	if n := f.count("platform_course_operations", "recheck AND status='pending'"); n != 2 {
		t.Fatalf("want 2 re-checks queued, got %d", n)
	}
	l.rosters, _ = 0, enrollments.Swap(0)
	for w.ProcessOne(context.Background()) {
	}
	if l.rosters != 1 || enrollments.Load() != 0 {
		t.Fatalf("re-checks read %d rosters and %d course lists", l.rosters, enrollments.Load())
	}
	if f.count("platform_course_operations", "recheck AND status='confirmed'") != 2 {
		t.Fatal("re-checks not confirmed")
	}
	if f.remote.state("950") != "inactive" {
		t.Fatal("the new enrollment in a withdrawn course wasn't suspended")
	}
}
