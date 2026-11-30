package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

// Account creation and enrollment, ported from UnlockEdLMSConnector's Canvas
// adapter. Every write is reconciled by reading Canvas back, so a lost
// response is retried without creating a second account or enrollment.

type ProvisionedUser = providers.ProvisionedUser

// residentIdentity is an UnlockEd login identity (a Kratos UUID).
var residentIdentity = regexp.MustCompile(`^[a-f0-9-]{36}$`)

// Provision returns the resident's Canvas user, creating it if needed. The
// user's SIS ID is "unlocked:<identity>", which Canvas keeps unique; the login
// is the resident's UnlockEd username, signed in through the account's
// OpenID Connect provider authProvider, with no Canvas password.
func (c *Client) Provision(ctx context.Context, identity, name, username, authProvider string) (ProvisionedUser, error) {
	if !residentIdentity.MatchString(identity) || strings.TrimSpace(name) == "" || strings.TrimSpace(username) == "" || !numeric.MatchString(authProvider) {
		return ProvisionedUser{}, errors.New("Resident identity and configured sign-in provider are required")
	}
	sis := "unlocked:" + identity
	// Canvas enforces the SIS identifier's uniqueness; exact lookup reconciles a lost create response.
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

// EnrollResident enrolls user in a published course of the account as an
// active student, under role when given (the resident restriction role), after
// turning off student-organized groups in the course. An existing active
// enrollment is returned as is; an inactive or invited one is never resumed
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
				if e := c.verifyResidentRole(ctx, match.ID, user, course, role); e != nil {
					return Enrollment{}, e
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
				if e := c.verifyResidentRole(ctx, row.ID, user, course, role); e != nil {
					return Enrollment{}, e
				}
			}
			return row, nil
		}
	}
	return Enrollment{}, errors.New("Canvas enrollment is not active")
}

// verifyResidentRole confirms enrollment id is user's student enrollment in
// course under role.
func (c *Client) verifyResidentRole(ctx context.Context, id, user, course, role string) error {
	raw, status, e := c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account+"/enrollments/"+id, nil)
	var row struct {
		ID     json.Number `json:"id"`
		User   json.Number `json:"user_id"`
		Course json.Number `json:"course_id"`
		Role   json.Number `json:"role_id"`
		Type   string      `json:"type"`
	}
	if e != nil || status != 200 || json.Unmarshal(raw, &row) != nil || row.ID.String() != id || row.User.String() != user || row.Course.String() != course || row.Type != "StudentEnrollment" || row.Role.String() != role {
		return errors.New("Existing Canvas enrollment needs explicit resident-role reconciliation; no enrollment was replaced")
	}
	return nil
}
