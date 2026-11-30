package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
)

// Student-organized groups let a student create a group and invite
// classmates into its own discussions and announcements. It's a course
// setting, not a role permission, so a resident's restriction role can't block
// it; the connector turns it off on every course it enrolls a resident in.

// disableStudentGroups turns off student-organized groups for course and
// reads the setting back.
func (c *Client) disableStudentGroups(ctx context.Context, course string) error {
	read := func() (bool, error) {
		raw, code, e := c.requestJSON(ctx, "GET", "/api/v1/courses/"+course+"/settings", nil)
		if e != nil || code != 200 {
			return false, errors.New("Canvas course settings could not be read")
		}
		var s struct {
			Allow *bool `json:"allow_student_organized_groups"`
		}
		if json.Unmarshal(raw, &s) != nil || s.Allow == nil {
			return false, errors.New("Canvas course settings did not include student-organized groups")
		}
		return *s.Allow, nil
	}
	allowed, e := read()
	if e != nil || !allowed {
		return e
	}
	_, code, e := c.requestJSON(ctx, "PUT", "/api/v1/courses/"+course+"/settings", url.Values{"allow_student_organized_groups": {"false"}})
	if e != nil || code < 200 || code >= 300 {
		return errors.New("Canvas did not accept turning off student-organized groups for the course")
	}
	if allowed, e = read(); e != nil {
		return e
	}
	if allowed {
		return errors.New("Canvas still allows student-organized groups in the course")
	}
	return nil
}
