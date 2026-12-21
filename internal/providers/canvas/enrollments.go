package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type Enrollment = providers.Enrollment

// Enrollments lists a course's active, invited and inactive student
// enrollments.
func (c *Client) Enrollments(ctx context.Context, course string) ([]Enrollment, error) {
	if !numeric.MatchString(course) {
		return nil, errors.New("invalid course")
	}
	target := c.base.String() + "/api/v1/courses/" + course + "/enrollments?type[]=StudentEnrollment&state[]=active&state[]=invited&state[]=inactive&per_page=100"
	rows := []Enrollment{}
	seen := map[string]bool{}
	for page := 0; page < 100; page++ {
		u, e := url.Parse(target)
		if e != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host || u.User != nil || seen[target] {
			return nil, errors.New("unsafe enrollment pagination")
		}
		seen[target] = true
		req, e := http.NewRequestWithContext(ctx, "GET", target, nil)
		if e != nil {
			return nil, e
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		resp, e := c.http.Do(req)
		if e != nil {
			return nil, errors.New("enrollment request failed")
		}
		raw, e := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024+1))
		_ = resp.Body.Close()
		if e != nil || len(raw) > 8*1024*1024 || resp.StatusCode != 200 {
			return nil, errors.New("enrollment response failed")
		}
		var batch []struct {
			ID       json.Number `json:"id"`
			UserID   json.Number `json:"user_id"`
			CourseID json.Number `json:"course_id"`
			State    string      `json:"enrollment_state"`
			Type     string      `json:"type"`
			User     struct {
				Name string `json:"name"`
			} `json:"user"`
		}
		if json.Unmarshal(raw, &batch) != nil || batch == nil {
			return nil, errors.New("invalid enrollment collection")
		}
		for _, r := range batch {
			if r.Type != "StudentEnrollment" {
				continue
			}
			if !numeric.MatchString(r.ID.String()) || !numeric.MatchString(r.UserID.String()) || r.CourseID.String() != course {
				return nil, errors.New("invalid enrollment identity")
			}
			rows = append(rows, Enrollment{ID: r.ID.String(), StudentID: r.UserID.String(), CourseID: course, State: r.State, StudentName: r.User.Name})
		}
		match := nextLink.FindStringSubmatch(resp.Header.Get("Link"))
		if len(match) == 0 {
			return rows, nil
		}
		next, e := url.Parse(match[1])
		if e != nil {
			return nil, e
		}
		target = u.ResolveReference(next).String()
	}
	return nil, errors.New("enrollment pagination exceeded limit")
}

// SetEnrollmentState suspends or resumes one student enrollment after
// checking it belongs to user. With role, the resident role, an enrollment
// made active must have that role: Canvas can't change an enrollment's role,
// so one under another role is converted (see convertEnrollment), the only
// time an enrollment is concluded. It never deletes one.
func (c *Client) SetEnrollmentState(ctx context.Context, course, enrollment, user, state, role string) (Enrollment, error) {
	if !numeric.MatchString(enrollment) || !numeric.MatchString(user) || (state != "inactive" && state != "active") || (role != "" && !numeric.MatchString(role)) {
		return Enrollment{}, errors.New("invalid enrollment state request")
	}
	list, e := c.Enrollments(ctx, course)
	if e != nil {
		return Enrollment{}, e
	}
	found := false
	for _, r := range list {
		if r.ID == enrollment {
			if r.StudentID != user {
				return Enrollment{}, errors.New("enrollment user mismatch")
			}
			found = true
			if state == "active" && role != "" && (r.State == "active" || r.State == "inactive") {
				d, e := c.enrollmentDetail(ctx, enrollment, user, course)
				if e != nil {
					return Enrollment{}, e
				}
				if d.Role != role {
					return c.convertEnrollment(ctx, course, enrollment, user, role, d.Section)
				}
			}
			if r.State == state {
				return r, nil
			}
			if state == "active" && r.State != "inactive" {
				return Enrollment{}, errors.New("only inactive enrollments can resume")
			}
		}
	}
	if !found {
		if state == "active" && role != "" {
			return c.resumeConverted(ctx, course, enrollment, user, role)
		}
		return Enrollment{}, providers.ErrEnrollmentNotFound
	}
	method, path := "DELETE", "/api/v1/courses/"+course+"/enrollments/"+enrollment+"?task=deactivate"
	if state == "active" {
		method = "PUT"
		path = "/api/v1/courses/" + course + "/enrollments/" + enrollment + "/reactivate"
	}
	_, code, e := c.requestJSON(ctx, method, path, nil)
	if e != nil {
		return Enrollment{}, errors.New("enrollment change outcome unknown")
	}
	if code < 200 || code >= 300 {
		return Enrollment{}, errors.New("enrollment change rejected")
	}
	list, e = c.Enrollments(ctx, course)
	if e != nil {
		return Enrollment{}, e
	}
	for _, r := range list {
		if r.ID == enrollment && r.StudentID == user && r.State == state {
			return r, nil
		}
	}
	return Enrollment{}, errors.New("enrollment state not confirmed")
}

// resumeConverted finishes a conversion whose new enrollment wasn't made: the
// old one, no longer listed, was concluded under another role. Any other
// enrollment that isn't listed is not found; a concluded one is never
// reactivated.
func (c *Client) resumeConverted(ctx context.Context, course, enrollment, user, role string) (Enrollment, error) {
	d, e := c.enrollmentDetail(ctx, enrollment, user, course)
	if e != nil {
		return Enrollment{}, e
	}
	if d.State != "completed" || d.Role == role {
		return Enrollment{}, providers.ErrEnrollmentNotFound
	}
	return c.enroll(ctx, course, user, role, d.Section)
}

// convertEnrollment gives user an active enrollment under role in place of
// enrollment, which has another role: Canvas can't change an enrollment's
// role. The old one is concluded, never deleted, so its history stays;
// submissions belong to the user, so the new one has them. The new one goes
// in the old one's section. A retry after the conclude finds the old one
// concluded (resumeConverted) and only enrolls.
func (c *Client) convertEnrollment(ctx context.Context, course, enrollment, user, role, section string) (Enrollment, error) {
	if e := c.refuseStaffEnrollment(ctx, course, user); e != nil {
		return Enrollment{}, e
	}
	_, code, e := c.requestJSON(ctx, "DELETE", "/api/v1/courses/"+course+"/enrollments/"+enrollment+"?task=conclude", nil)
	if e != nil {
		return Enrollment{}, errors.New("enrollment conclude outcome unknown")
	}
	if code < 200 || code >= 300 {
		return Enrollment{}, errors.New("enrollment conclude rejected")
	}
	return c.enroll(ctx, course, user, role, section)
}

// refuseStaffEnrollment returns ErrStaffEnrollment when user has an
// enrollment in course that isn't a student one (teacher, TA, designer or
// observer): converting their student enrollment would leave that access in
// place, so staff review it in Canvas.
func (c *Client) refuseStaffEnrollment(ctx context.Context, course, user string) error {
	raw, code, e := c.requestJSON(ctx, "GET", "/api/v1/courses/"+course+"/enrollments?user_id="+user+"&state[]=active&state[]=invited&state[]=inactive&per_page=100", nil)
	var rows []struct {
		UserID json.Number `json:"user_id"`
		Type   string      `json:"type"`
	}
	if e != nil || code != 200 || json.Unmarshal(raw, &rows) != nil {
		return errors.New("resident's course enrollments could not be read")
	}
	for _, r := range rows {
		if r.UserID.String() != user {
			return errors.New("invalid enrollment identity")
		}
		if r.Type != "StudentEnrollment" {
			return providers.ErrStaffEnrollment
		}
	}
	return nil
}

type enrollmentDetail struct {
	Role    string
	State   string
	Section string
	// Used is true when Canvas has any activity for the enrollment.
	Used bool
}

// enrollmentDetail reads one of user's enrollments in course, in any state,
// with its role. It's ErrEnrollmentNotFound when Canvas has none, and
// ErrStaffEnrollment when it isn't a student enrollment (a custom student
// role is one).
func (c *Client) enrollmentDetail(ctx context.Context, id, user, course string) (enrollmentDetail, error) {
	raw, status, e := c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account+"/enrollments/"+id, nil)
	if e != nil {
		return enrollmentDetail{}, errors.New("enrollment lookup failed")
	}
	if status == 404 {
		return enrollmentDetail{}, providers.ErrEnrollmentNotFound
	}
	var row struct {
		ID     json.Number `json:"id"`
		User   json.Number `json:"user_id"`
		Course json.Number `json:"course_id"`
		Role   json.Number `json:"role_id"`
		Sect   json.Number `json:"course_section_id"`
		Type   string      `json:"type"`
		State  string      `json:"enrollment_state"`
		Last   *string     `json:"last_activity_at"`
		Time   json.Number `json:"total_activity_time"`
	}
	if status != 200 || json.Unmarshal(raw, &row) != nil || row.ID.String() != id || !numeric.MatchString(row.Role.String()) {
		return enrollmentDetail{}, errors.New("enrollment lookup failed")
	}
	if row.User.String() != user || row.Course.String() != course {
		return enrollmentDetail{}, errors.New("enrollment user mismatch")
	}
	if row.Type != "StudentEnrollment" {
		return enrollmentDetail{}, providers.ErrStaffEnrollment
	}
	used := row.Last != nil || (row.Time != "" && row.Time != "0")
	section := row.Sect.String()
	if !numeric.MatchString(section) {
		section = ""
	}
	return enrollmentDetail{Role: row.Role.String(), State: row.State, Section: section, Used: used}, nil
}

// StudentEnrollments lists user's active, invited and inactive student
// enrollments in the account's courses, published or not, reading the
// user's enrollments once instead of every course's. A user's enrollments
// span the whole Canvas site, so those in other accounts' courses are left
// out.
func (c *Client) StudentEnrollments(ctx context.Context, user string) ([]Enrollment, error) {
	if !numeric.MatchString(user) {
		return nil, errors.New("invalid user")
	}
	var rows []Enrollment
	err := c.getPages(ctx, "/api/v1/users/"+user+"/enrollments?type[]=StudentEnrollment&state[]=active&state[]=invited&state[]=inactive&per_page=100", func(raw []byte) error {
		var batch []struct {
			ID       json.Number `json:"id"`
			UserID   json.Number `json:"user_id"`
			CourseID json.Number `json:"course_id"`
			State    string      `json:"enrollment_state"`
			Type     string      `json:"type"`
		}
		if json.Unmarshal(raw, &batch) != nil || batch == nil {
			return errors.New("invalid enrollment collection")
		}
		for _, r := range batch {
			if r.Type != "StudentEnrollment" {
				continue
			}
			if !numeric.MatchString(r.ID.String()) || !numeric.MatchString(r.CourseID.String()) || r.UserID.String() != user {
				return errors.New("invalid enrollment identity")
			}
			rows = append(rows, Enrollment{ID: r.ID.String(), StudentID: user, CourseID: r.CourseID.String(), State: r.State})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []Enrollment{}, nil
	}
	mine, err := c.accountCourses(ctx)
	if err != nil {
		return nil, err
	}
	out := []Enrollment{}
	for _, r := range rows {
		if mine[r.CourseID] {
			out = append(out, r)
		}
	}
	return out, nil
}

// accountCourses is the IDs of the account's courses, its sub-accounts'
// included, in any state but deleted.
func (c *Client) accountCourses(ctx context.Context) (map[string]bool, error) {
	ids := map[string]bool{}
	err := c.getPages(ctx, "/api/v1/accounts/"+c.account+"/courses?per_page=100", func(raw []byte) error {
		var batch []struct {
			ID json.Number `json:"id"`
		}
		if json.Unmarshal(raw, &batch) != nil || batch == nil {
			return errors.New("invalid Canvas course collection")
		}
		for _, row := range batch {
			if !numeric.MatchString(row.ID.String()) {
				return errors.New("invalid Canvas course record")
			}
			ids[row.ID.String()] = true
		}
		return nil
	})
	return ids, err
}
