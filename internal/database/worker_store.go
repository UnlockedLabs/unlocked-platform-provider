package database

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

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
// withdrawn course's suspension at its current revision confirmed before
// before, so enrollments made at the platform since are found. Older
// revisions' suspensions are left alone: the current one covers the course.
func (db *DB) RequeueWithdrawnCourseSuspensions(ctx context.Context, before time.Time) error {
	err := db.WithContext(ctx).Exec(`UPDATE lms_course_operations o SET status='pending', attempts=0, next_at=now(), recheck=true
		FROM lms_course_policies p
		WHERE p.decision='withdrawn' AND o.provider_id=p.provider_id AND o.facility_id=p.facility_id AND o.course_id=p.course_id
		AND o.revision=p.revision AND o.action='suspend' AND o.user_id=0 AND o.status='confirmed' AND o.updated_at < ?`, before).Error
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
	if err := tx.Where("(status='pending' OR (status='failed' AND attempts<?)) AND next_at <= ?", maxOperationAttempts, time.Now()).Order("action='resume' DESC, recheck, id").First(&o).Error; err != nil {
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

// resumeAllowed reports whether a queued resume still applies: the seat,
// the course's approval at the resume's revision and the resident's access
// are unchanged. A database error is returned, so the resume is retried
// rather than cancelled.
func resumeAllowed(tx *gorm.DB, o models.CourseOperation) (bool, error) {
	if err := checkResumeSeat(tx, o.ProviderID, o.FacilityID, o.UserID); err != nil {
		if errors.Is(err, ErrNoActiveSeat) || errors.Is(err, ErrSeatOutsideTerm) {
			return false, nil
		}
		return false, err
	}
	var p models.CoursePolicy
	if err := tx.Where("provider_id=? AND facility_id=? AND course_id=? AND decision='approved' AND revision=?", o.ProviderID, o.FacilityID, o.CourseID, o.Revision).First(&p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, newGetRecordsDBError(err, "course decision")
	}
	var n int64
	if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired='active'", o.ProviderID, o.FacilityID, o.CourseID, o.UserID).Count(&n).Error; err != nil {
		return false, newGetRecordsDBError(err, "course assignments")
	}
	return n > 0, nil
}

// stillResuming refuses with ErrSuperseded when a queued resume no longer
// applies, or the error that stopped resumeAllowed checking.
func stillResuming(tx *gorm.DB, o models.CourseOperation) error {
	ok, err := resumeAllowed(tx, o)
	if err != nil {
		return err
	}
	if !ok {
		return newBadRequestDBError(ErrSuperseded, ErrSuperseded.Error())
	}
	return nil
}

// CheckResumeStillApplies is stillResuming outside a transaction.
func (db *DB) CheckResumeStillApplies(ctx context.Context, o models.CourseOperation) error {
	return stillResuming(db.WithContext(ctx), o)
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

// EnrollmentChange is one resident's enrollment an operation suspends or
// resumes: the resident and their platform account, the enrollment and its
// state as the platform listed it, and the state the operation wants.
type EnrollmentChange struct {
	User         uint
	StudentID    string
	EnrollmentID string
	Observed     string
	Desired      string
}

// PrepareEnrollmentChange checks, before the platform call, that the
// operation still applies to the enrollment and records the assignment the
// operation wants. apply is false when a later approval keeps the resident's
// access, so the platform is left as it is, or when the platform already has
// the enrollment as wanted and it's recorded so, so nothing is written. Platform changes are serialized
// with policy changes: a withdrawal acknowledged after an in-flight resume
// always queues a later suspension, never a stale activation.
func (db *DB) PrepareEnrollmentChange(ctx context.Context, o models.CourseOperation, ch EnrollmentChange) (apply bool, err error) {
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, o.ProviderID, o.FacilityID); err != nil {
			return err
		}
		m, err := accountMappings(tx, o.ProviderID, ch.StudentID)
		if err != nil {
			return newGetRecordsDBError(err, "account links")
		}
		if len(m) != 1 || m[0].UserID != ch.User || m[0].FacilityID != o.FacilityID {
			return newBadRequestDBError(ErrMappingChanged, ErrMappingChanged.Error())
		}
		if o.Action == "resume" {
			if err := stillResuming(tx, o); err != nil {
				return err
			}
		}
		if o.Action == "suspend" {
			var policy models.CoursePolicy
			if err := tx.Where("provider_id=? AND facility_id=? AND course_id=?", o.ProviderID, o.FacilityID, o.CourseID).First(&policy).Error; err != nil {
				return newNotFoundDBError(err, "course decision")
			}
			if policy.Decision == "approved" && policy.Revision > o.Revision {
				var n int64
				if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=? AND desired='active'", o.ProviderID, o.FacilityID, ch.EnrollmentID).Count(&n).Error; err != nil {
					return newGetRecordsDBError(err, "course assignments")
				}
				if n > 0 {
					return nil
				}
			}
		}
		// Already recorded as the platform has it and as wanted: nothing
		// to change, record or verify again, as on most re-checks.
		if ch.Observed == ch.Desired {
			var n int64
			if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=? AND course_id=? AND user_id=? AND desired=? AND observed=?", o.ProviderID, o.FacilityID, ch.EnrollmentID, o.CourseID, ch.User, ch.Desired, ch.Observed).Count(&n).Error; err != nil {
				return newGetRecordsDBError(err, "course assignments")
			}
			if n > 0 {
				return nil
			}
		}
		row := models.CourseAssignment{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: ch.User, EnrollmentID: ch.EnrollmentID, Desired: ch.Desired, Observed: ch.Observed, UpdatedAt: time.Now()}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "enrollment_id"}}, DoUpdates: clause.AssignmentColumns([]string{"desired", "observed", "updated_at"})}).Create(&row).Error; err != nil {
			return newUpdateDBError(err, "requested course assignment")
		}
		apply = true
		return nil
	})
	return apply, err
}

// RecordEnrollmentChange records the enrollment's state as the platform
// now has it, after the platform call, with its verified event. When the
// platform replaced the enrollment (Canvas converting one under another
// role), the assignment moves from previousID to enrollmentID, so the old
// enrollment, concluded there, isn't left recorded as wanted. A resume
// that stopped applying while the call ran is recorded all the same, since
// the platform has made the change, as no longer wanted with a suspension
// queued to close it, and ErrSuperseded is returned.
func (db *DB) RecordEnrollmentChange(ctx context.Context, o models.CourseOperation, user uint, previousID, enrollmentID, observed string) error {
	superseded := false
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, o.ProviderID, o.FacilityID); err != nil {
			return err
		}
		if o.Action == "resume" {
			ok, err := resumeAllowed(tx, o)
			if err != nil {
				return err
			}
			superseded = !ok
		}
		if previousID != enrollmentID {
			if err := replaceAssignment(tx, o, user, previousID, enrollmentID); err != nil {
				return err
			}
		}
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=?", o.ProviderID, o.FacilityID, enrollmentID).Updates(map[string]any{"observed": observed, "updated_at": time.Now()}).Error; err != nil {
			return newUpdateDBError(err, "course assignment")
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: user, ActorID: o.ActorID, Action: observed + "_verified"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		if !superseded {
			return nil
		}
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=?", o.ProviderID, o.FacilityID, enrollmentID).Updates(map[string]any{"desired": "inactive", "updated_at": time.Now()}).Error; err != nil {
			return newUpdateDBError(err, "course assignment")
		}
		return enqueueResidentSuspend(tx, o.ProviderID, o.FacilityID, o.ActorID, user, o.CourseID)
	})
	if err != nil {
		return err
	}
	if superseded {
		return newBadRequestDBError(ErrSuperseded, ErrSuperseded.Error())
	}
	return nil
}

// replaceAssignment moves the resident's assignment from enrollment previous
// to its replacement, keeping what's wanted of it. An assignment already
// recorded under the replacement is stale and goes.
func replaceAssignment(tx *gorm.DB, o models.CourseOperation, user uint, previous, replacement string) error {
	if err := tx.Where("provider_id=? AND facility_id=? AND enrollment_id=?", o.ProviderID, o.FacilityID, replacement).Delete(&models.CourseAssignment{}).Error; err != nil {
		return newDeleteDBError(err, "course assignment")
	}
	r := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=?", o.ProviderID, o.FacilityID, previous).Updates(map[string]any{"enrollment_id": replacement, "updated_at": time.Now()})
	if r.Error != nil {
		return newUpdateDBError(r.Error, "course assignment")
	}
	if r.RowsAffected > 0 {
		return nil
	}
	row := models.CourseAssignment{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: user, EnrollmentID: replacement, Desired: "active", UpdatedAt: time.Now()}
	if err := tx.Create(&row).Error; err != nil {
		return newCreateDBError(err, "course assignment")
	}
	return nil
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

// ResumeAwaitingSignIn returns a resident without a platform account to
// awaiting their first sign-in, which gives them the course again.
func (db *DB) ResumeAwaitingSignIn(ctx context.Context, o models.CourseOperation) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, o.ProviderID, o.FacilityID); err != nil {
			return err
		}
		if err := stillResuming(tx, o); err != nil {
			return err
		}
		r := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND enrollment_id=?", o.ProviderID, o.FacilityID, o.CourseID, o.UserID, AwaitingEnrollmentID(o.CourseID, o.UserID)).Updates(map[string]any{"observed": ObservedAwaitingSignIn, "updated_at": time.Now()})
		if r.Error != nil {
			return newUpdateDBError(r.Error, "course assignment")
		}
		if r.RowsAffected == 0 {
			return newBadRequestDBError(ErrAssignmentGone, ErrAssignmentGone.Error())
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: o.ProviderID, FacilityID: o.FacilityID, CourseID: o.CourseID, UserID: o.UserID, ActorID: o.ActorID, Action: "resumed_awaiting_sign_in"}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		return nil
	})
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
