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
	// The user is made in the configured account, but its login is kept
	// on the root account.
	root, e := c.rootAccount(ctx)
	if e != nil {
		return ProvisionedUser{}, e
	}
	logins, e := c.logins(ctx, user.ID.String())
	if e != nil {
		return ProvisionedUser{}, e
	}
	for _, l := range logins {
		if l.Account.String() != root || l.Unique != username || !numeric.MatchString(l.ID.String()) {
			continue
		}
		// A login made for another provider, such as the OpenID Connect one
		// SAML replaced, is moved to authProvider.
		if l.Provider.String() != authProvider {
			if e := c.putLoginProvider(ctx, l.ID.String(), authProvider); e != nil {
				return ProvisionedUser{}, e
			}
		}
		return ProvisionedUser{ID: user.ID.String(), LoginID: l.ID.String()}, nil
	}
	return ProvisionedUser{}, errors.New("Existing Canvas identity does not have the expected sign-in login; review its account link")
}

// EnrollResident enrolls user as an active student under role, the resident
// restriction role. A student enrollment they already have, such as one made
// outside UnlockEd, is used: an active or inactive one under role is kept or
// reactivated, one under another role is converted (convertEnrollment), and
// an invitation is replaced (replaceInvitation). Without role an inactive or
// invited enrollment is never resumed implicitly.
func (c *Client) EnrollResident(ctx context.Context, course, user, role string) (Enrollment, error) {
	return c.enroll(ctx, course, user, role, "")
}

// enroll is EnrollResident with the course section a new enrollment goes in:
// the section of the enrollment it replaces, so the resident keeps that
// section's assignments, dates and teachers. Without one Canvas uses the
// course's default section.
func (c *Client) enroll(ctx context.Context, course, user, role, section string) (Enrollment, error) {
	if role != "" && !numeric.MatchString(role) {
		return Enrollment{}, errors.New("Invalid resident role")
	}
	if section != "" && !numeric.MatchString(section) {
		return Enrollment{}, errors.New("Invalid course section")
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
					return c.convertEnrollment(ctx, course, match.ID, user, role, d.Section)
				}
			}
			return *match, nil
		}
		switch {
		case role == "" || (match.State != "inactive" && match.State != "invited"):
			return Enrollment{}, errors.New("An existing inactive or invited enrollment requires explicit review")
		case match.State == "inactive":
			return c.SetEnrollmentState(ctx, course, match.ID, user, "active", role)
		}
		if section, e = c.replaceInvitation(ctx, course, match.ID, user); e != nil {
			return Enrollment{}, e
		}
	} else if section == "" && role != "" {
		// A retry after a conversion or a replaced invitation no longer
		// lists the enrollment it replaces.
		if section, e = c.replacedSection(ctx, course, user); e != nil {
			return Enrollment{}, e
		}
	}
	values := url.Values{"enrollment[user_id]": {user}, "enrollment[type]": {"StudentEnrollment"}, "enrollment[enrollment_state]": {"active"}, "enrollment[notify]": {"false"}}
	if role != "" {
		values.Set("enrollment[role_id]", role)
	}
	if section != "" {
		values.Set("enrollment[course_section_id]", section)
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

// replacedSection is the section of user's latest concluded or deleted
// student enrollment in course: the one a conversion concluded or the
// invitation it replaced, if an earlier try got that far. It's empty when
// they have none.
func (c *Client) replacedSection(ctx context.Context, course, user string) (string, error) {
	raw, code, e := c.requestJSON(ctx, "GET", "/api/v1/courses/"+course+"/enrollments?user_id="+user+"&type[]=StudentEnrollment&state[]=completed&state[]=deleted&per_page=100", nil)
	var rows []struct {
		ID      json.Number `json:"id"`
		UserID  json.Number `json:"user_id"`
		Section json.Number `json:"course_section_id"`
	}
	if e != nil || code != 200 || json.Unmarshal(raw, &rows) != nil {
		return "", errors.New("resident's earlier enrollments could not be read")
	}
	latest, section := int64(0), ""
	for _, r := range rows {
		if r.UserID.String() != user {
			return "", errors.New("invalid enrollment identity")
		}
		id, err := r.ID.Int64()
		if err != nil {
			return "", errors.New("resident's earlier enrollments could not be read")
		}
		if id > latest {
			latest, section = id, r.Section.String()
		}
	}
	if !numeric.MatchString(section) {
		section = ""
	}
	return section, nil
}

// replaceInvitation removes user's pending invitation to course so they can
// be enrolled under the resident role. Canvas would conclude an invitation
// too, but it was never accepted, so it has no history to keep and is
// deleted, as is only ever done to an invitation: one Canvas shows any
// activity for is left for review. Accepting it would have given the role
// it was sent with. It returns the invitation's section, for the new
// enrollment. A retry no longer finds it and only enrolls.
func (c *Client) replaceInvitation(ctx context.Context, course, id, user string) (string, error) {
	if e := c.refuseStaffEnrollment(ctx, course, user); e != nil {
		return "", e
	}
	d, e := c.enrollmentDetail(ctx, id, user, course)
	if e != nil {
		return "", e
	}
	if d.State != "invited" || d.Used {
		return "", errors.New("An existing invited enrollment with activity requires explicit review")
	}
	_, code, e := c.requestJSON(ctx, "DELETE", "/api/v1/courses/"+course+"/enrollments/"+id+"?task=delete", nil)
	if e != nil {
		return "", errors.New("invitation removal outcome unknown")
	}
	if code < 200 || code >= 300 {
		return "", errors.New("Canvas didn't remove the resident's earlier invitation to this course")
	}
	rows, e := c.Enrollments(ctx, course)
	if e != nil {
		return "", e
	}
	for _, row := range rows {
		if row.ID == id {
			return "", errors.New("Canvas didn't remove the resident's earlier invitation to this course")
		}
	}
	return d.Section, nil
}
