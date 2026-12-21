package kolibri

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type classroom struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Parent string `json:"parent"`
}

type membership struct {
	ID         string `json:"id"`
	User       string `json:"user"`
	Collection string `json:"collection"`
}

func (c *Client) Classes(ctx context.Context) ([]providers.Course, error) {
	var list []classroom
	found, err := c.getJSON(ctx, "/api/auth/classroom/?parent="+c.facility, &list)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kolibri class list not found")
	}
	courses := []providers.Course{}
	for _, cl := range list {
		if kolibriID.MatchString(cl.ID) && cl.Parent == c.facility {
			courses = append(courses, providers.Course{ID: cl.ID, Name: cl.Name})
		}
	}
	return courses, nil
}

func (c *Client) class(ctx context.Context, id string) error {
	var cl classroom
	found, err := c.getJSON(ctx, "/api/auth/classroom/"+id+"/", &cl)
	if err != nil {
		return err
	}
	if !found || cl.ID != id || cl.Parent != c.facility {
		return errors.New("The class isn't in this Kolibri facility")
	}
	return nil
}

func (c *Client) memberships(ctx context.Context, class, user string) ([]membership, error) {
	path := "/api/auth/membership/?collection=" + class
	if user != "" {
		path += "&user=" + user
	}
	var list []membership
	found, err := c.getJSON(ctx, path, &list)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kolibri membership list not found")
	}
	out := []membership{}
	for _, m := range list {
		if m.Collection == class && kolibriID.MatchString(m.ID) && kolibriID.MatchString(m.User) && (user == "" || m.User == user) {
			out = append(out, m)
		}
	}
	return out, nil
}

func enrollment(class, user, state string) providers.Enrollment {
	return providers.Enrollment{ID: class + ":" + user, StudentID: user, CourseID: class, State: state}
}

// Enrollments lists a class's members as active enrollments. A class is a
// course, and a membership an enrollment with ID "<class>:<user>".
func (c *Client) Enrollments(ctx context.Context, class string) ([]providers.Enrollment, error) {
	if !kolibriID.MatchString(class) {
		return nil, errors.New("Invalid class")
	}
	if err := c.class(ctx, class); err != nil {
		return nil, err
	}
	list, err := c.memberships(ctx, class, "")
	if err != nil {
		return nil, err
	}
	out := []providers.Enrollment{}
	for _, m := range list {
		out = append(out, enrollment(class, m.User, "active"))
	}
	return out, nil
}

// StudentEnrollments lists the resident's memberships in the facility's
// classes as active enrollments, from their membership list and the class
// list instead of every class's members.
func (c *Client) StudentEnrollments(ctx context.Context, user string) ([]providers.Enrollment, error) {
	if !kolibriID.MatchString(user) {
		return nil, errors.New("Invalid resident")
	}
	var list []membership
	found, err := c.getJSON(ctx, "/api/auth/membership/?user="+user, &list)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("Kolibri membership list not found")
	}
	classes, err := c.Classes(ctx)
	if err != nil {
		return nil, err
	}
	out := []providers.Enrollment{}
	seen := map[string]bool{}
	for _, m := range list {
		if m.User == user && kolibriID.MatchString(m.ID) && !seen[m.Collection] && slices.ContainsFunc(classes, func(k providers.Course) bool { return k.ID == m.Collection }) {
			seen[m.Collection] = true
			out = append(out, enrollment(m.Collection, user, "active"))
		}
	}
	return out, nil
}

// Enroll makes the resident a member of the class. Writes are confirmed by
// reading back, so a retried lost response adds no second membership.
func (c *Client) Enroll(ctx context.Context, class, user string) (providers.Enrollment, error) {
	if !kolibriID.MatchString(class) || !kolibriID.MatchString(user) {
		return providers.Enrollment{}, errors.New("Invalid class or resident")
	}
	if err := c.class(ctx, class); err != nil {
		return providers.Enrollment{}, err
	}
	if err := c.residentAccount(ctx, user); err != nil {
		return providers.Enrollment{}, err
	}
	list, err := c.memberships(ctx, class, user)
	if err != nil {
		return providers.Enrollment{}, err
	}
	if len(list) == 0 {
		status, _, err := c.call(ctx, http.MethodPost, "/api/auth/membership/", map[string]string{"user": user, "collection": class})
		if err == nil && status == http.StatusForbidden {
			return providers.Enrollment{}, errForbidden
		}
		if err == nil && !settledByReading(status) {
			return providers.Enrollment{}, errors.New("Kolibri didn't add the resident to the class")
		}
		if list, err = c.memberships(ctx, class, user); err != nil {
			return providers.Enrollment{}, err
		}
		if len(list) == 0 {
			return providers.Enrollment{}, errors.New("Kolibri class membership was not confirmed")
		}
	}
	return enrollment(class, user, "active"), nil
}

// Unenroll removes the resident from the class. Removing their last class
// signs them out first (signOutBeforeLastClass), so a failure leaves the
// membership in place and a retry, which still lists it, signs them out.
func (c *Client) Unenroll(ctx context.Context, class, user string) (providers.Enrollment, error) {
	if err := c.class(ctx, class); err != nil {
		return providers.Enrollment{}, err
	}
	if err := c.residentAccount(ctx, user); err != nil {
		return providers.Enrollment{}, err
	}
	list, err := c.memberships(ctx, class, user)
	if err != nil {
		return providers.Enrollment{}, err
	}
	if err := c.signOutBeforeLastClass(ctx, class, user); err != nil {
		return providers.Enrollment{}, err
	}
	for _, m := range list {
		status, _, err := c.call(ctx, http.MethodDelete, "/api/auth/membership/"+m.ID+"/", nil)
		if err == nil && status == http.StatusForbidden {
			return providers.Enrollment{}, errForbidden
		}
		if err == nil && status != http.StatusNoContent && status != http.StatusNotFound && !settledByReading(status) {
			return providers.Enrollment{}, errors.New("Kolibri didn't remove the resident from the class")
		}
	}
	if list, err = c.memberships(ctx, class, user); err != nil {
		return providers.Enrollment{}, err
	}
	if len(list) != 0 {
		return providers.Enrollment{}, errors.New("Kolibri class removal was not confirmed")
	}
	return enrollment(class, user, "inactive"), nil
}

// signOutBeforeLastClass replaces the password of a resident whose only
// class in the facility is class, which signs them out of Kolibri. A
// launch's password otherwise works until their next launch, and Kolibri's
// content API answers any signed-in learner.
func (c *Client) signOutBeforeLastClass(ctx context.Context, class, user string) error {
	var list []membership
	found, err := c.getJSON(ctx, "/api/auth/membership/?user="+user, &list)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("Kolibri membership list not found")
	}
	classes, err := c.Classes(ctx)
	if err != nil {
		return err
	}
	for _, m := range list {
		if m.User == user && m.Collection != class && slices.ContainsFunc(classes, func(k providers.Course) bool { return k.ID == m.Collection }) {
			return nil
		}
	}
	_, err = c.setPassword(ctx, user)
	return err
}

// SetEnrollmentState suspends by removing the membership and resumes by
// adding it back, since Kolibri has none suspended. Progress belongs to the
// account, so it survives.
func (c *Client) SetEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	class, user := r.CourseID, r.StudentID
	if !kolibriID.MatchString(class) || !kolibriID.MatchString(user) || r.EnrollmentID != class+":"+user {
		return providers.Enrollment{}, errors.New("invalid enrollment state request")
	}
	switch strings.TrimSpace(r.State) {
	case "active":
		return c.Enroll(ctx, class, user)
	case "inactive":
		return c.Unenroll(ctx, class, user)
	}
	return providers.Enrollment{}, errors.New("invalid enrollment state request")
}
