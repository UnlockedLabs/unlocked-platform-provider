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

// WithdrawnCourseSuspensions are the confirmed and failed course-wide
// suspensions of withdrawn courses at the course's current revision, last
// changed before before.
func (q *Queries) WithdrawnCourseSuspensions(before time.Time) ([]models.CourseOperation, error) {
	var ops []models.CourseOperation
	err := q.tx.Table("platform_course_operations o").Select("o.*").
		Joins("JOIN platform_course_policies p ON o.provider_id=p.provider_id AND o.facility_id=p.facility_id AND o.course_id=p.course_id AND o.revision=p.revision").
		Where("p.decision='withdrawn' AND o.action='suspend' AND o.user_id=0 AND o.status IN ('confirmed','failed') AND o.updated_at < ?", before).
		Order("o.id").Scan(&ops).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "course operations")
	}
	return ops, nil
}

// RequeueRecheck queues operation o again as a re-check, unless it changed
// since it was read.
func (q *Queries) RequeueRecheck(o models.CourseOperation) error {
	err := q.tx.Model(&models.CourseOperation{}).Where("id=? AND status=? AND attempts=?", o.ID, o.Status, o.Attempts).
		Updates(map[string]any{"status": "pending", "attempts": 0, "next_at": time.Now(), "recheck": true}).Error
	if err != nil {
		return newUpdateDBError(err, "course operation")
	}
	return nil
}

// ClaimOrder is which operation ClaimCourseOperation claims: one pending, or
// failed with fewer than MaxAttempts tries, due now; those whose action is
// in First go first, re-checks last if RechecksLast, then oldest first.
type ClaimOrder struct {
	MaxAttempts  int
	First        []string
	RechecksLast bool
}

// ClaimCourseOperation claims the next operation due by order, marking it
// running. claimed is false when none is due or another worker claimed it
// first.
func (db *DB) ClaimCourseOperation(ctx context.Context, order ClaimOrder) (o models.CourseOperation, claimed bool, err error) {
	tx := db.WithContext(ctx)
	q := tx.Where("(status='pending' OR (status='failed' AND attempts<?)) AND next_at <= ?", order.MaxAttempts, time.Now())
	if len(order.First) > 0 {
		q = q.Select("*, action IN ? AS goes_first", order.First).Order("goes_first DESC")
	}
	if order.RechecksLast {
		q = q.Order("recheck")
	}
	if err := q.Order("id").First(&o).Error; err != nil {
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

// Outcome is how a running operation ended: its status and message, the
// enrollments left unresolved, when it may run again, and its attempts.
type Outcome struct {
	Status, Message string
	Unresolved      int
	NextAt          time.Time
	Attempts        int
}

// FinishCourseOperation records running operation id's outcome.
func (db *DB) FinishCourseOperation(ctx context.Context, id uint, out Outcome) error {
	changes := map[string]any{"status": out.Status, "message": out.Message, "unresolved": out.Unresolved, "next_at": out.NextAt, "attempts": out.Attempts, "updated_at": time.Now()}
	if err := db.WithContext(ctx).Model(&models.CourseOperation{}).Where("id=? AND status='running'", id).Updates(changes).Error; err != nil {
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

// CountApprovedCourses counts those of courses, other than except,
// approved at the facility.
func (q *Queries) CountApprovedCourses(provider, facility uint, courses []string, except string) (int64, error) {
	var n int64
	if err := q.tx.Model(&models.CoursePolicy{}).Where("provider_id=? AND facility_id=? AND course_id IN ? AND course_id<>? AND decision='approved'", provider, facility, courses, except).Count(&n).Error; err != nil {
		return 0, newGetRecordsDBError(err, "course decisions")
	}
	return n, nil
}

// CountWantedAssignments counts the resident's assignments on the platform,
// at any facility, to courses other than except that are wanted active.
func (q *Queries) CountWantedAssignments(provider, user uint, except string) (int64, error) {
	var n int64
	if err := q.tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND user_id=? AND course_id<>? AND desired='active'", provider, user, except).Count(&n).Error; err != nil {
		return 0, newGetRecordsDBError(err, "course assignments")
	}
	return n, nil
}

// RecordAccountDeactivated records that the operation switched the
// resident's platform account off to take its course away.
func (db *DB) RecordAccountDeactivated(ctx context.Context, o models.CourseOperation, user uint) error {
	if err := db.WithContext(ctx).Create(&models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: user, ActorID: o.ActorID, Action: "platform_account_deactivated"}).Error; err != nil {
		return newCreateDBError(err, "course event")
	}
	return nil
}
