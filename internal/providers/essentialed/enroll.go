package essentialed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

// Students get products in two ways. Their first SAML sign-in from UnlockEd
// creates their account and adds the product they launched (Essential
// Education's just-in-time provisioning, which adds without removing). After
// that, products are changed through the API: POST users/{id} with "products"
// replaces the student's whole product list and can't be empty, so a product
// is added or removed by reading the student's current list first, and the
// last product is removed by deactivating the account instead.

// errStudentNotFound is a 404 from a student endpoint: the ID is invalid, or
// the token can't see the student.
var errStudentNotFound = errors.New("Essential Education student not found")

// userDetails is GET users/{id}/details.
type userDetails struct {
	ID       json.Number     `json:"id"`
	Products []string        `json:"products"`
	Active   json.RawMessage `json:"active"`
	active   bool
}

// details reads one student's products and active flag.
func (c *Client) details(ctx context.Context, student string) (userDetails, error) {
	if !positiveID.MatchString(student) {
		return userDetails{}, errors.New("invalid Essential Education student ID")
	}
	status, raw, err := c.get(ctx, "/users/"+student+"/details", nil)
	if err != nil {
		return userDetails{}, err
	}
	if status == http.StatusNotFound {
		return userDetails{}, errStudentNotFound
	}
	if status != http.StatusOK {
		return userDetails{}, errors.New("Essential Education student details response failed")
	}
	// Like seat-usage, the documentation doesn't say whether the record is
	// enveloped; both shapes are accepted.
	var d userDetails
	var envelope struct {
		Records []userDetails `json:"records"`
	}
	if json.Unmarshal(raw, &envelope) == nil && len(envelope.Records) == 1 {
		d = envelope.Records[0]
	} else if json.Unmarshal(raw, &d) != nil {
		return userDetails{}, errors.New("invalid Essential Education student details")
	}
	if d.ID.String() != student || d.Products == nil {
		return userDetails{}, errors.New("invalid Essential Education student details")
	}
	if d.active, err = activeFlag(d.Active); err != nil {
		return userDetails{}, err
	}
	return d, nil
}

// post sends one JSON POST, as the API requires, and returns the status.
// Errors never carry the token or the upstream body.
func (c *Client) post(ctx context.Context, path string, body any) (int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, errors.New("invalid Essential Education request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(payload))
	if err != nil {
		return 0, errors.New("invalid Essential Education request")
	}
	req.Header.Set("X-API-Token", c.token)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, errors.New("Essential Education connection failed")
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, nil
}

// FindStudent finds the student account with email, the address UnlockEd
// signs the student in with. found is false when there's none yet.
func (c *Client) FindStudent(ctx context.Context, email string) (providers.User, bool, error) {
	list, err := c.accountsWhere(ctx, url.Values{"email": {email}, "roles[]": {"STUDENT"}})
	if err != nil {
		return providers.User{}, false, err
	}
	// The filter is the documented one; matching again here keeps a filter
	// the API ignores from returning someone else.
	var match []account
	for _, a := range list {
		if strings.EqualFold(a.Email, email) || strings.EqualFold(a.Username, email) {
			match = append(match, a)
		}
	}
	switch len(match) {
	case 0:
		return providers.User{}, false, nil
	case 1:
		a := match[0]
		active, _ := activeFlag(a.Active)
		return providers.User{ID: a.ID.String(), Username: email, FirstName: a.First, LastName: a.Last, Active: active}, true, nil
	}
	return providers.User{}, false, errors.New("more than one Essential Education student has this sign-in address")
}

func enrollmentID(student, product string) string { return product + ":" + student }

// StudentEnrollments lists one student's products. State follows the
// account's active flag.
func (c *Client) StudentEnrollments(ctx context.Context, student string) ([]providers.Enrollment, error) {
	d, err := c.details(ctx, student)
	if err != nil {
		return nil, err
	}
	state := "active"
	if !d.active {
		state = "inactive"
	}
	result := []providers.Enrollment{}
	for _, p := range d.Products {
		if productID.MatchString(p) {
			result = append(result, providers.Enrollment{ID: enrollmentID(student, p), StudentID: student, CourseID: p, State: state})
		}
	}
	return result, nil
}

// SetProduct gives the student product (state "active") or takes it away
// ("inactive"), then reads the student back and returns what Essential
// Education reports. Giving a product to a deactivated account reactivates
// it with that product alone: its remaining list is what an earlier removal
// left behind when it couldn't send an empty list.
func (c *Client) SetProduct(ctx context.Context, student, product, state string) (providers.Enrollment, error) {
	if !productID.MatchString(product) || (state != "active" && state != "inactive") {
		return providers.Enrollment{}, errors.New("invalid Essential Education product change")
	}
	d, err := c.details(ctx, student)
	if err != nil {
		return providers.Enrollment{}, err
	}
	has := false
	var others []string
	for _, p := range d.Products {
		if p == product {
			has = true
		} else {
			others = append(others, p)
		}
	}
	var change map[string]any
	switch {
	case state == "active" && !d.active:
		change = map[string]any{"active": true, "products": []string{product}}
	case state == "active" && !has:
		change = map[string]any{"products": append(others, product)}
	case state == "inactive" && d.active && has && len(others) > 0:
		change = map[string]any{"products": others}
	case state == "inactive" && d.active && has:
		change = map[string]any{"active": false}
	}
	if change != nil {
		status, err := c.post(ctx, "/users/"+student, change)
		if err != nil {
			return providers.Enrollment{}, err
		}
		if status == http.StatusNotFound {
			return providers.Enrollment{}, errStudentNotFound
		}
		if status != http.StatusOK {
			return providers.Enrollment{}, errors.New("Essential Education product change failed")
		}
	}
	return c.productState(ctx, student, product)
}

// productState reads whether the student has product: "active" when it's
// assigned to an active account, else "inactive".
func (c *Client) productState(ctx context.Context, student, product string) (providers.Enrollment, error) {
	list, err := c.StudentEnrollments(ctx, student)
	if err != nil {
		return providers.Enrollment{}, err
	}
	result := providers.Enrollment{ID: enrollmentID(student, product), StudentID: student, CourseID: product, State: "inactive"}
	for _, e := range list {
		if e.CourseID == product {
			result.State = e.State
		}
	}
	return result, nil
}
