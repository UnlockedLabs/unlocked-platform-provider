package database

import (
	"context"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// currentAccessJoins and currentAccessWhere are the condition, over
// platform_course_assignments a, that the resident's assignment is approved,
// active on both sides (or awaiting the first sign-in that creates it at the
// platform), on an enabled allocation with an active seat. Whether it's
// within the allocation's term and its agreement's dates is rules.TermOpen,
// on the termColumns.
const currentAccessJoins = "JOIN platform_course_policies cp ON cp.provider_id=a.provider_id AND cp.facility_id=a.facility_id AND cp.course_id=a.course_id AND cp.decision='approved' " +
	"JOIN platform_allocations al ON al.provider_id=a.provider_id AND al.facility_id=a.facility_id AND al.enabled " +
	"JOIN platform_seat_assignments ss ON ss.allocation_id=al.id AND ss.user_id=a.user_id AND ss.status='active' " +
	"LEFT JOIN platform_subscriptions sub ON sub.id=al.subscription_id"

const currentAccessWhere = "a.desired='active' AND a.observed IN ('active','awaiting_sign_in')"

// termColumns are models.Term over the allocation al and its agreement sub.
const termColumns = "al.starts_at AS allocation_starts,al.ends_at AS allocation_ends,al.subscription_id,sub.id IS NOT NULL AS subscription_found,sub.starts_at AS subscription_starts,sub.ends_at AS subscription_ends"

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
		return models.LaunchConfig{}, newNotFoundDBError(err, "launch config")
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
	config, _, err := db.FindLaunchConfig(ctx, provider)
	return config.PublicOrigin, err
}

func (db *DB) SaveLaunchConfig(ctx context.Context, config *models.LaunchConfig) error {
	if err := db.WithContext(ctx).Save(config).Error; err != nil {
		return newUpdateDBError(err, "launch config")
	}
	return nil
}

// GetResidentCourses lists the resident's approved, seated courses at the
// platform, with their terms, by the rule My Learning lists by.
func (db *DB) GetResidentCourses(ctx context.Context, provider, facility, user uint) ([]models.ResidentCourse, error) {
	rows := []models.ResidentCourse{}
	err := db.WithContext(ctx).Table("platform_course_assignments a").Select("a.provider_id,a.course_id,a.enrollment_id,"+termColumns).
		Joins(currentAccessJoins).
		Joins("JOIN users u ON u.id=a.user_id AND u.deleted_at IS NULL AND u.deactivated_at IS NULL").
		Where("a.provider_id=? AND a.facility_id=? AND a.user_id=?", provider, facility, user).
		Where(currentAccessWhere).Order("a.course_id").Scan(&rows).Error
	if err != nil {
		return nil, newGetRecordsDBError(err, "course assignments")
	}
	return rows, nil
}
