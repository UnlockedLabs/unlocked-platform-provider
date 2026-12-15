package database

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// GetActiveResident is an active resident at the facility.
func (db *DB) GetActiveResident(ctx context.Context, user, facility uint) (models.Resident, error) {
	var res models.Resident
	if err := activeResident(db.WithContext(ctx), user, facility).First(&res).Error; err != nil {
		return res, newNotFoundDBError(err, "active resident")
	}
	return res, nil
}

func activeResident(tx *gorm.DB, user, facility uint) *gorm.DB {
	return tx.Where("id=? AND facility_id=? AND role=? AND deactivated_at IS NULL", user, facility, users.Student)
}

// CreateEnrollmentRequest records the request before any platform change,
// or returns the one already recorded for the resident and course, which a
// retry reuses.
func (db *DB) CreateEnrollmentRequest(ctx context.Context, in models.EnrollmentRequest) (models.EnrollmentRequest, error) {
	tx := db.WithContext(ctx)
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&in).Error; err != nil {
		return in, newCreateDBError(err, "enrollment request")
	}
	var req models.EnrollmentRequest
	if err := tx.Where("provider_id=? AND facility_id=? AND user_id=? AND course_id=?", in.ProviderID, in.FacilityID, in.UserID, in.CourseID).First(&req).Error; err != nil {
		// It was just saved, and requests aren't deleted.
		return req, internalDBError(err, "enrollment request")
	}
	return req, nil
}

// HasEndedAssignment reports whether the resident has an earlier assignment
// to the course that's no longer wanted: their access ended or the course
// was withdrawn.
func (db *DB) HasEndedAssignment(ctx context.Context, provider, facility, user uint, course string) (bool, error) {
	var ended int64
	if err := db.WithContext(ctx).Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired<>'active'", provider, facility, course, user).Count(&ended).Error; err != nil {
		return false, newGetRecordsDBError(err, "course assignments")
	}
	return ended > 0, nil
}

// FailEnrollmentRequest records the request's failure. A request that
// succeeded before keeps its success unless overSucceeded is set.
func (db *DB) FailEnrollmentRequest(ctx context.Context, id uint, msg string, overSucceeded bool) error {
	q := db.WithContext(ctx).Model(&models.EnrollmentRequest{}).Where("id=?", id)
	if !overSucceeded {
		q = q.Where("status <> ?", "succeeded")
	}
	if err := q.Updates(map[string]any{"status": "failed", "message": msg, "updated_at": time.Now()}).Error; err != nil {
		return newUpdateDBError(err, "enrollment request")
	}
	return nil
}

// enrollmentGate is every check an enrollment repeats under the scope lock:
// active resident, approved course, enabled allocation with a current
// subscription and term, verified restrictions, and a seat, which it reserves
// when the resident has none.
func enrollmentGate(tx *gorm.DB, provider, f, user, actor uint, course string) (models.Resident, models.Seat, error) {
	var res models.Resident
	var st models.Seat
	if err := activeResident(tx, user, f).First(&res).Error; err != nil {
		return res, st, newNotFoundDBError(err, "active resident")
	}
	var policy models.CoursePolicy
	if err := tx.Where("provider_id=? AND facility_id=? AND course_id=? AND decision='approved'", provider, f, course).First(&policy).Error; err != nil {
		return res, st, refuseIfNotFound(err, ErrCourseNotApproved, "course decision")
	}
	var a models.Allocation
	if err := tx.Where("provider_id=? AND facility_id=? AND enabled", provider, f).First(&a).Error; err != nil {
		return res, st, refuseIfNotFound(err, ErrAllocationRequired, "allocation")
	}
	if _, err := residentPolicyRole(tx, provider, f); err != nil {
		return res, st, err
	}
	today, err := facilityToday(tx, f)
	if err != nil {
		return res, st, err
	}
	if err := checkSubscription(tx, a, today); err != nil {
		return res, st, err
	}
	if a.StartsAt != nil && !models.InTerm(a.StartsAt, a.EndsAt, today) {
		return res, st, newBadRequestDBError(ErrLicenseTermInactive, ErrLicenseTermInactive.Error())
	}
	err = tx.Where("allocation_id=? AND user_id=?", a.ID, res.ID).First(&st).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return res, st, newGetRecordsDBError(err, "seat")
	}
	if st.Status == "ending" {
		return res, st, newBadRequestDBError(ErrSeatEnding, ErrSeatEnding.Error())
	}
	// A consumed seat (one resident per seat) stays this resident's and stays
	// counted, so enrolling them again reopens it without using another.
	if st.Status == "consumed" {
		st.Status = "reserved"
		st.ActorID = actor
		st.UpdatedAt = time.Now()
		if err := tx.Save(&st).Error; err != nil {
			return res, st, newUpdateDBError(err, "seat")
		}
	}
	if st.ID == 0 || st.Status == "released" {
		var used int64
		if err := tx.Model(&models.Seat{}).Where("allocation_id=? AND status<>'released'", a.ID).Count(&used).Error; err != nil {
			return res, st, newGetRecordsDBError(err, "seats")
		}
		if used >= int64(a.Quantity) {
			return res, st, newBadRequestDBError(ErrNoSeatsLeft, ErrNoSeatsLeft.Error())
		}
		st.AllocationID = a.ID
		st.UserID = res.ID
		st.Status = "reserved"
		st.ActorID = actor
		st.UpdatedAt = time.Now()
		if err := tx.Save(&st).Error; err != nil {
			return res, st, newUpdateDBError(err, "seat")
		}
	}
	return res, st, nil
}

func latestAssignment(tx *gorm.DB, provider, f, user uint, course string) (models.CourseAssignment, error) {
	var existing models.CourseAssignment
	err := tx.Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=?", provider, f, course, user).Order("id DESC").First(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return existing, newGetRecordsDBError(err, "course assignment")
	}
	return existing, nil
}

// enrollmentBlocked refuses an enrollment while the resident's earlier
// access to the course is still closing. A withdrawal still running or
// failed doesn't block: it's from an older approval than the one the
// course has now, and it skips residents whose access is wanted again.
func enrollmentBlocked(tx *gorm.DB, provider, f, user uint, course string) error {
	existing, err := latestAssignment(tx, provider, f, user, course)
	if err != nil {
		return err
	}
	if existing.ID != 0 && existing.Desired != "active" && existing.Observed != "inactive" {
		return newBadRequestDBError(ErrEarlierAccessClosing, ErrEarlierAccessClosing.Error())
	}
	return nil
}

// ReserveEnrollmentSeat checks an enrollment can go ahead and reserves the
// resident's seat. It returns the seat's status before, so a failed
// enrollment can give the seat back.
func (db *DB) ReserveEnrollmentSeat(ctx context.Context, provider, f, user, actor uint, course string) (string, error) {
	var prior string
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		// Refusals the platform step would make are made before a seat is
		// reserved.
		if err := enrollmentBlocked(tx, provider, f, user, course); err != nil {
			return err
		}
		if err := tx.Table("lms_seat_assignments sa").Joins("JOIN lms_allocations al ON al.id=sa.allocation_id").Where("al.provider_id=? AND al.facility_id=? AND sa.user_id=?", provider, f, user).Select("sa.status").Scan(&prior).Error; err != nil {
			return newGetRecordsDBError(err, "seat")
		}
		_, _, err := enrollmentGate(tx, provider, f, user, actor, course)
		return err
	})
	return prior, err
}

// GiveBackSeat returns the seat a failed enrollment reserved to the status it
// had before (a consumed seat stays consumed), unless the resident has
// access through another course by now. A seat that was already reserved may
// be another request's, so it's left alone.
func (db *DB) GiveBackSeat(ctx context.Context, provider, f, user uint, prior string) error {
	if prior == "active" || prior == "reserved" {
		return nil
	}
	back := "released"
	if prior == "consumed" {
		back = "consumed"
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		var active int64
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=? AND desired='active'", provider, f, user).Count(&active).Error; err != nil {
			return newGetRecordsDBError(err, "course assignments")
		}
		if active > 0 {
			return nil
		}
		if err := tx.Exec("UPDATE lms_seat_assignments sa SET status=?, updated_at=now() FROM lms_allocations al WHERE al.id=sa.allocation_id AND al.provider_id=? AND al.facility_id=? AND sa.user_id=? AND sa.status='reserved'", back, provider, f, user).Error; err != nil {
			return newUpdateDBError(err, "seat")
		}
		return nil
	})
}

// LinkCreatedAccount records the account just created at the platform for
// a resident who had none. The caller holds the resident's lock, so no other
// enrollment created one meanwhile; one linked some other way since is kept,
// and m set to it.
func (db *DB) LinkCreatedAccount(ctx context.Context, f uint, m *models.UserMapping) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, m.ProviderPlatformID, f); err != nil {
			return err
		}
		current, found, err := accountFor(tx, m.ProviderPlatformID, m.UserID)
		if err != nil {
			return err
		}
		if found {
			if current.ExternalUserID != m.ExternalUserID {
				return newBadRequestDBError(ErrAccountLinkConflict, ErrAccountLinkConflict.Error())
			}
			*m = current
			return nil
		}
		return linkAccount(tx, m)
	})
}

// EnrollmentPlan is what an enrollment's platform call needs: the
// resident's latest assignment to the course, their account, and the
// restriction reference to enroll under.
type EnrollmentPlan struct {
	Existing models.CourseAssignment
	Account  models.UserMapping
	Linked   bool
	Role     string
}

// PrepareEnrollment repeats the enrollment's checks just before the platform
// call and reads what the call needs.
func (db *DB) PrepareEnrollment(ctx context.Context, provider, f, user, actor uint, course string) (EnrollmentPlan, error) {
	var plan EnrollmentPlan
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		if _, _, err := enrollmentGate(tx, provider, f, user, actor, course); err != nil {
			return err
		}
		if err := enrollmentBlocked(tx, provider, f, user, course); err != nil {
			return err
		}
		var err error
		if plan.Existing, err = latestAssignment(tx, provider, f, user, course); err != nil {
			return err
		}
		if plan.Account, plan.Linked, err = accountFor(tx, provider, user); err != nil {
			return err
		}
		plan.Role, err = residentPolicyRole(tx, provider, f)
		return err
	})
	return plan, err
}

// RecordEnrollment records the enrollment the platform made for req, under
// the restriction role the call used: the assignment, the active seat and
// the request's success with message. When the enrollment's checks now
// refuse, because something changed while the platform call ran (the
// course withdrawn, access ended, the allocation or term, the resident, or
// the restriction role), the enrollment is recorded all the same, as no
// longer wanted, a suspension is queued to close it, and the refusal is
// returned wrapped in ErrEnrolledThenRefused.
func (db *DB) RecordEnrollment(ctx context.Context, req *models.EnrollmentRequest, actor uint, role, enrollmentID, observed, message string) error {
	provider, f, user, course := req.ProviderID, req.FacilityID, req.UserID, req.CourseID
	var refused DBError
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		var st models.Seat
		// A savepoint, so a refusal undoes only the checks' own changes.
		err := tx.Transaction(func(tx *gorm.DB) error {
			var err error
			if _, st, err = enrollmentGate(tx, provider, f, user, actor, course); err != nil {
				return err
			}
			if err := enrollmentBlocked(tx, provider, f, user, course); err != nil {
				return err
			}
			// Restrictions applied while the call ran may have verified
			// another role; this enrollment has the old one.
			current, err := residentPolicyRole(tx, provider, f)
			if err != nil {
				return err
			}
			if current != role {
				return newBadRequestDBError(ErrRestrictionsChanged, ErrRestrictionsChanged.Error())
			}
			return nil
		})
		desired := "active"
		if err != nil {
			if !errors.As(err, &refused) || refused.Status >= http.StatusInternalServerError {
				return err
			}
			desired = "inactive"
		}
		// One assignment per resident and course: an earlier one under
		// another enrollment ID (a placeholder awaiting first sign-in, or a
		// Canvas enrollment replaced since) is superseded.
		if err := tx.Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND enrollment_id<>?", provider, f, course, user, enrollmentID).Delete(&models.CourseAssignment{}).Error; err != nil {
			return newDeleteDBError(err, "course assignments")
		}
		assignment := models.CourseAssignment{ProviderID: provider, FacilityID: f, CourseID: course, UserID: user, EnrollmentID: enrollmentID, Desired: desired, Observed: observed, UpdatedAt: time.Now()}
		if err := tx.Where("provider_id=? AND facility_id=? AND enrollment_id=?", provider, f, enrollmentID).Assign(assignment).FirstOrCreate(&assignment).Error; err != nil {
			return newUpdateDBError(err, "course assignment")
		}
		if desired != "active" {
			return enqueueResidentSuspend(tx, provider, f, actor, user, course)
		}
		st.Status = "active"
		st.UpdatedAt = time.Now()
		if err := tx.Save(&st).Error; err != nil {
			return newUpdateDBError(err, "seat")
		}
		req.Status = "succeeded"
		req.Message = message
		req.EnrollmentID = enrollmentID
		req.ActorID = actor
		req.UpdatedAt = time.Now()
		if err := tx.Save(req).Error; err != nil {
			return newUpdateDBError(err, "enrollment request")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if refused.InternalErr != nil {
		return fmt.Errorf("%w: %w", ErrEnrolledThenRefused, refused)
	}
	return nil
}

// EndReason says why access is ending: an administrator's End access, or the
// worker's sweep for a resident core deleted or moved to another facility.
type EndReason int

const (
	EndByAdmin EndReason = iota
	EndDeleted
	EndMoved
)

// endingResident reads the resident whose access is ending: at the facility
// for End access, wherever core has them now when moved, and even deleted
// when deleted, since they may have been moved first.
func endingResident(tx *gorm.DB, f uint, why EndReason) *gorm.DB {
	switch why {
	case EndDeleted:
		return tx.Unscoped()
	case EndMoved:
		return tx
	}
	return tx.Where("facility_id=?", f)
}

// FindResident returns the resident as ending their access reads them, and
// false when there is none.
func (db *DB) FindResident(ctx context.Context, user, f uint, why EndReason) (models.Resident, bool, error) {
	var res models.Resident
	err := endingResident(db.WithContext(ctx), f, why).Where("id=?", user).First(&res).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return res, false, nil
	}
	if err != nil {
		return res, false, newGetRecordsDBError(err, "resident")
	}
	return res, true, nil
}

// StartEndAccess marks the resident's seat ending and their assignments no
// longer wanted, and returns the seat's status: released or consumed when it
// was closed already. For a deleted or moved resident the worker passes
// actor 0, and the seat's last actor is kept.
func (db *DB) StartEndAccess(ctx context.Context, provider, f, user, actor uint, why EndReason) (string, error) {
	var st models.Seat
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		var res models.Resident
		if err := endingResident(tx, f, why).Where("id=? AND role=?", user, users.Student).First(&res).Error; err != nil {
			return refuseIfNotFound(err, ErrResidentOutsideFacility, "resident")
		}
		var a models.Allocation
		if err := tx.Where("provider_id=? AND facility_id=?", provider, f).First(&a).Error; err != nil {
			return newNotFoundDBError(err, "allocation")
		}
		if err := tx.Where("allocation_id=? AND user_id=?", a.ID, user).First(&st).Error; err != nil {
			return newNotFoundDBError(err, "seat")
		}
		if st.Status == "released" || st.Status == "consumed" {
			return nil
		}
		st.Status = "ending"
		if actor != 0 {
			st.ActorID = actor
		}
		st.UpdatedAt = time.Now()
		if err := tx.Save(&st).Error; err != nil {
			return newUpdateDBError(err, "seat")
		}
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=?", provider, f, user).Updates(map[string]any{"desired": "inactive", "updated_at": time.Now()}).Error; err != nil {
			return newUpdateDBError(err, "course assignments")
		}
		return nil
	})
	return st.Status, err
}

// checkEndingAccount refuses when the resident or their account link has
// changed since ending their access began reading the platform.
func checkEndingAccount(tx *gorm.DB, provider, f, user uint, why EndReason, account string) error {
	var res models.Resident
	if err := endingResident(tx, f, why).Where("id=? AND role=?", user, users.Student).First(&res).Error; err != nil {
		return refuseIfNotFound(err, ErrEndingResidentMoved, "resident")
	}
	m, found, err := accountFor(tx, provider, user)
	if err != nil {
		return err
	}
	if found != (account != "") || found && m.ExternalUserID != account {
		return newBadRequestDBError(ErrAccountLinkChanged, ErrAccountLinkChanged.Error())
	}
	return nil
}

// CheckEndAccess repeats ending access's checks before the platform changes,
// for the account the platform was read for. It returns the enrollments
// another facility wants active: Canvas courses span facilities, and an
// enrollment the resident's new facility wants isn't this facility's to end.
func (db *DB) CheckEndAccess(ctx context.Context, provider, f, user uint, why EndReason, account string) (map[string]bool, error) {
	elsewhere := map[string]bool{}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		if err := checkEndingAccount(tx, provider, f, user, why, account); err != nil {
			return err
		}
		var ids []string
		if err := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id<>? AND user_id=? AND desired='active'", provider, f, user).Pluck("enrollment_id", &ids).Error; err != nil {
			return newGetRecordsDBError(err, "course assignments")
		}
		for _, id := range ids {
			elsewhere[id] = true
		}
		return nil
	})
	return elsewhere, err
}

// EndedAccess is what ending a resident's access did at the platform.
type EndedAccess struct {
	// Account is the external user ID the platform was read for, empty
	// when the resident has no account link.
	Account string
	// Closed are the enrollments now inactive at the platform.
	Closed []string
	// Complete is set when every enrollment to end was closed.
	Complete bool
	// Note is the message left on the resident's own operations at the
	// facility that closing the seat cancels.
	Note string
}

// FinishEndAccess records the enrollments ending access closed and, once all
// are, closes the seat, consumed or released by the allocation's policy,
// and returns its status. An incomplete end records only what was closed, so
// a retry finishes the rest.
func (db *DB) FinishEndAccess(ctx context.Context, provider, f, user uint, why EndReason, ended EndedAccess) (string, error) {
	var st models.Seat
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, f); err != nil {
			return err
		}
		inactive := func(q *gorm.DB) error {
			if err := q.Updates(map[string]any{"desired": "inactive", "observed": "inactive", "updated_at": time.Now()}).Error; err != nil {
				return newUpdateDBError(err, "course assignments")
			}
			return nil
		}
		assignments := func() *gorm.DB {
			return tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=?", provider, f, user)
		}
		if len(ended.Closed) > 0 {
			if err := inactive(assignments().Where("enrollment_id IN ?", ended.Closed)); err != nil {
				return err
			}
		}
		if !ended.Complete {
			return nil
		}
		if err := checkEndingAccount(tx, provider, f, user, why, ended.Account); err != nil {
			return err
		}
		var a models.Allocation
		if err := tx.Where("provider_id=? AND facility_id=?", provider, f).First(&a).Error; err != nil {
			return newNotFoundDBError(err, "allocation")
		}
		if err := tx.Where("allocation_id=? AND user_id=?", a.ID, user).First(&st).Error; err != nil {
			return newNotFoundDBError(err, "seat")
		}
		if st.Status == "released" || st.Status == "consumed" {
			return nil
		}
		// With no account link and no enrollment ever confirmed, the platform
		// never enrolled the resident (an enrollment needs the link), so the
		// seat gave no access and is released whatever the allocation's
		// policy. That includes a sign-in platform's resident who never
		// signed in: the caller looked for the link first. A confirmed
		// enrollment whose link has gone needs review.
		neverEnrolled := false
		if ended.Account == "" {
			var confirmed int64
			if err := assignments().Where("observed NOT IN ('inactive',?)", ObservedAwaitingSignIn).Count(&confirmed).Error; err != nil {
				return newGetRecordsDBError(err, "course assignments")
			}
			if confirmed > 0 {
				return newBadRequestDBError(ErrAccountLinkUnreconciled, ErrAccountLinkUnreconciled.Error())
			}
			neverEnrolled = true
			if err := inactive(assignments()); err != nil {
				return err
			}
		}
		// With an account but no enrollment ever recorded here (awaiting
		// sign-in placeholders aside), enrolling failed after the account
		// was made, so the seat gave no access. An enrollment recorded and
		// later removed on the platform, as Kolibri's suspension does, keeps
		// its row here and still used the seat.
		var recordedHere int64
		if err := assignments().Where("enrollment_id NOT LIKE ?", "%:awaiting-sign-in:%").Count(&recordedHere).Error; err != nil {
			return newGetRecordsDBError(err, "course assignments")
		}
		// Courses still awaiting a first sign-in were never created at the
		// platform.
		if err := inactive(assignments().Where("observed=?", ObservedAwaitingSignIn)); err != nil {
			return err
		}
		if ended.Account != "" && recordedHere == 0 {
			neverEnrolled = true
		}
		st.Status = "consumed"
		if a.Policy == "term_reusable" || neverEnrolled {
			st.Status = "released"
		}
		st.UpdatedAt = time.Now()
		if err := tx.Save(&st).Error; err != nil {
			return newUpdateDBError(err, "seat")
		}
		// Every enrollment the resident had here is closed, so their own
		// suspensions and resumes have nothing left to do. One left failed
		// would keep a deleted resident's account links forever.
		if err := tx.Model(&models.CourseOperation{}).Where("provider_id=? AND facility_id=? AND user_id=? AND status IN ?", provider, f, user, []string{"pending", "running", "failed"}).Updates(map[string]any{"status": "cancelled", "message": ended.Note, "updated_at": time.Now()}).Error; err != nil {
			return newUpdateDBError(err, "course operations")
		}
		action := "platform_access_ended_" + st.Status
		switch why {
		case EndDeleted:
			action += "_resident_deleted"
		case EndMoved:
			action += "_resident_moved"
		}
		if err := tx.Create(&models.CourseEvent{ProviderID: provider, FacilityID: f, UserID: user, ActorID: st.ActorID, Action: action}).Error; err != nil {
			return newCreateDBError(err, "course event")
		}
		return nil
	})
	return st.Status, err
}
