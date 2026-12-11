package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type ProvisionedUser = providers.ProvisionedUser

var residentIdentity = regexp.MustCompile(`^[a-f0-9-]{36}$`)

// Provision returns the resident's Canvas user, creating it if needed, with
// SIS ID "unlocked:<identity>" and no Canvas password. Writes are reconciled
// by reading Canvas back, so a retried lost response creates no duplicate.
func (c *Client) Provision(ctx context.Context, identity, name, username, authProvider string) (ProvisionedUser, error) {
	if !residentIdentity.MatchString(identity) || strings.TrimSpace(name) == "" || strings.TrimSpace(username) == "" || !numeric.MatchString(authProvider) {
		return ProvisionedUser{}, errors.New("Resident identity and configured sign-in provider are required")
	}
	sis := "unlocked:" + identity
	// Canvas keeps SIS IDs unique, so this finds a lost create's account.
	raw, code, e := c.requestJSON(ctx, "GET", "/api/v1/users/"+url.PathEscape("sis_user_id:"+sis)+"?account_id="+c.account, nil)
	if e != nil {
		return ProvisionedUser{}, e
	}
	var user struct {
		ID  json.Number `json:"id"`
		SIS string      `json:"sis_user_id"`
	}
	if code == 404 {
		values := url.Values{"user[name]": {name}, "user[skip_registration]": {"true"}, "pseudonym[unique_id]": {username}, "pseudonym[sis_user_id]": {sis}, "pseudonym[authentication_provider_id]": {authProvider}, "pseudonym[send_confirmation]": {"false"}}
		raw, code, e = c.requestJSON(ctx, "POST", "/api/v1/accounts/"+c.account+"/users", values)
		if e != nil {
			return ProvisionedUser{}, e
		}
		if code < 200 || code >= 300 {
			return ProvisionedUser{}, errors.New("Canvas account creation was not confirmed; an existing login may need explicit linking")
		}
	} else if code != 200 {
		return ProvisionedUser{}, errors.New("Canvas identity lookup failed")
	}
	if json.Unmarshal(raw, &user) != nil || !numeric.MatchString(user.ID.String()) || user.SIS != sis {
		return ProvisionedUser{}, errors.New("Canvas returned a different resident identity")
	}
	raw, code, e = c.requestJSON(ctx, "GET", "/api/v1/users/"+user.ID.String()+"/logins", nil)
	if e != nil || code != 200 {
		return ProvisionedUser{}, errors.New("Canvas login could not be verified")
	}
	var logins []struct {
		ID       json.Number `json:"id"`
		Account  json.Number `json:"account_id"`
		Unique   string      `json:"unique_id"`
		Provider json.Number `json:"authentication_provider_id"`
	}
	if json.Unmarshal(raw, &logins) != nil {
		return ProvisionedUser{}, errors.New("Invalid Canvas login response")
	}
	for _, l := range logins {
		if l.Account.String() == c.account && l.Unique == username && l.Provider.String() == authProvider && numeric.MatchString(l.ID.String()) {
			return ProvisionedUser{ID: user.ID.String(), LoginID: l.ID.String()}, nil
		}
	}
	return ProvisionedUser{}, errors.New("Existing Canvas identity does not have the expected sign-in login; review its account link")
}

// EnrollResident enrolls user as an active student under role, the resident
// restriction role. An active enrollment under another role is converted
// (convertEnrollment); an inactive or invited one is never resumed
// implicitly.
func (c *Client) EnrollResident(ctx context.Context, course, user, role string) (Enrollment, error) {
	if role != "" && !numeric.MatchString(role) {
		return Enrollment{}, errors.New("Invalid resident role")
	}
	if !numeric.MatchString(course) || !numeric.MatchString(user) {
		return Enrollment{}, errors.New("Invalid course or resident")
	}
	courses, e := c.PublishedCourses(ctx)
	if e != nil {
		return Enrollment{}, e
	}
	found := false
	for _, v := range courses {
		if v.ID == course {
			found = true
		}
	}
	if !found {
		return Enrollment{}, errors.New("Course is not published in the configured Canvas account")
	}
	if e := c.disableStudentGroups(ctx, course); e != nil {
		return Enrollment{}, e
	}
	rows, e := c.Enrollments(ctx, course)
	if e != nil {
		return Enrollment{}, e
	}
	var match *Enrollment
	for _, row := range rows {
		if row.StudentID == user {
			if match != nil {
				return Enrollment{}, errors.New("Multiple existing enrollments require review")
			}
			copy := row
			match = &copy
		}
	}
	if match != nil {
		if match.State == "active" {
			if role != "" {
				d, e := c.enrollmentDetail(ctx, match.ID, user, course)
				if e != nil {
					return Enrollment{}, e
				}
				if d.Role != role {
					return c.convertEnrollment(ctx, course, match.ID, user, role)
				}
			}
			return *match, nil
		}
		return Enrollment{}, errors.New("An existing inactive or invited enrollment requires explicit review")
	}
	values := url.Values{"enrollment[user_id]": {user}, "enrollment[type]": {"StudentEnrollment"}, "enrollment[enrollment_state]": {"active"}, "enrollment[notify]": {"false"}}
	if role != "" {
		values.Set("enrollment[role_id]", role)
	}
	_, code, e := c.requestJSON(ctx, "POST", "/api/v1/courses/"+course+"/enrollments", values)
	if e != nil {
		return Enrollment{}, e
	}
	if code < 200 || code >= 300 {
		return Enrollment{}, errors.New("Canvas did not confirm enrollment creation")
	}
	rows, e = c.Enrollments(ctx, course)
	if e != nil {
		return Enrollment{}, e
	}
	for _, row := range rows {
		if row.StudentID == user && row.State == "active" {
			if role != "" {
				d, e := c.enrollmentDetail(ctx, row.ID, user, course)
				if e != nil {
					return Enrollment{}, e
				}
				if d.Role != role {
					return Enrollment{}, errors.New("Canvas enrolled the resident under another role")
				}
			}
			return row, nil
		}
	}
	return Enrollment{}, errors.New("Canvas enrollment is not active")
}
