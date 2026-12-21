package database

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// RequeueStaleOperations returns operations running since before to
// pending: an interrupted worker lease, never a discarded withdrawal.
func (db *DB) RequeueStaleOperations(ctx context.Context, before time.Time) error {
	if err := db.WithContext(ctx).Model(&models.CourseOperation{}).Where("status='running' AND updated_at < ?", before).Updates(map[string]any{"status": "pending", "next_at": time.Now()}).Error; err != nil {
		return newUpdateDBError(err, "course operations")
	}
	return nil
}

func (db *DB) GetEnabledCourseSettings(ctx context.Context) ([]models.CourseSetting, error) {
	var settings []models.CourseSetting
	if err := db.WithContext(ctx).Where("enabled=true").Find(&settings).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course settings")
	}
	return settings, nil
}

// CourseHasDecision reports whether the course has been approved or
// withdrawn at the facility.
func (db *DB) CourseHasDecision(ctx context.Context, provider, facility uint, course string) (bool, error) {
	var count int64
	if err := db.WithContext(ctx).Model(&models.CoursePolicy{}).Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, course).Count(&count).Error; err != nil {
		return false, newGetRecordsDBError(err, "course decision")
	}
	return count > 0, nil
}

// RequeueWithdrawnCourseSuspensions queues again, as a re-check, each
// withdrawn course's suspension at its current revision last finished
// before before, so enrollments made at the platform since are found. One
// that failed with no retries left is queued again too: it still closes
// the enrollments it can. Older revisions' suspensions are left alone: the
// current one covers the course.
func (db *DB) RequeueWithdrawnCourseSuspensions(ctx context.Context, before time.Time) error {
	err := db.WithContext(ctx).Exec(`UPDATE lms_course_operations o SET status='pending', attempts=0, next_at=now(), recheck=true
		FROM lms_course_policies p
		WHERE p.decision='withdrawn' AND o.provider_id=p.provider_id AND o.facility_id=p.facility_id AND o.course_id=p.course_id
		AND o.revision=p.revision AND o.action='suspend' AND o.user_id=0
		AND (o.status='confirmed' OR (o.status='failed' AND o.attempts >= ?)) AND o.updated_at < ?`, maxOperationAttempts, before).Error
	if err != nil {
		return newUpdateDBError(err, "course operations")
	}
	return nil
}

// maxOperationAttempts is how many times the worker tries an operation
// before leaving it failed for staff to retry.
const maxOperationAttempts = 5

// ClaimCourseOperation claims the next operation due, pending or failed with
// retries left, by marking it running. claimed is false when none is due or
// another worker claimed it first. Resumes go first, then other new work,
// and the sweep's re-checks of withdrawn courses last, so a backlog of them
// never holds up a resident's access.
func (db *DB) ClaimCourseOperation(ctx context.Context) (o models.CourseOperation, claimed bool, err error) {
	tx := db.WithContext(ctx)
	if err := tx.Where("(status='pending' OR (status='failed' AND attempts<?)) AND next_at <= ?", maxOperationAttempts, time.Now()).Order("action IN ('resume','move_role') DESC, recheck, id").First(&o).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return o, false, nil
		}
		return o, false, newGetRecordsDBError(err, "course operations")
	}
	r := tx.Model(&models.CourseOperation{}).Where("id=? AND status=? AND attempts=?", o.ID, o.Status, o.Attempts).Updates(map[string]any{"status": "running", "attempts": o.Attempts + 1, "updated_at": time.Now()})
	if r.Error != nil {
		return o, false, newUpdateDBError(r.Error, "course operation")
	}
	if r.RowsAffected != 1 {
		return o, false, nil
	}
	o.Attempts++
	return o, true, nil
}

// TouchCourseOperation renews a running operation's lease.
func (db *DB) TouchCourseOperation(ctx context.Context, id uint) error {
	if err := db.WithContext(ctx).Model(&models.CourseOperation{}).Where("id=?", id).Update("updated_at", time.Now()).Error; err != nil {
		return newUpdateDBError(err, "course operation")
	}
	return nil
}

// FinishCourseOperation records a running operation's outcome. Without retry
// a failed operation's remaining attempts are spent, so it waits for staff
// to retry it.
func (db *DB) FinishCourseOperation(ctx context.Context, o models.CourseOperation, status, message string, unresolved int, retry bool) error {
	changes := map[string]any{"status": status, "message": message, "unresolved": unresolved, "next_at": time.Now().Add(time.Duration(o.Attempts) * time.Minute), "updated_at": time.Now()}
	if !retry {
		changes["attempts"] = max(o.Attempts, maxOperationAttempts)
	}
	if err := db.WithContext(ctx).Model(&models.CourseOperation{}).Where("id=? AND status='running'", o.ID).Updates(changes).Error; err != nil {
		return newUpdateDBError(err, "course operation")
	}
	return nil
}

// GetAwaitingSignInForCourse returns those of users whose assignment to the
// operation's course awaits their first sign-in.
func (db *DB) GetAwaitingSignInForCourse(ctx context.Context, o models.CourseOperation, users []uint) ([]uint, error) {
	var out []uint
	if err := db.WithContext(ctx).Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND observed=? AND user_id IN ?", o.ProviderID, o.FacilityID, o.CourseID, ObservedAwaitingSignIn, users).Distinct().Pluck("user_id", &out).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return out, nil
}

// EndAwaitingSignIn records a suspension's assignments still awaiting first
// sign-in as inactive, except those of unchecked residents: never created at
// the platform, since the resident hasn't signed in.
func (db *DB) EndAwaitingSignIn(ctx context.Context, o models.CourseOperation, unchecked []uint) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, o.ProviderID, o.FacilityID); err != nil {
			return err
		}
		q := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND desired='inactive' AND observed=?", o.ProviderID, o.FacilityID, o.CourseID, ObservedAwaitingSignIn)
		if o.UserID != 0 {
			q = q.Where("user_id=?", o.UserID)
		}
		if len(unchecked) > 0 {
			q = q.Where("user_id NOT IN ?", unchecked)
		}
		if err := q.Updates(map[string]any{"observed": "inactive", "updated_at": time.Now()}).Error; err != nil {
			return newUpdateDBError(err, "course assignments")
		}
		return nil
	})
}

// GetResumingEnrollmentID returns the enrollment ID recorded for the resident
// a resume is for, which the platform may no longer list.
func (db *DB) GetResumingEnrollmentID(ctx context.Context, o models.CourseOperation) (string, bool, error) {
	var ids []string
	if err := db.WithContext(ctx).Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired='active' AND observed<>?", o.ProviderID, o.FacilityID, o.CourseID, o.UserID, ObservedAwaitingSignIn).Pluck("enrollment_id", &ids).Error; err != nil {
		return "", false, newGetRecordsDBError(err, "course assignments")
	}
	if len(ids) != 1 {
		return "", false, nil
	}
	return ids[0], true, nil
}

// GetActiveAssignment is the resident's assignment to the operation's course
// that is wanted and recorded active, if there is one.
func (db *DB) GetActiveAssignment(ctx context.Context, o models.CourseOperation) (models.CourseAssignment, bool, error) {
	var rows []models.CourseAssignment
	if err := db.WithContext(ctx).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired='active' AND observed='active'", o.ProviderID, o.FacilityID, o.CourseID, o.UserID).Order("id DESC").Limit(1).Find(&rows).Error; err != nil {
		return models.CourseAssignment{}, false, newGetRecordsDBError(err, "course assignments")
	}
	if len(rows) == 0 {
		return models.CourseAssignment{}, false, nil
	}
	return rows[0], true, nil
}

// ResidentKeepsOtherAccess reports whether switching the resident's platform
// account off would take more than the operation's course: one of courses,
// those the account still has, is approved at the facility, or another of
// the resident's courses on the platform is still wanted, such as one
// awaiting their sign-in.
func (db *DB) ResidentKeepsOtherAccess(ctx context.Context, o models.CourseOperation, user uint, courses []string) (bool, error) {
	tx := db.WithContext(ctx)
	var n int64
	if len(courses) > 0 {
		if err := tx.Model(&models.CoursePolicy{}).Where("provider_id=? AND facility_id=? AND course_id IN ? AND course_id<>? AND decision='approved'", o.ProviderID, o.FacilityID, courses, o.CourseID).Count(&n).Error; err != nil {
			return false, newGetRecordsDBError(err, "course decisions")
		}
		if n > 0 {
			return true, nil
		}
	}
	if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND user_id=? AND course_id<>? AND desired='active'", o.ProviderID, user, o.CourseID).Count(&n).Error; err != nil {
		return false, newGetRecordsDBError(err, "course assignments")
	}
	return n > 0, nil
}

// RecordAccountDeactivated records that the operation switched the
// resident's platform account off to take its course away.
func (db *DB) RecordAccountDeactivated(ctx context.Context, o models.CourseOperation, user uint) error {
	if err := db.WithContext(ctx).Create(&models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: user, ActorID: o.ActorID, Action: "platform_account_deactivated"}).Error; err != nil {
		return newCreateDBError(err, "course event")
	}
	return nil
}
