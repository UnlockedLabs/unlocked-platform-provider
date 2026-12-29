package database

import (
	"context"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

func (db *DB) GetFacilityByID(ctx context.Context, id uint) (models.Facility, error) {
	var f models.Facility
	if err := db.WithContext(ctx).First(&f, id).Error; err != nil {
		return f, newNotFoundDBError(err, "facility")
	}
	return f, nil
}

func (db *DB) GetResidentMappings(ctx context.Context, provider uint) (map[string][]models.ResidentMapping, error) {
	m, err := residentMappings(db.WithContext(ctx), provider)
	if err != nil {
		return nil, newGetRecordsDBError(err, "account links")
	}
	return m, nil
}

// CourseAccess is a platform's course access at one institution: the
// course decisions, the latest and every unfinished operation, the
// residents' assignments and whether enforcement is on.
type CourseAccess struct {
	Policies    []models.CoursePolicy
	Operations  []models.CourseOperation
	Assignments []models.CourseAssignmentView
	Enabled     bool
}

func (db *DB) GetCourseAccess(ctx context.Context, provider, facility uint) (CourseAccess, error) {
	tx := db.WithContext(ctx)
	out := CourseAccess{Policies: []models.CoursePolicy{}, Operations: []models.CourseOperation{}, Assignments: []models.CourseAssignmentView{}}
	if err := tx.Where("provider_id=? AND facility_id=?", provider, facility).Find(&out.Policies).Error; err != nil {
		return out, newGetRecordsDBError(err, "course decisions")
	}
	// The newest 100, and every one still open or failed however old, so
	// staff can always see, retry or dismiss it.
	newest := tx.Model(&models.CourseOperation{}).Select("id").Where("provider_id=? AND facility_id=?", provider, facility).Order("id DESC").Limit(100)
	if err := tx.Where("provider_id=? AND facility_id=? AND (id IN (?) OR status IN ?)", provider, facility, newest, []string{"pending", "running", "failed"}).Order("id DESC").Find(&out.Operations).Error; err != nil {
		return out, newGetRecordsDBError(err, "course operations")
	}
	var setting models.CourseSetting
	if err := tx.Where("provider_id=? AND facility_id=?", provider, facility).Limit(1).Find(&setting).Error; err != nil {
		return out, newGetRecordsDBError(err, "course settings")
	}
	out.Enabled = setting.Enabled
	// A resident linked to a platform account has no seat until enrolled.
	hasSeat := "EXISTS(SELECT 1 FROM platform_seat_assignments s JOIN platform_allocations al ON al.id=s.allocation_id " +
		"WHERE al.provider_id=a.provider_id AND al.facility_id=a.facility_id AND s.user_id=a.user_id AND s.status='active') AS has_seat"
	if err := tx.Table("platform_course_assignments a").Select("a.*,u.name_first || ' ' || u.name_last AS resident_name,"+hasSeat).Joins("JOIN users u ON u.id=a.user_id").Where("a.provider_id=? AND a.facility_id=?", provider, facility).Scan(&out.Assignments).Error; err != nil {
		return out, newGetRecordsDBError(err, "course assignments")
	}
	return out, nil
}

// GetCoursePolicies returns the institution's course decisions by course.
// GetCoursesApprovedElsewhere returns the courses approved at a facility
// other than facility.
func (db *DB) GetCoursesApprovedElsewhere(ctx context.Context, provider, facility uint) (map[string]bool, error) {
	var ids []string
	if err := db.WithContext(ctx).Model(&models.CoursePolicy{}).Where("provider_id=? AND facility_id<>? AND decision='approved'", provider, facility).Distinct().Pluck("course_id", &ids).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course decisions")
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

func (db *DB) GetCoursePolicies(ctx context.Context, provider, facility uint) (map[string]models.CoursePolicy, error) {
	var rows []models.CoursePolicy
	if err := db.WithContext(ctx).Where("provider_id=? AND facility_id=?", provider, facility).Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course decisions")
	}
	out := make(map[string]models.CoursePolicy, len(rows))
	for _, p := range rows {
		out[p.CourseID] = p
	}
	return out, nil
}
