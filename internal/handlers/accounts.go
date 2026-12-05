package handlers

import (
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"gorm.io/gorm"
)

type residentMapping struct {
	ExternalUserID string
	UserID         uint
	FacilityID     uint
}

// mappings returns the platform's linked resident accounts by external user
// ID, from Provider Platforms' provider_user_mappings. A list longer than one
// is ambiguous, and callers treat it as unresolved rather than guess.
func mappings(db *gorm.DB, provider uint) (map[string][]residentMapping, error) {
	var rows []residentMapping
	e := db.Table("provider_user_mappings AS m").Select("m.external_user_id,m.user_id,u.facility_id").
		Joins("JOIN users u ON u.id=m.user_id AND u.deleted_at IS NULL").
		Where("m.provider_platform_id=? AND m.deleted_at IS NULL AND u.role='student'", provider).Order("m.id").Scan(&rows).Error
	out := map[string][]residentMapping{}
	for _, r := range rows {
		out[r.ExternalUserID] = append(out[r.ExternalUserID], r)
	}
	return out, e
}

// accountFor returns the resident's account at the platform, if any. More than
// one distinct account is refused.
func accountFor(db *gorm.DB, provider, user uint) (models.UserMapping, bool, error) {
	var rows []models.UserMapping
	if err := db.Where("provider_platform_id=? AND user_id=?", provider, user).Order("id").Find(&rows).Error; err != nil {
		return models.UserMapping{}, false, err
	}
	if len(rows) == 0 {
		return models.UserMapping{}, false, nil
	}
	for _, r := range rows[1:] {
		if r.ExternalUserID != rows[0].ExternalUserID {
			return models.UserMapping{}, false, fail("This resident has more than one account link for this platform. Review resident account links before enrolling.")
		}
	}
	return rows[0], true, nil
}

// linkAccount records a new account for a resident who has none. The table
// has no unique constraints, so callers must hold the facility's lockScope; an
// account already linked to another resident is refused.
func linkAccount(tx *gorm.DB, m *models.UserMapping) error {
	var others int64
	if err := tx.Model(&models.UserMapping{}).Where("provider_platform_id=? AND external_user_id=? AND user_id<>?", m.ProviderPlatformID, m.ExternalUserID, m.UserID).Count(&others).Error; err != nil {
		return err
	}
	if others > 0 {
		return fail("LMS account link is ambiguous; review resident account links before enrolling")
	}
	return tx.Create(m).Error
}

// residentAccount is the resident's one linked account at the platform, in
// the facility. A resident with no account, several accounts, or an account
// linked to someone else as well has none.
func residentAccount(mapping map[string][]residentMapping, user, facility uint) (residentMapping, bool) {
	var out residentMapping
	n := 0
	for _, list := range mapping {
		for _, m := range list {
			if m.UserID != user {
				continue
			}
			if len(list) != 1 || m.FacilityID != facility {
				return residentMapping{}, false
			}
			out = m
			n++
		}
	}
	return out, n == 1
}
