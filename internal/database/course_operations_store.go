package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// SaveCourseDecision records an approval or withdrawal. Withdrawal marks the
// course's assignments inactive and queues a suspension.
func (db *DB) SaveCourseDecision(ctx context.Context, provider, facility, actor uint, course, decision string) error {
	if decision != "approved" && decision != "withdrawn" {
		return newBadRequestDBError(ErrInvalidDecision, ErrInvalidDecision.Error())
	}
	return db.saveCourseDecision(ctx, provider, facility, actor, course, decision, false)
}

// WithdrawUndecidedCourse withdraws a course found on an enforced platform,
// as SaveCourseDecision does, but only while it has no decision: one saved
// since the caller looked, such as an approval, is kept.
func (db *DB) WithdrawUndecidedCourse(ctx context.Context, provider, facility, actor uint, course string) error {
	return db.saveCourseDecision(ctx, provider, facility, actor, course, "withdrawn", true)
}

func (db *DB) saveCourseDecision(ctx context.Context, provider, facility, actor uint, course, decision string, onlyIfNone bool) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, facility); err != nil {
			return err
		}
		var p models.CoursePolicy
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, course).First(&p).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return newGetRecordsDBError(err, "course decision")
		}
		if err == nil && (p.Decision == decision || onlyIfNone) {
			return nil
		}
		p = models.CoursePolicy{ProviderID: provider, FacilityID: facility, CourseID: course, Decision: decision, ActorID: actor, Revision: p.Revision + 1, UpdatedAt: time.Now()}
		if err = tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "course_id"}}, DoUpdates: clause.AssignmentColumns([]string{"decision", "actor_id", "revision", "updated_at"})}).Create(&p).Error; err != nil {
			return newUpdateDBError(err, "course decision")
		}
		if err = tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: course, ActorID: actor, Action: decision}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		if decision == "withdrawn" {
			if err = tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, course).Update("desired", "inactive").Error; err != nil {
				return newUpdateDBError(err, "course assignments")
			}
			return enqueue(tx, p, actor, "suspend", 0)
		}
		return nil
	})
}

func enqueue(tx *gorm.DB, p models.CoursePolicy, actor uint, action string, user uint) error {
	o := models.CourseOperation{Key: fmt.Sprintf("%d/%d/%s/%d/%s/%d", p.ProviderID, p.FacilityID, p.CourseID, p.Revision, action, user), ProviderID: p.ProviderID, FacilityID: p.FacilityID, CourseID: p.CourseID, UserID: user, Action: action, Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()}
	if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "operation_key"}}, DoNothing: true}).Create(&o).Error; err != nil {
		return newCreateDBError(err, "course operation")
	}
	return nil
}

// enqueueResidentSuspend queues closing one resident's enrollment in the
// course, made at the platform while a check came to refuse it. A withdrawn
// course's own suspension already covers everyone in it. Each gets a key of
// its own, as a resume does: an earlier one may have finished already.
func enqueueResidentSuspend(tx *gorm.DB, provider, facility, actor, user uint, course string) error {
	var p models.CoursePolicy
	err := tx.Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, course).First(&p).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return newGetRecordsDBError(err, "course decision")
	}
	if p.Decision == "withdrawn" {
		return nil
	}
	o := models.CourseOperation{Key: fmt.Sprintf("suspend/%d/%d", user, time.Now().UnixNano()), ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, Action: "suspend", Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()}
	if err := tx.Create(&o).Error; err != nil {
		return newCreateDBError(err, "course operation")
	}
	return nil
}

// ResumeCourseAccess queues reactivation of a resident's confirmed-suspended
// enrollment.
func (db *DB) ResumeCourseAccess(ctx context.Context, provider, facility, actor, user uint, course string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, facility); err != nil {
			return err
		}
		if _, err := residentPolicyRole(tx, provider, facility); err != nil {
			return err
		}
		if err := checkResumeSeat(tx, provider, facility, user); err != nil {
			return err
		}
		var p models.CoursePolicy
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("provider_id=? AND facility_id=? AND course_id=? AND decision='approved'", provider, facility, course).First(&p).Error; err != nil {
			return refuseIfNotFound(err, ErrCourseNotApproved, "course decision")
		}
		var count int64
		if err := tx.Model(&models.Resident{}).Where("id=? AND facility_id=? AND role='student'", user, facility).Count(&count).Error; err != nil {
			return newGetRecordsDBError(err, "resident")
		}
		if count != 1 {
			return newBadRequestDBError(ErrResidentOutsideFacility, ErrResidentOutsideFacility.Error())
		}
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND observed='inactive'", provider, facility, course, user).Count(&count).Error; err != nil {
			return newGetRecordsDBError(err, "course assignments")
		}
		if count == 0 {
			return newBadRequestDBError(ErrNoSuspendedEnrollment, ErrNoSuspendedEnrollment.Error())
		}
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=?", provider, facility, course, user).Update("desired", "active").Error; err != nil {
			return newUpdateDBError(err, "course assignments")
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, ActorID: actor, Action: "resume_requested"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		// A resume after a later suspension needs a fresh durable request.
		o := models.CourseOperation{Key: fmt.Sprintf("resume/%d/%d", user, time.Now().UnixNano()), ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, Action: "resume", Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()}
		if err := tx.Create(&o).Error; err != nil {
			return newCreateDBError(err, "course operation")
		}
		return nil
	})
}

// RetryCourseOperation queues a failed operation again.
func (db *DB) RetryCourseOperation(ctx context.Context, provider, facility, actor, id uint) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var o models.CourseOperation
		if err := tx.Where("id=? AND provider_id=? AND facility_id=? AND status='failed'", id, provider, facility).First(&o).Error; err != nil {
			return newNotFoundDBError(err, "failed operation")
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: o.CourseID, UserID: o.UserID, ActorID: actor, Action: "operation_retry"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		// Only while still failed: the worker may have claimed it since.
		r := tx.Model(&models.CourseOperation{}).Where("id=? AND status='failed'", o.ID).Updates(map[string]any{"status": "pending", "attempts": 0, "next_at": time.Now(), "actor_id": actor, "recheck": false})
		if r.Error != nil {
			return newUpdateDBError(r.Error, "course operation")
		}
		if r.RowsAffected == 0 {
			return newBadRequestDBError(ErrOperationRetrying, ErrOperationRetrying.Error())
		}
		return nil
	})
}

// DismissCourseOperation stops a failed operation for one resident that
// staff have given up on. note says why on its row; the platform is left as
// it is. A dismissed resume returns the resident's course to suspended, so
// it can be resumed again, unless another resume of it is queued. A
// course-wide suspension can't be dismissed: the sweep re-checks a withdrawn
// course only through it.
func (db *DB) DismissCourseOperation(ctx context.Context, provider, facility, actor, id uint, note string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, facility); err != nil {
			return err
		}
		var o models.CourseOperation
		if err := tx.Where("id=? AND provider_id=? AND facility_id=? AND status='failed'", id, provider, facility).First(&o).Error; err != nil {
			return newNotFoundDBError(err, "failed operation")
		}
		if o.UserID == 0 {
			return newBadRequestDBError(ErrDismissCourseWide, ErrDismissCourseWide.Error())
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: facility, CourseID: o.CourseID, UserID: o.UserID, ActorID: actor, Action: "operation_dismissed"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		// Only while still failed: the worker may have claimed it since.
		r := tx.Model(&models.CourseOperation{}).Where("id=? AND status='failed'", o.ID).Updates(map[string]any{"status": "cancelled", "message": note, "actor_id": actor})
		if r.Error != nil {
			return newUpdateDBError(r.Error, "course operation")
		}
		if r.RowsAffected == 0 {
			return newBadRequestDBError(ErrOperationRetrying, ErrOperationRetrying.Error())
		}
		if o.Action != "resume" {
			return nil
		}
		var queued int64
		if err := tx.Model(&models.CourseOperation{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND action='resume' AND status IN ? AND id<>?", provider, facility, o.CourseID, o.UserID, []string{"pending", "running", "failed"}, o.ID).Count(&queued).Error; err != nil {
			return newGetRecordsDBError(err, "course operations")
		}
		if queued > 0 {
			return nil
		}
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired='active' AND observed='inactive'", provider, facility, o.CourseID, o.UserID).Update("desired", "inactive").Error; err != nil {
			return newUpdateDBError(err, "course assignments")
		}
		return nil
	})
}

// ReviewedCourse is a course as an enforcement review saw it: its decision
// and revision, and the platform's enrollments in it.
type ReviewedCourse struct {
	ID          string
	Decision    string
	Revision    int
	Enrollments []ReviewedEnrollment
}

type ReviewedEnrollment struct {
	ID        string
	StudentID string
	State     string
}

// EnableEnforcement turns on enforcement from a review the caller read from
// the platform beforehand: unreviewed courses are withdrawn and suspended,
// and the reviewed enrollments of approved courses are recorded. A course
// decided since the review is refused.
func (db *DB) EnableEnforcement(ctx context.Context, provider, facility, actor uint, courses []ReviewedCourse) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, facility); err != nil {
			return err
		}
		var settingBefore models.CourseSetting
		if err := tx.Where("provider_id=? AND facility_id=?", provider, facility).First(&settingBefore).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return newGetRecordsDBError(err, "course settings")
		}
		if settingBefore.Enabled {
			return newBadRequestDBError(ErrEnforcementEnabled, ErrEnforcementEnabled.Error())
		}
		for _, c := range courses {
			var current models.CoursePolicy
			if err := tx.Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, c.ID).First(&current).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return newGetRecordsDBError(err, "course decision")
			}
			if current.Revision != c.Revision {
				return newBadRequestDBError(ErrApprovalsChanged, ErrApprovalsChanged.Error())
			}
			if c.Decision != "approved" {
				current = models.CoursePolicy{ProviderID: provider, FacilityID: facility, CourseID: c.ID, Decision: "withdrawn", Revision: current.Revision + 1, ActorID: actor, UpdatedAt: time.Now()}
				if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "course_id"}}, DoUpdates: clause.AssignmentColumns([]string{"decision", "revision", "actor_id", "updated_at"})}).Create(&current).Error; err != nil {
					return newUpdateDBError(err, "course decision")
				}
				if err := enqueue(tx, current, actor, "suspend", 0); err != nil {
					return err
				}
			}
		}
		mapping, err := residentMappings(tx, provider)
		if err != nil {
			return newGetRecordsDBError(err, "account links")
		}
		for _, c := range courses {
			if c.Decision != "approved" {
				continue
			}
			for _, enrollment := range c.Enrollments {
				m := mapping[enrollment.StudentID]
				if len(m) != 1 || m[0].FacilityID != facility {
					continue
				}
				desired := "inactive"
				if enrollment.State == "active" {
					desired = "active"
				}
				a := models.CourseAssignment{ProviderID: provider, FacilityID: facility, CourseID: c.ID, UserID: m[0].UserID, EnrollmentID: enrollment.ID, Desired: desired, Observed: enrollment.State, UpdatedAt: time.Now()}
				if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "enrollment_id"}}, DoNothing: true}).Create(&a).Error; err != nil {
					return newCreateDBError(err, "course assignment")
				}
			}
		}
		setting := models.CourseSetting{ProviderID: provider, FacilityID: facility, Enabled: true, ActorID: actor, UpdatedAt: time.Now()}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}}, DoUpdates: clause.AssignmentColumns([]string{"enabled", "actor_id", "updated_at"})}).Create(&setting).Error; err != nil {
			return newUpdateDBError(err, "course settings")
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: facility, ActorID: actor, Action: "enforcement_enabled"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		return nil
	})
}

// checkResumeSeat refuses resuming the resident's access on their seat,
// with ErrNoActiveSeat or ErrSeatOutsideTerm: a platform with seat
// allocations needs the resident's active seat, on an enabled allocation,
// within the allocation's and its agreement's terms on today at the
// facility. Resuming and the worker's resume both use it, with the caller's
// transaction (or *gorm.DB).
func checkResumeSeat(tx *gorm.DB, provider, facility, user uint) error {
	var allocations int64
	if err := tx.Table("lms_allocations").Where("provider_id=? AND facility_id=?", provider, facility).Count(&allocations).Error; err != nil {
		return newGetRecordsDBError(err, "allocations")
	}
	if allocations == 0 {
		return nil
	}
	seats := func() *gorm.DB {
		return tx.Table("lms_seat_assignments ss").Joins("JOIN lms_allocations a ON a.id=ss.allocation_id").
			Where("a.provider_id=? AND a.facility_id=? AND a.enabled AND ss.user_id=? AND ss.status='active'", provider, facility, user)
	}
	var active int64
	if err := seats().Count(&active).Error; err != nil {
		return newGetRecordsDBError(err, "seats")
	}
	if active != 1 {
		return newBadRequestDBError(ErrNoActiveSeat, ErrNoActiveSeat.Error())
	}
	today, err := facilityToday(tx, facility)
	if err != nil {
		return err
	}
	var current int64
	if err := seats().Where("a.starts_at IS NULL OR (a.starts_at<=? AND a.ends_at>?)", today, today).
		Joins("LEFT JOIN lms_subscriptions sub ON sub.id=a.subscription_id").
		Where("a.subscription_id IS NULL OR (sub.id IS NOT NULL AND (sub.starts_at IS NULL OR sub.starts_at<=?) AND (sub.ends_at IS NULL OR sub.ends_at>?))", today, today).
		Count(&current).Error; err != nil {
		return newGetRecordsDBError(err, "seats")
	}
	if current != 1 {
		return newBadRequestDBError(ErrSeatOutsideTerm, ErrSeatOutsideTerm.Error())
	}
	return nil
}
