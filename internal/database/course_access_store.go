package database

import (
	"context"
	"errors"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// restrictedPlatformTypes are the platform types whose connector applies
// resident restrictions. Their residents can't be enrolled or launch until the
// facility's restrictions are applied and verified: Kolibri's own defaults let
// a learner sign in with a username alone.
var restrictedPlatformTypes = map[providerplatforms.ProviderType]bool{
	providerplatforms.CanvasOSS:   true,
	providerplatforms.CanvasCloud: true,
	providerplatforms.Kolibri:     true,
}

// residentPolicyRole returns the verified restriction reference for the
// platform at the institution. A saved policy that isn't verified blocks
// enrollment and launch, and so does a missing one on a platform whose
// connector applies restrictions. It takes the caller's transaction (or
// *gorm.DB).
func residentPolicyRole(tx *gorm.DB, provider, facility uint) (string, error) {
	var p models.ResidentPolicy
	err := tx.Table("lms_resident_policies rp").Select("rp.*").Joins("JOIN lms_allocations al ON al.id=rp.allocation_id").Where("al.provider_id=? AND al.facility_id=?", provider, facility).Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		var t providerplatforms.ProviderType
		if err := tx.Table("provider_platforms").Where("id=?", provider).Select("type").Scan(&t).Error; err != nil {
			return "", newGetRecordsDBError(err, "platform type")
		}
		if restrictedPlatformTypes[t] {
			return "", newBadRequestDBError(ErrRestrictionsNotApplied, ErrRestrictionsNotApplied.Error())
		}
		return "", nil
	}
	if err != nil {
		return "", newGetRecordsDBError(err, "resident restrictions")
	}
	if p.Status != "verified" {
		return "", newBadRequestDBError(ErrRestrictionsUnverified, ErrRestrictionsUnverified.Error())
	}
	return p.RoleID, nil
}

func (db *DB) GetResidentPolicyRole(ctx context.Context, provider, facility uint) (string, error) {
	return residentPolicyRole(db.WithContext(ctx), provider, facility)
}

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
// course decisions, the latest operations, the residents' assignments and
// whether enforcement is on.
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
	if err := tx.Where("provider_id=? AND facility_id=?", provider, facility).Order("id DESC").Limit(100).Find(&out.Operations).Error; err != nil {
		return out, newGetRecordsDBError(err, "course operations")
	}
	var setting models.CourseSetting
	if err := tx.Where("provider_id=? AND facility_id=?", provider, facility).Limit(1).Find(&setting).Error; err != nil {
		return out, newGetRecordsDBError(err, "course settings")
	}
	out.Enabled = setting.Enabled
	if err := tx.Table("lms_course_assignments a").Select("a.*,u.name_first || ' ' || u.name_last AS resident_name").Joins("JOIN users u ON u.id=a.user_id").Where("a.provider_id=? AND a.facility_id=?", provider, facility).Scan(&out.Assignments).Error; err != nil {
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
