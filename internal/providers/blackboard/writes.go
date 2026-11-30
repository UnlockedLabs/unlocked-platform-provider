package blackboard

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

// Account creation and enrollment. As with Canvas, every write is confirmed by
// reading Learn back, so a lost response is retried without creating a second
// account or membership.

// residentIdentity is an UnlockEd login identity (a Kratos UUID).
var residentIdentity = regexp.MustCompile(`^[a-f0-9-]{36}$`)

// errForbiddenWrite is a 403 on a write: the integration user's role doesn't
// allow it.
var errForbiddenWrite = errors.New("The Learn integration user isn't allowed to make this change. Give it a role that can create users and manage course memberships.")

// CreateStudent returns the resident's Learn account, creating it if there is
// none. The account's externalId is "unlocked:<identity>" and its userName is
// the resident's UnlockEd username. Learn requires a password on creation; a
// random one is set and never kept, so the account can't be signed in to with
// a password. An existing account that is unavailable, or a username already
// taken by someone else, is left for review rather than changed.
func (c *Client) CreateStudent(ctx context.Context, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	identity, username := r.ExternalID, strings.TrimSpace(r.Username)
	given, family := strings.TrimSpace(r.FirstName), strings.TrimSpace(r.LastName)
	if !residentIdentity.MatchString(identity) || username == "" || len(username) > 100 || given == "" || family == "" {
		return providers.ProvisionedUser{}, errors.New("Resident identity, username, first name and last name are required")
	}
	if u, found, err := c.StudentByIdentity(ctx, identity); err != nil || found {
		return existingStudent(u, err)
	}
	password, err := unusablePassword()
	if err != nil {
		return providers.ProvisionedUser{}, err
	}
	body := map[string]any{
		"externalId":   externalID(identity),
		"userName":     username,
		"password":     password,
		"name":         map[string]string{"given": given, "family": family},
		"availability": availability{Available: "Yes"},
	}
	status, _, err := c.send(ctx, http.MethodPost, apiPrefix+"v1/users", body)
	if err != nil {
		// The outcome is unknown; the read below settles it.
		status = 0
	}
	switch status {
	case http.StatusForbidden:
		return providers.ProvisionedUser{}, errForbiddenWrite
	case http.StatusCreated, http.StatusOK, http.StatusConflict, 0:
	default:
		return providers.ProvisionedUser{}, errors.New("Blackboard Learn didn't create the resident's account")
	}
	u, found, err := c.StudentByIdentity(ctx, identity)
	if err != nil {
		return providers.ProvisionedUser{}, err
	}
	if !found {
		if status == http.StatusConflict {
			return providers.ProvisionedUser{}, errors.New("Another Learn account already uses this resident's username. Review it in Learn before enrolling the resident.")
		}
		return providers.ProvisionedUser{}, errors.New("Blackboard Learn account creation was not confirmed")
	}
	return existingStudent(u, nil)
}

// existingStudent returns an account found by identity, if it can be used.
func existingStudent(u providers.User, err error) (providers.ProvisionedUser, error) {
	if err != nil {
		return providers.ProvisionedUser{}, err
	}
	if !u.Active {
		return providers.ProvisionedUser{}, errors.New("The resident's Learn account is unavailable. Review it in Learn before enrolling the resident.")
	}
	return providers.ProvisionedUser{ID: u.ID}, nil
}

// unusablePassword is a random password nobody is told.
func unusablePassword() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// membership is one user's membership in one course.
type membership struct {
	UserID       string       `json:"userId"`
	CourseID     string       `json:"courseId"`
	CourseRoleID string       `json:"courseRoleId"`
	Availability availability `json:"availability"`
}

// enrollment is m in the common contract, with Learn's membership key as
// its ID.
func (m membership) enrollment(course, user string) providers.Enrollment {
	state := "inactive"
	if m.Availability.Available == "Yes" {
		state = "active"
	}
	return providers.Enrollment{ID: course + ":" + user, StudentID: user, CourseID: course, State: state}
}

// readMembership reads user's membership in course; found is false when
// there is none.
func (c *Client) readMembership(ctx context.Context, course, user string) (membership, bool, error) {
	status, raw, err := c.get(ctx, apiPrefix+"v1/courses/"+course+"/users/"+user+"?fields=userId,courseId,courseRoleId,availability")
	switch {
	case err != nil:
		return membership{}, false, err
	case status == http.StatusNotFound:
		return membership{}, false, nil
	case status == http.StatusForbidden:
		return membership{}, false, errForbidden
	case status != http.StatusOK:
		return membership{}, false, errors.New("Blackboard Learn membership response failed")
	}
	var m membership
	if json.Unmarshal(raw, &m) != nil || m.UserID != user || (m.CourseID != "" && m.CourseID != course) {
		return membership{}, false, errors.New("invalid Blackboard Learn membership")
	}
	return m, true, nil
}

// course checks that course is a course residents can be enrolled in: not an
// organization and not disabled.
func (c *Client) course(ctx context.Context, course string) error {
	status, raw, err := c.get(ctx, apiPrefix+"v3/courses/"+course+"?fields=id,organization,availability")
	switch {
	case err != nil:
		return err
	case status == http.StatusNotFound:
		return errors.New("The course isn't on this Learn site")
	case status != http.StatusOK:
		return errors.New("Blackboard Learn course response failed")
	}
	var v struct {
		ID           string       `json:"id"`
		Organization bool         `json:"organization"`
		Availability availability `json:"availability"`
	}
	if json.Unmarshal(raw, &v) != nil || v.ID != course {
		return errors.New("invalid Blackboard Learn course")
	}
	if v.Organization || v.Availability.Available == "Disabled" {
		return errors.New("The course is a Learn organization or is disabled")
	}
	return nil
}

// Enroll makes user an available student in course. An existing available
// student membership is returned as is; an unavailable one, or a membership
// with another role, is never changed implicitly.
func (c *Client) Enroll(ctx context.Context, course, user string) (providers.Enrollment, error) {
	if !primaryID.MatchString(course) || !primaryID.MatchString(user) {
		return providers.Enrollment{}, errors.New("Invalid course or resident")
	}
	if err := c.course(ctx, course); err != nil {
		return providers.Enrollment{}, err
	}
	m, found, err := c.readMembership(ctx, course, user)
	if err != nil {
		return providers.Enrollment{}, err
	}
	if !found {
		body := map[string]any{"courseRoleId": "Student", "availability": availability{Available: "Yes"}}
		status, _, err := c.send(ctx, http.MethodPut, apiPrefix+"v1/courses/"+course+"/users/"+user, body)
		if err == nil && status == http.StatusForbidden {
			return providers.Enrollment{}, errForbiddenWrite
		}
		if err == nil && status != http.StatusCreated && status != http.StatusOK && status != http.StatusConflict {
			return providers.Enrollment{}, errors.New("Blackboard Learn didn't create the enrollment")
		}
		// A lost response or a conflict is settled by reading back.
		if m, found, err = c.readMembership(ctx, course, user); err != nil {
			return providers.Enrollment{}, err
		}
		if !found {
			return providers.Enrollment{}, errors.New("Blackboard Learn enrollment was not confirmed")
		}
	}
	if m.CourseRoleID != "Student" {
		return providers.Enrollment{}, errors.New("The resident is already in this course with a role other than student. Review it in Learn.")
	}
	if m.Availability.Available != "Yes" {
		return providers.Enrollment{}, errors.New("An existing unavailable enrollment requires explicit review")
	}
	return m.enrollment(course, user), nil
}

// SetEnrollmentState makes a student membership available ("active") or
// unavailable ("inactive"). Learn keeps an unavailable membership and its
// work, so resuming restores it. A membership Learn has disabled is not
// resumed.
func (c *Client) SetEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	course, user := r.CourseID, r.StudentID
	if !primaryID.MatchString(course) || !primaryID.MatchString(user) || r.EnrollmentID != course+":"+user || (r.State != "active" && r.State != "inactive") {
		return providers.Enrollment{}, errors.New("invalid enrollment state request")
	}
	m, found, err := c.readMembership(ctx, course, user)
	if err != nil {
		return providers.Enrollment{}, err
	}
	if !found {
		return providers.Enrollment{}, errors.New("enrollment not found")
	}
	if m.CourseRoleID != "Student" {
		return providers.Enrollment{}, errors.New("the membership isn't a student enrollment")
	}
	if m.enrollment(course, user).State == r.State {
		return m.enrollment(course, user), nil
	}
	want := "No"
	if r.State == "active" {
		if m.Availability.Available != "No" {
			return providers.Enrollment{}, errors.New("only unavailable enrollments can resume")
		}
		want = "Yes"
	}
	status, _, err := c.send(ctx, http.MethodPatch, apiPrefix+"v1/courses/"+course+"/users/"+user, map[string]any{"availability": availability{Available: want}})
	if err == nil && status == http.StatusForbidden {
		return providers.Enrollment{}, errForbiddenWrite
	}
	if err == nil && status != http.StatusOK && status != http.StatusNoContent {
		return providers.Enrollment{}, errors.New("enrollment change rejected")
	}
	// Whether or not the response arrived, Learn's state decides.
	if m, found, err = c.readMembership(ctx, course, user); err != nil {
		return providers.Enrollment{}, err
	}
	if !found || m.CourseRoleID != "Student" || m.Availability.Available != want {
		return providers.Enrollment{}, errors.New("enrollment state not confirmed")
	}
	return m.enrollment(course, user), nil
}
