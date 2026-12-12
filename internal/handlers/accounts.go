package handlers

import "github.com/UnlockedLabs/unlocked-platform-provider/internal/models"

// residentAccount is the resident's one linked account at the platform, in
// the facility. A resident with no account, several accounts, or an account
// linked to someone else as well has none.
func residentAccount(mapping map[string][]models.ResidentMapping, user, facility uint) (models.ResidentMapping, bool) {
	var out models.ResidentMapping
	n := 0
	for _, list := range mapping {
		for _, m := range list {
			if m.UserID != user {
				continue
			}
			if len(list) != 1 || m.FacilityID != facility {
				return models.ResidentMapping{}, false
			}
			out = m
			n++
		}
	}
	return out, n == 1
}
