package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"unlocked-platform-provider/internal/providers"
)

type Enrollment = providers.Enrollment

// Enrollments lists a course's student enrollments that are active, invited
// or inactive, following pagination on the same origin only.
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
			rows = append(rows, Enrollment{ID: r.ID.String(), StudentID: r.UserID.String(), CourseID: course, State: r.State})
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

// SetEnrollmentState suspends (inactive) or resumes (active) one student
// enrollment, after checking it belongs to user, and reads the result back.
// It never deletes or concludes an enrollment. Ported from
// UnlockEdLMSConnector.
func (c *Client) SetEnrollmentState(ctx context.Context, course, enrollment, user, state string) (Enrollment, error) {
	if !numeric.MatchString(enrollment) || !numeric.MatchString(user) || (state != "inactive" && state != "active") {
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
			if r.State == state {
				return r, nil
			}
			if state == "active" && r.State != "inactive" {
				return Enrollment{}, errors.New("only inactive enrollments can resume")
			}
		}
	}
	if !found {
		return Enrollment{}, errors.New("enrollment not found")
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
