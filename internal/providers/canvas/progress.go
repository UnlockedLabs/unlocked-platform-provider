package canvas

import (
	"context"
	"encoding/json"
	"errors"
)

// CourseProgress is Canvas module-requirement progress. Available is false
// when the course has no requirements, so progress is unknown, not zero.
type CourseProgress struct {
	Available bool
	Completed int
	Total     int
}

func (c *Client) Progress(ctx context.Context, course, user string) (CourseProgress, error) {
	if !numeric.MatchString(course) || !numeric.MatchString(user) {
		return CourseProgress{}, errors.New("invalid progress identity")
	}
	raw, code, err := c.requestJSON(ctx, "GET", "/api/v1/courses/"+course+"/users/"+user+"/progress", nil)
	if err != nil || code != 200 {
		return CourseProgress{}, errors.New("course progress unavailable")
	}
	var out struct {
		Total     *int `json:"requirement_count"`
		Completed *int `json:"requirement_completed_count"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Total == nil || out.Completed == nil || *out.Total < 0 || *out.Completed < 0 || *out.Completed > *out.Total {
		return CourseProgress{}, errors.New("invalid course progress")
	}
	if *out.Total == 0 {
		return CourseProgress{}, nil
	}
	return CourseProgress{Available: true, Completed: *out.Completed, Total: *out.Total}, nil
}
