package handlers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// TestDeletedResidentLosesPlatformAccess checks that a platform refusing the
// suspension leaves the seat held and the link in place for the next sweep.
func TestDeletedResidentLosesPlatformAccess(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.enroll(102, "5")
	if f.count("provider_user_mappings", "user_id IN (101,102) AND deleted_at IS NULL") != 2 {
		t.Fatal("enrollment did not link both residents")
	}
	coreExec(t, f.owner, "UPDATE public.users SET deleted_at=now() WHERE id=101")
	ctx := context.Background()
	w := NewWorker(f.cfg)

	f.remote.failChange = true
	w.EndDepartedAccess(ctx)
	if f.count("platform_seat_assignments", "user_id=101 AND status='ending'") != 1 {
		t.Fatal("seat not held while the platform refuses the change")
	}
	if f.count("provider_user_mappings", "user_id=101 AND deleted_at IS NULL") != 1 {
		t.Fatal("link removed before access ended")
	}
	// The failure is kept for staff, and the sweep waits a minute, then
	// twice as long after each further failure.
	failed := "user_id=101 AND end_attempts=? AND end_error='Platform suspension is not confirmed; the seat remains assigned' AND end_retry_at BETWEEN now()+?::interval AND now()+?::interval"
	if f.count("platform_seat_assignments", failed, 1, "50 seconds", "70 seconds") != 1 {
		t.Fatal("failure not recorded with a one-minute wait")
	}
	var page struct {
		Seats []models.SeatView `json:"seats"`
	}
	_ = json.Unmarshal(f.ok(warden, "GET", "/api/platform-provider/institution", nil), &page)
	shown := false
	for _, s := range page.Seats {
		shown = shown || (s.UserID == 101 && s.EndError != "" && s.EndRetryAt != nil)
	}
	if !shown {
		t.Fatal("the failure isn't on the institution page", page.Seats)
	}
	changes := f.remote.changes
	w.EndDepartedAccess(ctx)
	if f.remote.changes != changes || f.count("platform_seat_assignments", failed, 1, "50 seconds", "70 seconds") != 1 {
		t.Fatal("the sweep tried again before the wait was over")
	}
	due := "UPDATE provider.platform_seat_assignments SET end_retry_at=now() WHERE user_id=101"
	coreExec(t, f.owner, due)
	w.EndDepartedAccess(ctx)
	if f.count("platform_seat_assignments", failed, 2, "110 seconds", "130 seconds") != 1 {
		t.Fatal("second failure didn't double the wait")
	}

	f.remote.failChange = false
	coreExec(t, f.owner, due)
	w.EndDepartedAccess(ctx)
	if f.count("platform_seat_assignments", "user_id=101 AND status='consumed' AND end_attempts=0 AND end_error='' AND end_retry_at IS NULL") != 1 {
		t.Fatal("deleted resident's seat not closed, or the failure not cleared")
	}
	if f.count("platform_course_assignments", "user_id=101 AND desired='inactive' AND observed='inactive'") != 1 {
		t.Fatal("deleted resident's enrollment not suspended")
	}
	if f.count("platform_course_events", "user_id=101 AND actor_id=8 AND action='platform_access_ended_consumed_resident_deleted'") != 1 {
		t.Fatal("access ending not recorded under the enrolling administrator with the reason")
	}
	if f.count("provider_user_mappings", "user_id=101 AND deleted_at IS NOT NULL") != 1 || f.count("provider_user_mappings", "user_id=101 AND deleted_at IS NULL") != 0 {
		t.Fatal("deleted resident's link not removed")
	}
	if f.count("platform_seat_assignments", "user_id=102 AND status='active'") != 1 || f.count("provider_user_mappings", "user_id=102 AND deleted_at IS NULL") != 1 || f.count("platform_course_assignments", "user_id=102 AND desired='active'") != 1 {
		t.Fatal("another resident was changed")
	}

	w.EndDepartedAccess(ctx)
	if f.count("platform_course_events", "user_id=101 AND action LIKE 'platform_access_ended%'") != 1 {
		t.Fatal("a later sweep ended access again")
	}
}

// TestMovedResidentLosesPlatformAccess checks that a resident core moves to
// another facility has their old facility's access ended by the sweep, and
// keeps their account link for wherever they're enrolled next.
func TestMovedResidentLosesPlatformAccess(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	f.enroll(102, "5")
	coreExec(t, f.owner, "UPDATE public.users SET facility_id=2 WHERE id=101")
	ctx := context.Background()
	w := NewWorker(f.cfg)
	w.EndDepartedAccess(ctx)
	if f.count("platform_seat_assignments", "user_id=101 AND status='consumed'") != 1 {
		t.Fatal("moved resident's seat at the old facility not closed")
	}
	if f.count("platform_course_assignments", "user_id=101 AND desired='inactive' AND observed='inactive'") != 1 {
		t.Fatal("moved resident's enrollment not suspended")
	}
	if f.count("platform_course_events", "user_id=101 AND action='platform_access_ended_consumed_resident_moved'") != 1 {
		t.Fatal("access ending not recorded with the reason")
	}
	if f.count("provider_user_mappings", "user_id=101 AND deleted_at IS NULL") != 1 {
		t.Fatal("moved resident's account link removed")
	}
	if f.count("platform_seat_assignments", "user_id=102 AND status='active'") != 1 {
		t.Fatal("another resident was changed")
	}
	w.EndDepartedAccess(ctx)
	if f.count("platform_course_events", "user_id=101 AND action LIKE 'platform_access_ended%'") != 1 {
		t.Fatal("a later sweep ended access again")
	}
}

// TestMovedThenDeletedResidentLosesPlatformAccess: a resident moved to
// another facility and then deleted before the sweep still loses access.
func TestMovedThenDeletedResidentLosesPlatformAccess(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	coreExec(t, f.owner, "UPDATE public.users SET facility_id=2, deleted_at=now() WHERE id=101")
	NewWorker(f.cfg).EndDepartedAccess(context.Background())
	if f.count("platform_seat_assignments", "user_id=101 AND status='consumed'") != 1 {
		t.Fatal("moved-then-deleted resident's seat not closed")
	}
	if f.count("platform_course_events", "user_id=101 AND action='platform_access_ended_consumed_resident_deleted'") != 1 {
		t.Fatal("access ending not recorded")
	}
}

// TestMovedResidentKeepsTheNewFacilitysEnrollment checks ending a moved
// resident's access at the old facility leaves alone a Canvas enrollment
// their new facility wants active, since Canvas courses span facilities.
func TestMovedResidentKeepsTheNewFacilitysEnrollment(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	var old models.CourseAssignment
	f.db.Where("user_id=101").Take(&old)
	coreExec(t, f.owner, "UPDATE public.users SET facility_id=2 WHERE id=101")
	// The new facility enrolled them in the same course before the old
	// facility's access was ended.
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired,observed,updated_at) VALUES (1,2,'5',101,$1,'active','active',now())`, old.EnrollmentID)
	NewWorker(f.cfg).EndDepartedAccess(context.Background())
	if f.count("platform_seat_assignments", "user_id=101 AND status IN ('consumed','released')") != 1 {
		t.Fatal("old facility's seat not closed")
	}
	if f.remote.state(old.EnrollmentID) != "active" {
		t.Fatal("suspended the enrollment the new facility wants active")
	}
}

// TestDeletedResidentLinkWaitsForQueuedWork checks the link removal waits
// for a change holding the resident's facility lock, and keeps the link
// when that change queued an operation for them.
func TestDeletedResidentLinkWaitsForQueuedWork(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	f.enroll(101, "5")
	// Access already ended, so only the link is left to remove.
	coreExec(t, f.owner, "UPDATE provider.platform_seat_assignments SET status='consumed' WHERE user_id=101")
	coreExec(t, f.owner, "UPDATE public.users SET deleted_at=now() WHERE id=101")

	tx, err := f.owner.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('platform-access/1/1',0))"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO provider.platform_course_operations(operation_key,provider_id,facility_id,course_id,user_id,action,revision,actor_id)
		VALUES ('suspend/test/101',1,1,'5',101,'suspend',1,8)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		NewWorker(f.cfg).EndDepartedAccess(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the link removal didn't wait for the facility lock")
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the link removal never finished")
	}
	if f.count("provider_user_mappings", "user_id=101 AND deleted_at IS NULL") != 1 {
		t.Fatal("link removed while an operation was queued for the resident")
	}
}
