package database

import (
	"context"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// currentAccessJoins is the condition, over lms_course_assignments a, that the
// resident's assignment is approved, active on both sides (or awaiting the
// first sign-in that creates it at the platform), on an enabled
// allocation with an active seat, and within the allocation's term and its
// subscription's dates.
const currentAccessJoins = "JOIN lms_course_policies cp ON cp.provider_id=a.provider_id AND cp.facility_id=a.facility_id AND cp.course_id=a.course_id AND cp.decision='approved' " +
	"JOIN lms_allocations al ON al.provider_id=a.provider_id AND al.facility_id=a.facility_id AND al.enabled " +
	"JOIN lms_seat_assignments ss ON ss.allocation_id=al.id AND ss.user_id=a.user_id AND ss.status='active' " +
	"LEFT JOIN lms_subscriptions sub ON sub.id=al.subscription_id"

const currentAccessWhere = "a.desired='active' AND a.observed IN ('active','awaiting_sign_in') AND (al.starts_at IS NULL OR (al.starts_at<=now() AND al.ends_at>now())) AND (al.subscription_id IS NULL OR (sub.id IS NOT NULL AND (sub.starts_at IS NULL OR sub.starts_at<=now()) AND (sub.ends_at IS NULL OR sub.ends_at>now())))"

func (db *DB) GetLaunchConfigs(ctx context.Context) ([]models.LaunchConfig, error) {
	rows := []models.LaunchConfig{}
	if err := db.WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "launch configs")
	}
	return rows, nil
}

func (db *DB) GetLaunchConfig(ctx context.Context, provider uint) (models.LaunchConfig, error) {
	var config models.LaunchConfig
	if err := db.WithContext(ctx).Where("provider_id=?", provider).First(&config).Error; err != nil {
		return models.LaunchConfig{}, NewDBError(err, "Staff must finish configuring platform launch")
	}
	return config, nil
}

// FindLaunchConfig returns the platform's launch settings, and false when
// none are saved.
func (db *DB) FindLaunchConfig(ctx context.Context, provider uint) (models.LaunchConfig, bool, error) {
	var rows []models.LaunchConfig
	if err := db.WithContext(ctx).Where("provider_id = ?", provider).Limit(1).Find(&rows).Error; err != nil {
		return models.LaunchConfig{}, false, newGetRecordsDBError(err, "launch configs")
	}
	if len(rows) == 0 {
		return models.LaunchConfig{}, false, nil
	}
	return rows[0], true, nil
}

// GetBrowserOrigin is the platform's saved browser address, empty when none
// is saved.
func (db *DB) GetBrowserOrigin(ctx context.Context, provider uint) (string, error) {
	var rows []models.LaunchConfig
	if err := db.WithContext(ctx).Where("provider_id = ?", provider).Limit(1).Find(&rows).Error; err != nil {
		return "", newGetRecordsDBError(err, "browser address")
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].PublicOrigin, nil
}

func (db *DB) SaveLaunchConfig(ctx context.Context, config *models.LaunchConfig) error {
	if err := db.WithContext(ctx).Save(config).Error; err != nil {
		return newUpdateDBError(err, "launch config")
	}
	return nil
}

// residentCourseAssignments are a resident's current assignments at the
// platform, by the rule My Learning lists by.
func (db *DB) residentCourseAssignments(ctx context.Context, provider, facility, user uint) *gorm.DB {
	return db.WithContext(ctx).Table("lms_course_assignments a").Joins(currentAccessJoins).
		Joins("JOIN users u ON u.id=a.user_id AND u.deleted_at IS NULL AND u.deactivated_at IS NULL").
		Where("a.provider_id=? AND a.facility_id=? AND a.user_id=? AND "+currentAccessWhere, provider, facility, user)
}

// ResidentHasCourse reports whether the resident has current, approved,
// seated access to the course.
func (db *DB) ResidentHasCourse(ctx context.Context, provider, facility, user uint, course string) (bool, error) {
	var count int64
	if err := db.residentCourseAssignments(ctx, provider, facility, user).Where("a.course_id=?", course).Count(&count).Error; err != nil {
		return false, newGetRecordsDBError(err, "course assignments")
	}
	return count > 0, nil
}

func (db *DB) GetResidentCourses(ctx context.Context, provider, facility, user uint) ([]string, error) {
	courses := []string{}
	if err := db.residentCourseAssignments(ctx, provider, facility, user).Order("a.course_id").Pluck("a.course_id", &courses).Error; err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return courses, nil
}
