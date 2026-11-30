package blackboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"

	"unlocked-platform-provider/internal/providers"
)

// primaryID is a Learn primary key, such as "_123_1". Paths use it rather
// than courseId or externalId, which a school can change.
var primaryID = regexp.MustCompile(`^_[0-9]+_[0-9]+$`)

// externalID is the Learn externalId UnlockEd gives a resident's account:
// "unlocked:<identity ID>", the same as their Canvas SIS ID.
func externalID(identity string) string { return "unlocked:" + identity }

// availability is Learn's availability object. available is "Yes", "No",
// "Disabled" or, for courses, "Term" (follows the course's term).
type availability struct {
	Available string `json:"available"`
}

// Version reads the Learn release, as "major.minor.patch".
func (c *Client) Version(ctx context.Context) (string, error) {
	status, raw, err := c.get(ctx, apiPrefix+"v1/system/version")
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", errors.New("Blackboard Learn version response failed")
	}
	var v struct {
		Learn *struct {
			Major, Minor, Patch int
		} `json:"learn"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Learn == nil || v.Learn.Major <= 0 {
		return "", errors.New("invalid Blackboard Learn version")
	}
	return fmt.Sprintf("%d.%d.%d", v.Learn.Major, v.Learn.Minor, v.Learn.Patch), nil
}

// Courses lists the site's courses. Organizations (Learn's non-course
// groups) and disabled courses are left out.
func (c *Client) Courses(ctx context.Context) ([]providers.Course, error) {
	raw, err := c.results(ctx, apiPrefix+"v3/courses", url.Values{"fields": {"id,courseId,name,organization,availability"}})
	if err != nil {
		return nil, err
	}
	result := []providers.Course{}
	seen := map[string]bool{}
	for _, record := range raw {
		var course struct {
			ID           string       `json:"id"`
			CourseID     string       `json:"courseId"`
			Name         string       `json:"name"`
			Organization bool         `json:"organization"`
			Availability availability `json:"availability"`
		}
		if json.Unmarshal(record, &course) != nil || !primaryID.MatchString(course.ID) || seen[course.ID] {
			return nil, errors.New("invalid or repeated Blackboard Learn course")
		}
		seen[course.ID] = true
		if course.Organization || course.Availability.Available == "Disabled" {
			continue
		}
		name := course.Name
		if name == "" {
			name = course.CourseID
		}
		result = append(result, providers.Course{ID: course.ID, Name: name})
	}
	return result, nil
}

// user is a Learn user record.
type user struct {
	ID         string `json:"id"`
	UserName   string `json:"userName"`
	ExternalID string `json:"externalId"`
	Name       struct {
		Given  string `json:"given"`
		Family string `json:"family"`
	} `json:"name"`
	Availability availability `json:"availability"`
}

// StudentByIdentity finds the account UnlockEd created for an identity, by
// its externalId. found is false when there is none.
func (c *Client) StudentByIdentity(ctx context.Context, identity string) (providers.User, bool, error) {
	want := externalID(identity)
	raw, err := c.results(ctx, apiPrefix+"v1/users", url.Values{"externalId": {want}, "fields": {"id,userName,externalId,name,availability"}})
	if err != nil {
		return providers.User{}, false, err
	}
	var match []user
	for _, record := range raw {
		var u user
		if json.Unmarshal(record, &u) != nil || !primaryID.MatchString(u.ID) {
			return providers.User{}, false, errors.New("invalid Blackboard Learn user")
		}
		// The filter is documented; matching again keeps an ignored filter
		// from returning someone else.
		if u.ExternalID == want {
			match = append(match, u)
		}
	}
	switch len(match) {
	case 0:
		return providers.User{}, false, nil
	case 1:
		u := match[0]
		return providers.User{ID: u.ID, Username: u.UserName, FirstName: u.Name.Given, LastName: u.Name.Family, Active: u.Availability.Available == "Yes"}, true, nil
	}
	return providers.User{}, false, errors.New("more than one Blackboard Learn user has this external ID")
}

// Memberships lists a course's students. State is "active" when the
// membership is available and "inactive" otherwise; the enrollment ID is
// "<course>:<user>", Learn's own key for a membership.
func (c *Client) Memberships(ctx context.Context, course string) ([]providers.Enrollment, error) {
	if !primaryID.MatchString(course) {
		return nil, errors.New("invalid Blackboard Learn course ID")
	}
	raw, err := c.results(ctx, apiPrefix+"v1/courses/"+course+"/users", url.Values{"role": {"Student"}, "fields": {"userId,courseId,courseRoleId,availability"}})
	if err != nil {
		return nil, err
	}
	result := []providers.Enrollment{}
	seen := map[string]bool{}
	for _, record := range raw {
		var m membership
		if json.Unmarshal(record, &m) != nil || !primaryID.MatchString(m.UserID) || (m.CourseID != "" && m.CourseID != course) || seen[m.UserID] {
			return nil, errors.New("invalid or repeated Blackboard Learn membership")
		}
		seen[m.UserID] = true
		// The role filter is documented; checking again keeps an ignored
		// filter from listing instructors as students.
		if m.CourseRoleID != "Student" {
			continue
		}
		result = append(result, m.enrollment(course, m.UserID))
	}
	return result, nil
}

// CheckSetup gets a token, reads the Learn version and courses, and reports
// what isn't implemented. It changes nothing in Learn.
func (c *Client) CheckSetup(ctx context.Context) []providers.SetupCheck {
	checks := []providers.SetupCheck{}
	_, err := c.accessToken(ctx)
	switch {
	case errors.Is(err, errNotAuthorized):
		return append(checks, providers.SetupCheck{ID: "authorized", Label: "Application authorized", Status: "fail", Message: "Learn refused the application. Check the application key and secret. A Learn administrator must also add the application's ID under System Admin, REST API Integrations, with an integration user."})
	case err != nil:
		return append(checks, providers.SetupCheck{ID: "authorized", Label: "Application authorized", Status: "fail", Message: "Learn couldn't be reached at this address."})
	}
	checks = append(checks, providers.SetupCheck{ID: "authorized", Label: "Application authorized", Status: "pass", Message: "Learn accepted UnlockEd's application."})
	if v, err := c.Version(ctx); err != nil {
		checks = append(checks, providers.SetupCheck{ID: "version", Label: "Learn version", Status: "fail", Message: "Learn's version couldn't be read."})
	} else {
		checks = append(checks, providers.SetupCheck{ID: "version", Label: "Learn version", Status: "pass", Message: "Learn " + v + "."})
	}
	courses, err := c.Courses(ctx)
	switch {
	case errors.Is(err, errForbidden):
		checks = append(checks, providers.SetupCheck{ID: "courses", Label: "Courses", Status: "fail", Message: "The integration user isn't allowed to read courses. Give it a role that can."})
	case err != nil:
		checks = append(checks, providers.SetupCheck{ID: "courses", Label: "Courses", Status: "fail", Message: "Courses couldn't be read."})
	default:
		checks = append(checks, providers.SetupCheck{ID: "courses", Label: "Courses", Status: "pass", Message: fmt.Sprintf("Found %d course(s).", len(courses))})
	}
	return append(checks, providers.SetupCheck{ID: "write_operations", Label: "Student creation and enrollment", Status: "not_tested", Message: "Creating students and enrolling them aren't tested by this check. Nothing in Learn was changed."})
}
