package database

import (
	"context"

	"github.com/UnlockedLabs/unlocked-contracts/users"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// GetFacilityAllocationsInUse lists the institution's enabled allocations
// with how many of their seats aren't released.
func (db *DB) GetFacilityAllocationsInUse(ctx context.Context, facility uint) ([]models.AllocationUse, error) {
	rows := []models.AllocationUse{}
	err := db.WithContext(ctx).Table("platform_allocations a").Select("a.*,(SELECT count(*) FROM platform_seat_assignments s WHERE s.allocation_id=a.id AND s.status <> 'released') AS used").
		Where("a.facility_id=? AND a.enabled", facility).Scan(&rows).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "allocations")
	}
	return rows, nil
}

// Institution is the institution page's residents, their seats, recent
// enrollment requests and the courses they're meant to have.
type Institution struct {
	Residents   []models.Resident
	Seats       []models.SeatView
	Requests    []models.EnrollmentRequest
	Enrollments []models.ActiveEnrollment
}

func (db *DB) GetInstitution(ctx context.Context, facility uint) (Institution, error) {
	tx := db.WithContext(ctx)
	out := Institution{Residents: []models.Resident{}, Seats: []models.SeatView{}, Requests: []models.EnrollmentRequest{}, Enrollments: []models.ActiveEnrollment{}}
	if err := tx.Where("facility_id=? AND role=? AND deactivated_at IS NULL", facility, users.Student).Order("name_last,name_first").Find(&out.Residents).Error; err != nil {
		return out, newGetRecordsDBError(err, "residents")
	}
	// Only seats that still give access: released ones, and ones used up
	// under a one-resident-per-seat agreement, are history.
	if err := tx.Table("platform_seat_assignments s").Select("s.user_id,a.provider_id,s.status,s.end_error,s.end_retry_at").Joins("JOIN platform_allocations a ON a.id=s.allocation_id").Where("a.facility_id=? AND s.status NOT IN ?", facility, []string{"released", "consumed"}).Scan(&out.Seats).Error; err != nil {
		return out, newGetRecordsDBError(err, "seats")
	}
	if err := tx.Where("facility_id=?", facility).Order("id DESC").Limit(100).Find(&out.Requests).Error; err != nil {
		return out, newGetRecordsDBError(err, "enrollment requests")
	}
	if err := tx.Model(&models.CourseAssignment{}).Select("provider_id,user_id,course_id").Where("facility_id=? AND desired='active'", facility).Scan(&out.Enrollments).Error; err != nil {
		return out, newGetRecordsDBError(err, "course assignments")
	}
	return out, nil
}

// GetMyLearningCourses lists the resident's approved, seated courses, with
// their terms, by the rule launch checks.
func (db *DB) GetMyLearningCourses(ctx context.Context, user, facility uint) ([]models.ResidentCourse, error) {
	rows := []models.ResidentCourse{}
	err := db.WithContext(ctx).Table("platform_course_assignments a").
		Select("a.provider_id,a.course_id,a.enrollment_id,EXISTS(SELECT 1 FROM platform_launch_configs lc JOIN provider_user_mappings m ON m.provider_platform_id=lc.provider_id AND m.user_id=a.user_id AND m.deleted_at IS NULL WHERE lc.provider_id=a.provider_id) AS launch_ready,"+termColumns).
		Joins(currentAccessJoins).
		Where("a.user_id=? AND a.facility_id=?", user, facility).
		Where(currentAccessWhere).
		Order("a.provider_id,a.course_id").Scan(&rows).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return rows, nil
}

// GetApprovedCourses lists the courses approved at the institution on an
// enabled allocation, with the allocation's term.
func (db *DB) GetApprovedCourses(ctx context.Context, facility uint) ([]models.ApprovedCourse, error) {
	rows := []models.ApprovedCourse{}
	err := db.WithContext(ctx).Table("platform_course_policies cp").Select("cp.provider_id,cp.course_id,"+termColumns).
		Joins("JOIN platform_allocations al ON al.provider_id=cp.provider_id AND al.facility_id=cp.facility_id AND al.enabled").
		Joins("LEFT JOIN platform_subscriptions sub ON sub.id=al.subscription_id").
		Where("cp.facility_id=? AND cp.decision='approved'", facility).
		Order("cp.provider_id,cp.course_id").Scan(&rows).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "course decisions")
	}
	return rows, nil
}
