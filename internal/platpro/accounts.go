package platpro

import (
	"gorm.io/gorm"
)

// A resident's account at a platform is a row in provider_user_mappings, the
// table Provider Platforms kept them in, so residents it already linked keep
// their accounts. Rows are written the way it wrote them: external_username is
// the resident's UnlockEd username, and deleted rows (deleted_at set) don't
// count. The table has no unique constraints, so links are only written under
// the resident's facility scope lock (lockScope), and a resident with more than
// one account for a platform, or an account shared by two residents, is
// treated as ambiguous rather than guessed at.

// residentMapping is one linked LMS account and the resident it belongs to.
type residentMapping struct {
	ExternalUserID string
	UserID         uint
	FacilityID     uint
}

// mappings returns the platform's linked resident accounts by external user
// ID. A list longer than one is ambiguous, and callers treat it as unresolved.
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
func accountFor(db *gorm.DB, provider, user uint) (userMapping, bool, error) {
	var rows []userMapping
	if err := db.Where("provider_platform_id=? AND user_id=?", provider, user).Order("id").Find(&rows).Error; err != nil {
		return userMapping{}, false, err
	}
	if len(rows) == 0 {
		return userMapping{}, false, nil
	}
	for _, r := range rows[1:] {
		if r.ExternalUserID != rows[0].ExternalUserID {
			return userMapping{}, false, fail("This resident has more than one account link for this platform. Review resident account links before enrolling.")
		}
	}
	return rows[0], true, nil
}

// linkAccount records a new account for a resident who has none. An account
// already linked to another resident is refused.
func linkAccount(tx *gorm.DB, m *userMapping) error {
	var others int64
	if err := tx.Model(&userMapping{}).Where("provider_platform_id=? AND external_user_id=? AND user_id<>?", m.ProviderPlatformID, m.ExternalUserID, m.UserID).Count(&others).Error; err != nil {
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
