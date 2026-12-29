package database

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// Queries runs the queries of one transaction, or of none outside one. The
// rules package reads with them, decides, and writes with them; nothing here
// decides anything.
type Queries struct{ tx *gorm.DB }

// InScope runs fn in one transaction holding the lock on the platform's
// access at the facility, which every change to its seats, approvals and
// assignments takes, so fn decides on what it read.
func (db *DB) InScope(ctx context.Context, provider, facility uint, fn func(q *Queries) error) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, provider, facility); err != nil {
			return err
		}
		return fn(&Queries{tx: tx})
	})
}

// InScopes is InScope for several facilities. Their locks are taken in
// facility order, so two callers sharing facilities can't wait on each
// other. Facility 0 is left out.
func (db *DB) InScopes(ctx context.Context, provider uint, facilities []uint, fn func(q *Queries) error) error {
	ids := slices.Sorted(slices.Values(slices.DeleteFunc(slices.Clone(facilities), func(f uint) bool { return f == 0 })))
	ids = slices.Compact(ids)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, f := range ids {
			if err := lockScope(tx, provider, f); err != nil {
				return err
			}
		}
		return fn(&Queries{tx: tx})
	})
}

// InSubscriptions runs fn in one transaction holding the lock that
// serializes agreement and allocation quantity changes. fn takes the scope
// lock of each allocation it changes with LockScope.
func (db *DB) InSubscriptions(ctx context.Context, fn func(q *Queries) error) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSubscriptions(tx); err != nil {
			return err
		}
		return fn(&Queries{tx: tx})
	})
}

// InTx runs fn in one transaction, for changes that need no lock beyond
// the rows they read for update.
func (db *DB) InTx(ctx context.Context, fn func(q *Queries) error) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return fn(&Queries{tx: tx}) })
}

// Read is Queries with no transaction, for checks made before one.
func (db *DB) Read(ctx context.Context) *Queries {
	return &Queries{tx: db.WithContext(ctx)}
}

// Savepoint runs fn so a failure undoes only fn's own changes.
func (q *Queries) Savepoint(fn func(q *Queries) error) error {
	return q.tx.Transaction(func(tx *gorm.DB) error { return fn(&Queries{tx: tx}) })
}

// LockAccount holds the platform account until the transaction ends, so
// two facilities can't link it at once: provider_user_mappings has no
// unique constraint.
func (q *Queries) LockAccount(provider uint, account string) error {
	key, _, err := linkKey(q.tx, provider)
	if err != nil {
		return newGetRecordsDBError(err, "account links")
	}
	return q.tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", fmt.Sprintf("platform-account/%d/%s", provider, key(account))).Error
}

// LockScope takes the lock InScope takes, for InSubscriptions to lock each
// allocation's facility in facility order.
func (q *Queries) LockScope(provider, facility uint) error {
	return lockScope(q.tx, provider, facility)
}

// Refuse refuses a request for the rule err breaks, as a bad request the
// handlers word for the page.
func Refuse(err error) DBError { return newBadRequestDBError(err, err.Error()) }

// NotFound is a missing row a request named, as a bad request.
func NotFound(table string) DBError { return newNotFoundDBError(gorm.ErrRecordNotFound, table) }

// Internal is a row that must exist missing, answered generically.
func Internal(table string) DBError { return internalDBError(gorm.ErrRecordNotFound, table) }

// first reads one row into out, with found false when there is none.
func first(q *gorm.DB, out any, table string) (bool, error) {
	err := q.First(out).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, newGetRecordsDBError(err, table)
	}
	return true, nil
}

func count(q *gorm.DB, table string) (int64, error) {
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return 0, newGetRecordsDBError(err, table)
	}
	return n, nil
}

// --- Facilities and residents

// FacilityTimezone is the facility's timezone, empty when it has none.
func (q *Queries) FacilityTimezone(facility uint) (string, error) {
	zones, err := facilityTimezones(q.tx, []uint{facility})
	if err != nil || len(zones) == 0 {
		return "", err
	}
	return zones[0], nil
}

func (q *Queries) FacilityExists(id uint) (bool, error) {
	var f models.Facility
	return first(q.tx.Where("id=?", id), &f, "facility")
}

func (q *Queries) CountFacilities(ids []uint) (int64, error) { return countFacilities(q.tx, ids) }

// ActiveResident is a resident at the facility who isn't deactivated.
func (q *Queries) ActiveResident(user, facility uint) (models.Resident, bool, error) {
	var res models.Resident
	found, err := first(activeResident(q.tx, user, facility), &res, "active resident")
	return res, found, err
}

// ResidentScope is where a resident is looked for: at the facility, at any
// facility, or at any even once core has deleted them.
type ResidentScope int

const (
	AtFacility ResidentScope = iota
	AnyFacility
	AnyFacilityOrDeleted
)

func residentIn(tx *gorm.DB, facility uint, scope ResidentScope) *gorm.DB {
	switch scope {
	case AnyFacilityOrDeleted:
		return tx.Unscoped()
	case AnyFacility:
		return tx
	}
	return tx.Where("facility_id=?", facility)
}

// Resident is the resident, deactivated or not, where scope looks.
func (q *Queries) Resident(user, facility uint, scope ResidentScope) (models.Resident, bool, error) {
	var res models.Resident
	found, err := first(residentIn(q.tx, facility, scope).Where("id=? AND role=?", user, users.Student), &res, "resident")
	return res, found, err
}

// --- Platforms and restrictions

func (q *Queries) PlatformType(provider uint) (providerplatforms.ProviderType, error) {
	var t providerplatforms.ProviderType
	if err := q.tx.Table("provider_platforms").Where("id=?", provider).Select("type").Scan(&t).Error; err != nil {
		return "", newGetRecordsDBError(err, "platform type")
	}
	return t, nil
}

// ResidentPolicyAt is the resident restrictions of the platform's allocation
// at the facility.
func (q *Queries) ResidentPolicyAt(provider, facility uint) (models.ResidentPolicy, bool, error) {
	var p models.ResidentPolicy
	err := q.tx.Table("platform_resident_policies rp").Select("rp.*").Joins("JOIN platform_allocations al ON al.id=rp.allocation_id").Where("al.provider_id=? AND al.facility_id=?", provider, facility).Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return p, false, nil
	}
	if err != nil {
		return p, false, newGetRecordsDBError(err, "resident restrictions")
	}
	return p, true, nil
}

func (q *Queries) ResidentPolicy(allocation uint) (models.ResidentPolicy, bool, error) {
	var p models.ResidentPolicy
	found, err := first(q.tx.Where("allocation_id=?", allocation), &p, "resident restrictions")
	return p, found, err
}

// SaveResidentPolicy saves p and records it in the restrictions history.
func (q *Queries) SaveResidentPolicy(p *models.ResidentPolicy) error {
	if err := q.tx.Save(p).Error; err != nil {
		return newUpdateDBError(err, "resident restrictions")
	}
	return recordPolicyEvent(q.tx, *p)
}

// --- Agreements, allocations and seats

func (q *Queries) Subscription(id uint) (models.Subscription, bool, error) {
	var sub models.Subscription
	found, err := first(q.tx.Where("id=?", id), &sub, "agreement")
	return sub, found, err
}

func (q *Queries) SubscriptionCovers(subscription, facility uint) (bool, error) {
	n, err := count(q.tx.Model(&models.SubscriptionFacility{}).Where("subscription_id=? AND facility_id=?", subscription, facility), "covered facilities")
	return n == 1, err
}

func (q *Queries) SaveSubscription(s *models.Subscription) error {
	if err := q.tx.Save(s).Error; err != nil {
		return newUpdateDBError(err, "agreement")
	}
	return nil
}

// SetCoveredFacilities replaces the facilities the agreement covers.
func (q *Queries) SetCoveredFacilities(subscription uint, facilities []uint) error {
	if err := q.tx.Where("subscription_id=?", subscription).Delete(&models.SubscriptionFacility{}).Error; err != nil {
		return newDeleteDBError(err, "covered facilities")
	}
	for _, id := range facilities {
		if err := q.tx.Create(&models.SubscriptionFacility{SubscriptionID: subscription, FacilityID: id}).Error; err != nil {
			return newCreateDBError(err, "covered facility")
		}
	}
	return nil
}

func (q *Queries) SubscriptionAllocations(subscription uint) ([]models.Allocation, error) {
	allocations := []models.Allocation{}
	if err := q.tx.Where("subscription_id=?", subscription).Order("facility_id,id").Find(&allocations).Error; err != nil {
		return nil, newGetRecordsDBError(err, "allocations")
	}
	return allocations, nil
}

// AllocatedSeats is the agreement's seats allocated to facilities, leaving
// out allocation except.
func (q *Queries) AllocatedSeats(subscription, except uint) (int64, error) {
	var allocated int64
	if err := q.tx.Model(&models.Allocation{}).Where("subscription_id=? AND id<>?", subscription, except).Select("COALESCE(sum(quantity),0)").Scan(&allocated).Error; err != nil {
		return 0, newGetRecordsDBError(err, "allocations")
	}
	return allocated, nil
}

// Allocation is the platform's allocation at the facility; enabled limits
// it to an enabled one.
func (q *Queries) Allocation(provider, facility uint, enabled bool) (models.Allocation, bool, error) {
	var a models.Allocation
	where := q.tx.Where("provider_id=? AND facility_id=?", provider, facility)
	if enabled {
		where = where.Where("enabled")
	}
	found, err := first(where, &a, "allocation")
	return a, found, err
}

func (q *Queries) CountAllocations(provider, facility uint) (int64, error) {
	return count(q.tx.Table("platform_allocations").Where("provider_id=? AND facility_id=?", provider, facility), "allocations")
}

func (q *Queries) SaveAllocation(a *models.Allocation) error {
	if err := q.tx.Save(a).Error; err != nil {
		return newUpdateDBError(err, "allocation")
	}
	return nil
}

func (q *Queries) Seat(allocation, user uint) (models.Seat, bool, error) {
	var st models.Seat
	found, err := first(q.tx.Where("allocation_id=? AND user_id=?", allocation, user), &st, "seat")
	return st, found, err
}

func (q *Queries) SaveSeat(st *models.Seat) error {
	if err := q.tx.Save(st).Error; err != nil {
		return newUpdateDBError(err, "seat")
	}
	return nil
}

// CountSeats counts the allocation's seats, released ones only when
// withReleased is set.
func (q *Queries) CountSeats(allocation uint, withReleased bool) (int64, error) {
	where := q.tx.Model(&models.Seat{}).Where("allocation_id=?", allocation)
	if !withReleased {
		where = where.Where("status<>'released'")
	}
	return count(where, "seats")
}

// SeatStatus is the resident's seat status at the platform and facility,
// empty when they have none.
func (q *Queries) SeatStatus(provider, facility, user uint) (string, error) {
	var status string
	if err := q.tx.Table("platform_seat_assignments sa").Joins("JOIN platform_allocations al ON al.id=sa.allocation_id").Where("al.provider_id=? AND al.facility_id=? AND sa.user_id=?", provider, facility, user).Select("sa.status").Scan(&status).Error; err != nil {
		return "", newGetRecordsDBError(err, "seat")
	}
	return status, nil
}

// SetReservedSeatStatus sets the resident's seat at the platform and
// facility to status while it's reserved.
func (q *Queries) SetReservedSeatStatus(provider, facility, user uint, status string) error {
	if err := q.tx.Exec("UPDATE platform_seat_assignments sa SET status=?, updated_at=now() FROM platform_allocations al WHERE al.id=sa.allocation_id AND al.provider_id=? AND al.facility_id=? AND sa.user_id=? AND sa.status='reserved'", status, provider, facility, user).Error; err != nil {
		return newUpdateDBError(err, "seat")
	}
	return nil
}

// ActiveSeatAllocations are the enabled allocations at the platform and
// facility where the resident's seat is active.
func (q *Queries) ActiveSeatAllocations(provider, facility, user uint) ([]models.Allocation, error) {
	rows := []models.Allocation{}
	if err := q.tx.Table("platform_allocations a").Select("a.*").Joins("JOIN platform_seat_assignments ss ON ss.allocation_id=a.id").
		Where("a.provider_id=? AND a.facility_id=? AND a.enabled AND ss.user_id=? AND ss.status='active'", provider, facility, user).Scan(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "seats")
	}
	return rows, nil
}

// --- Course decisions and enforcement

// CoursePolicy is the course's decision at the facility; forUpdate locks
// its row.
func (q *Queries) CoursePolicy(provider, facility uint, course string, forUpdate bool) (models.CoursePolicy, bool, error) {
	var p models.CoursePolicy
	where := q.tx
	if forUpdate {
		where = where.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	found, err := first(where.Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, course), &p, "course decision")
	return p, found, err
}

// SaveCoursePolicy saves the course's decision, replacing the one saved.
func (q *Queries) SaveCoursePolicy(p *models.CoursePolicy) error {
	if err := q.tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "course_id"}}, DoUpdates: clause.AssignmentColumns([]string{"decision", "actor_id", "revision", "updated_at"})}).Create(p).Error; err != nil {
		return newUpdateDBError(err, "course decision")
	}
	return nil
}

func (q *Queries) CourseSetting(provider, facility uint) (models.CourseSetting, error) {
	var s models.CourseSetting
	_, err := first(q.tx.Where("provider_id=? AND facility_id=?", provider, facility), &s, "course settings")
	return s, err
}

func (q *Queries) SaveCourseSetting(s *models.CourseSetting) error {
	if err := q.tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}}, DoUpdates: clause.AssignmentColumns([]string{"enabled", "actor_id", "updated_at"})}).Create(s).Error; err != nil {
		return newUpdateDBError(err, "course settings")
	}
	return nil
}

func (q *Queries) AddEvent(e models.CourseEvent) error {
	if err := q.tx.Create(&e).Error; err != nil {
		return newCreateDBError(err, "course event")
	}
	return nil
}

// --- Assignments

// AssignmentSel picks assignments at a platform and facility: of one user,
// one course or one enrollment when set, and with a desired or observed
// state when set.
type AssignmentSel struct {
	Provider, Facility, User uint
	Course, EnrollmentID     string
	Desired, Observed        string
	EnrollmentIDs            []string
}

func (s AssignmentSel) where(tx *gorm.DB) *gorm.DB {
	q := tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=?", s.Provider, s.Facility)
	if s.User != 0 {
		q = q.Where("user_id=?", s.User)
	}
	if s.Course != "" {
		q = q.Where("course_id=?", s.Course)
	}
	if s.EnrollmentID != "" {
		q = q.Where("enrollment_id=?", s.EnrollmentID)
	}
	if s.EnrollmentIDs != nil {
		q = q.Where("enrollment_id IN ?", s.EnrollmentIDs)
	}
	if s.Desired != "" {
		q = q.Where("desired=?", s.Desired)
	}
	if s.Observed != "" {
		q = q.Where("observed=?", s.Observed)
	}
	return q
}

// Assignments lists the assignments sel picks, newest first.
func (q *Queries) Assignments(sel AssignmentSel) ([]models.CourseAssignment, error) {
	rows := []models.CourseAssignment{}
	if err := sel.where(q.tx).Order("id DESC").Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return rows, nil
}

func (q *Queries) CountAssignments(sel AssignmentSel) (int64, error) {
	return count(sel.where(q.tx), "course assignments")
}

// SetAssignments sets desired and observed, those not empty, on the
// assignments sel picks.
func (q *Queries) SetAssignments(sel AssignmentSel, desired, observed string) error {
	changes := map[string]any{"updated_at": time.Now()}
	if desired != "" {
		changes["desired"] = desired
	}
	if observed != "" {
		changes["observed"] = observed
	}
	if err := sel.where(q.tx).Updates(changes).Error; err != nil {
		return newUpdateDBError(err, "course assignments")
	}
	return nil
}

// ActiveEnrollmentsElsewhere are the enrollment IDs at the platform the
// resident's other facilities want active.
func (q *Queries) ActiveEnrollmentsElsewhere(provider, facility, user uint) ([]string, error) {
	var ids []string
	if err := q.tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id<>? AND user_id=? AND desired='active'", provider, facility, user).Pluck("enrollment_id", &ids).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return ids, nil
}

// DeleteOtherAssignments deletes the resident's assignments to the course
// under any enrollment ID but keep.
func (q *Queries) DeleteOtherAssignments(provider, facility, user uint, course, keep string) error {
	if err := q.tx.Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND enrollment_id<>?", provider, facility, course, user, keep).Delete(&models.CourseAssignment{}).Error; err != nil {
		return newDeleteDBError(err, "course assignments")
	}
	return nil
}

func (q *Queries) DeleteAssignment(provider, facility uint, enrollmentID string) error {
	if err := q.tx.Where("provider_id=? AND facility_id=? AND enrollment_id=?", provider, facility, enrollmentID).Delete(&models.CourseAssignment{}).Error; err != nil {
		return newDeleteDBError(err, "course assignment")
	}
	return nil
}

// RecordAssignment saves a as the assignment of its enrollment ID, created or
// replaced.
func (q *Queries) RecordAssignment(a *models.CourseAssignment) error {
	if err := q.tx.Where("provider_id=? AND facility_id=? AND enrollment_id=?", a.ProviderID, a.FacilityID, a.EnrollmentID).Assign(*a).FirstOrCreate(a).Error; err != nil {
		return newUpdateDBError(err, "course assignment")
	}
	return nil
}

// SetAssignment saves a's desired and observed state, creating it when its
// enrollment ID has no assignment.
func (q *Queries) SetAssignment(a *models.CourseAssignment) error {
	if err := q.tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "enrollment_id"}}, DoUpdates: clause.AssignmentColumns([]string{"desired", "observed", "updated_at"})}).Create(a).Error; err != nil {
		return newUpdateDBError(err, "requested course assignment")
	}
	return nil
}

// AddAssignment creates a unless its enrollment ID has an assignment.
func (q *Queries) AddAssignment(a *models.CourseAssignment) error {
	if err := q.tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "enrollment_id"}}, DoNothing: true}).Create(a).Error; err != nil {
		return newCreateDBError(err, "course assignment")
	}
	return nil
}

func (q *Queries) CreateAssignment(a *models.CourseAssignment) error {
	if err := q.tx.Create(a).Error; err != nil {
		return newCreateDBError(err, "course assignment")
	}
	return nil
}

// RenameEnrollment moves an assignment from enrollment ID from to to, and
// reports whether there was one.
func (q *Queries) RenameEnrollment(provider, facility uint, from, to string) (bool, error) {
	r := q.tx.Model(&models.CourseAssignment{}).Where("provider_id=? AND facility_id=? AND enrollment_id=?", provider, facility, from).Updates(map[string]any{"enrollment_id": to, "updated_at": time.Now()})
	if r.Error != nil {
		return false, newUpdateDBError(r.Error, "course assignment")
	}
	return r.RowsAffected > 0, nil
}

// --- Accounts

// ResidentMappings are the platform's linked residents by account.
func (q *Queries) ResidentMappings(provider uint) (map[string][]models.ResidentMapping, error) {
	m, err := residentMappings(q.tx, provider)
	if err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	return m, nil
}

// AccountMappings are the residents linked to one account at the platform.
func (q *Queries) AccountMappings(provider uint, external string) ([]models.ResidentMapping, error) {
	m, err := accountMappings(q.tx, provider, external)
	if err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	return m, nil
}

// --- Requests and operations

func (q *Queries) SaveEnrollmentRequest(req *models.EnrollmentRequest) error {
	if err := q.tx.Save(req).Error; err != nil {
		return newUpdateDBError(err, "enrollment request")
	}
	return nil
}

func (q *Queries) CreateOperation(o *models.CourseOperation) error {
	if err := q.tx.Create(o).Error; err != nil {
		return newCreateDBError(err, "course operation")
	}
	return nil
}

// QueueOperation creates o unless an operation with its key exists.
func (q *Queries) QueueOperation(o *models.CourseOperation) error {
	if err := q.tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "operation_key"}}, DoNothing: true}).Create(o).Error; err != nil {
		return newCreateDBError(err, "course operation")
	}
	return nil
}

// FailedOperation is the platform's failed operation id at the facility.
func (q *Queries) FailedOperation(provider, facility, id uint) (models.CourseOperation, bool, error) {
	var o models.CourseOperation
	found, err := first(q.tx.Where("id=? AND provider_id=? AND facility_id=? AND status='failed'", id, provider, facility), &o, "failed operation")
	return o, found, err
}

// CancelFailedOperation cancels operation id with note while it's still
// failed, and reports whether it was.
func (q *Queries) CancelFailedOperation(id, actor uint, note string) (bool, error) {
	r := q.tx.Model(&models.CourseOperation{}).Where("id=? AND status='failed'", id).Updates(map[string]any{"status": "cancelled", "message": note, "actor_id": actor})
	if r.Error != nil {
		return false, newUpdateDBError(r.Error, "course operation")
	}
	return r.RowsAffected > 0, nil
}

// RequeueFailedOperation queues operation id again for actor while it's
// still failed, and reports whether it was.
func (q *Queries) RequeueFailedOperation(id, actor uint) (bool, error) {
	r := q.tx.Model(&models.CourseOperation{}).Where("id=? AND status='failed'", id).Updates(map[string]any{"status": "pending", "attempts": 0, "next_at": time.Now(), "actor_id": actor, "recheck": false})
	if r.Error != nil {
		return false, newUpdateDBError(r.Error, "course operation")
	}
	return r.RowsAffected > 0, nil
}

// CountOpenOperations counts the resident's operations on the course with
// action that are pending, running or failed, leaving out except.
func (q *Queries) CountOpenOperations(provider, facility, user uint, course, action string, except uint) (int64, error) {
	return count(q.tx.Model(&models.CourseOperation{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND action=? AND status IN ? AND id<>?", provider, facility, course, user, action, []string{"pending", "running", "failed"}, except), "course operations")
}

// UnmovedKeyPrefix starts the key of the suspension that closes an
// enrollment whose move to the restriction role was dismissed.
const UnmovedKeyPrefix = "suspend/unmoved/"

// CountRoleMoves counts the resident's moves to the restriction role at the
// platform and facility that haven't finished, and the suspensions closing
// enrollments a dismissed move left unrestricted.
func (q *Queries) CountRoleMoves(provider, facility, user uint) (int64, error) {
	return count(q.tx.Model(&models.CourseOperation{}).Where("provider_id=? AND facility_id=? AND user_id=? AND (action='move_role' OR action='suspend' AND operation_key LIKE ?) AND status IN ?", provider, facility, user, UnmovedKeyPrefix+"%", []string{"pending", "running", "failed"}), "course operations")
}

// CancelRoleMoves cancels, with note, the resident's other moves to the
// restriction role in the course that haven't finished.
func (q *Queries) CancelRoleMoves(provider, facility, user uint, course, note string) error {
	if err := q.tx.Model(&models.CourseOperation{}).Where("provider_id=? AND facility_id=? AND user_id=? AND course_id=? AND action='move_role' AND status IN ?", provider, facility, user, course, []string{"pending", "failed"}).Updates(map[string]any{"status": "cancelled", "message": note, "updated_at": time.Now()}).Error; err != nil {
		return newUpdateDBError(err, "course operations")
	}
	return nil
}

// CancelResidentOperations cancels, with note, the resident's own
// operations at the platform and facility that haven't finished.
func (q *Queries) CancelResidentOperations(provider, facility, user uint, note string) error {
	if err := q.tx.Model(&models.CourseOperation{}).Where("provider_id=? AND facility_id=? AND user_id=? AND status IN ?", provider, facility, user, []string{"pending", "running", "failed"}).Updates(map[string]any{"status": "cancelled", "message": note, "updated_at": time.Now()}).Error; err != nil {
		return newUpdateDBError(err, "course operations")
	}
	return nil
}

// OperationKey is the key that keeps a course-wide operation queued once
// per revision.
func OperationKey(p models.CoursePolicy, action string, user uint) string {
	return fmt.Sprintf("%d/%d/%s/%d/%s/%d", p.ProviderID, p.FacilityID, p.CourseID, p.Revision, action, user)
}
