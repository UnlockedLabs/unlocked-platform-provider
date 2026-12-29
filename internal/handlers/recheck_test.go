package handlers

import (
	"context"
	"slices"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

func (f *fixture) withdraw(course string) {
	f.t.Helper()
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/"+course+"/approval", map[string]string{"decision": "withdrawn"})
}

// ageOperations makes confirmed operations look last updated an hour ago,
// past the re-check interval.
func (f *fixture) ageOperations() {
	f.t.Helper()
	coreExec(f.t, f.owner, "UPDATE provider.platform_course_operations SET updated_at=now()-interval '1 hour' WHERE status='confirmed'")
}

// TestNewWorkGoesBeforeRechecks: a backlog of withdrawn courses' re-checks
// waits behind a resident's resume and a new withdrawal queued after it.
func TestNewWorkGoesBeforeRechecks(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.remote.courses = append(f.remote.courses, providers.Course{ID: "7", Name: "Plumbing"}, providers.Course{ID: "8", Name: "Masonry"}, providers.Course{ID: "9", Name: "Drafting"})
	f.approve("5")
	f.approve("9")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	for _, c := range []string{"6", "7", "8", "5"} {
		f.withdraw(c)
	}
	w := f.worker()
	f.drain()
	f.approve("5")
	f.ageOperations()
	w.Sweep(context.Background())
	if n := f.count("platform_course_operations", "recheck AND status='pending'"); n != 3 {
		t.Fatalf("want 3 re-checks queued, got %d", n)
	}
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses/5/resume/101", nil)
	f.withdraw("9")
	w.ProcessOne(context.Background())
	if f.count("platform_course_operations", "action='resume' AND status='confirmed'") != 1 {
		t.Fatal("the resume waited behind re-checks")
	}
	w.ProcessOne(context.Background())
	if f.count("platform_course_operations", "course_id='9' AND action='suspend' AND status='confirmed'") != 1 {
		t.Fatal("a new withdrawal waited behind re-checks")
	}
	if n := f.count("platform_course_operations", "recheck AND status='pending'"); n != 3 {
		t.Fatalf("re-checks ran before new work: %d still pending", n)
	}
}

// TestRecheckThatChangesNothingRecordsNothing: re-checking a withdrawn course
// whose enrollments are already suspended and recorded so writes no event
// and no assignment, and calls no platform change.
func TestRecheckThatChangesNothingRecordsNothing(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	f.withdraw("5")
	w := f.worker()
	f.drain()
	events := f.count("platform_course_events", "action='inactive_verified'")
	if events != 1 {
		t.Fatalf("want one verified suspension, got %d", events)
	}
	var before models.CourseAssignment
	f.db.Where("course_id='5' AND user_id=101").Take(&before)
	changes := f.remote.changes
	f.ageOperations()
	w.Sweep(context.Background())
	if !w.ProcessOne(context.Background()) {
		t.Fatal("withdrawn course not re-checked")
	}
	if f.count("platform_course_operations", "recheck AND status='confirmed'") != 1 {
		t.Fatal("re-check not confirmed")
	}
	if f.count("platform_course_events", "action='inactive_verified'") != events || f.remote.changes != changes {
		t.Fatal("a re-check that changed nothing recorded a verification or changed the platform")
	}
	var after models.CourseAssignment
	f.db.Where("course_id='5' AND user_id=101").Take(&after)
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatal("a re-check that changed nothing rewrote the assignment")
	}
	// An enrollment made at the platform since is still found and suspended.
	f.ageOperations()
	f.remote.addEnrollment("u-102", "5", "StudentEnrollment")
	f.link(1, 102, "u-102")
	w.Sweep(context.Background())
	f.drain()
	if f.count("platform_course_events", "action='inactive_verified' AND user_id=102") != 1 {
		t.Fatal("a re-check missed a new platform enrollment")
	}
}

// TestRecheckWaitsForTheInterval: a withdrawn course isn't queued again
// within the re-check interval, and only its current revision's suspension
// is.
func TestRecheckWaitsForTheInterval(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != 200 {
		t.Fatal(msg)
	}
	w := f.worker()
	f.withdraw("5")
	f.drain()
	f.approve("5")
	f.withdraw("5")
	f.drain()
	if f.count("platform_course_operations", "action='suspend' AND user_id=0 AND status='confirmed'") != 2 {
		t.Fatal("want two confirmed withdrawals")
	}
	w.Sweep(context.Background())
	if f.count("platform_course_operations", "status<>'confirmed'") != 0 {
		t.Fatal("re-queued within the interval")
	}
	f.ageOperations()
	w.Sweep(context.Background())
	var ops []models.CourseOperation
	f.db.Where("action='suspend' AND user_id=0").Order("revision").Find(&ops)
	if len(ops) != 2 || ops[0].Status != "confirmed" || ops[1].Status != "pending" || !ops[1].Recheck {
		t.Fatalf("want only the current revision re-checked: %+v", ops)
	}
}

// TestSweepKeepsAnApprovalSavedMeanwhile: an approval saved after the sweep
// found a course undecided, but before it withdrew it, stands, and no
// suspension is queued.
func TestSweepKeepsAnApprovalSavedMeanwhile(t *testing.T) {
	f := newFixture(t)
	store := f.worker().s.store
	ctx := context.Background()
	decided, err := store.CourseHasDecision(ctx, 1, 1, "6")
	if err != nil || decided {
		t.Fatal("course 6 should be undecided", err)
	}
	f.approve("6")
	if err := rules.WithdrawUndecidedCourse(ctx, store, 1, 1, 9, "6"); err != nil {
		t.Fatal(err)
	}
	if f.count("platform_course_policies", "course_id='6' AND decision='approved'") != 1 {
		t.Fatal("the sweep overwrote an approval")
	}
	if f.count("platform_course_operations", "course_id='6' AND action='suspend'") != 0 {
		t.Fatal("the sweep queued a suspension of an approved course")
	}
	// Still undecided: withdrawn and suspended.
	if err := rules.WithdrawUndecidedCourse(ctx, store, 1, 1, 9, "7"); err != nil {
		t.Fatal(err)
	}
	if f.count("platform_course_policies", "course_id='7' AND decision='withdrawn'") != 1 || f.count("platform_course_operations", "course_id='7' AND action='suspend'") != 1 {
		t.Fatal("an undecided course wasn't withdrawn")
	}
}

// TestResumesAndRoleMovesGoFirst: a resume and a role move queued after a
// withdrawal run before it, since they give residents access.
func TestResumesAndRoleMovesGoFirst(t *testing.T) {
	f := newFixture(t)
	for _, op := range []string{"suspend", "resume", "move_role"} {
		coreExec(t, f.owner, "INSERT INTO provider.platform_course_operations(operation_key,provider_id,facility_id,course_id,user_id,action,revision,status,actor_id) VALUES ($1,1,1,'5',101,$1,1,'pending',9)", op)
	}
	db := database.NewDB(f.db, nil)
	var order []string
	for range 3 {
		o, claimed, err := rules.ClaimOperation(context.Background(), db)
		if err != nil || !claimed {
			t.Fatal(claimed, err)
		}
		order = append(order, o.Action)
	}
	if !slices.Equal(order, []string{"resume", "move_role", "suspend"}) {
		t.Fatalf("claimed in order %v", order)
	}
}
