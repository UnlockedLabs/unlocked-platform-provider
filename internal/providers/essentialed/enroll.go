package essentialed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

var errStudentNotFound = errors.New("Essential Education student not found")

type userDetails struct {
	ID       json.Number     `json:"id"`
	Products []string        `json:"products"`
	Active   json.RawMessage `json:"active"`
	active   bool
}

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
	// The documentation doesn't say whether the record is enveloped.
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

// post sends one JSON POST and returns the status and, for a refusal, the
// API's error codes ("code" or "code on field"). Nothing else from the
// response is kept.
func (c *Client) post(ctx context.Context, path string, body any) (int, string, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, "", errors.New("invalid Essential Education request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(payload))
	if err != nil {
		return 0, "", errors.New("invalid Essential Education request")
	}
	req.Header.Set("X-API-Token", c.token)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", errors.New("Essential Education connection failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, "", nil
	}
	return resp.StatusCode, errorCodes(raw), nil
}

var apiCode = regexp.MustCompile(`^[A-Z][A-Z_]{0,63}$`)

var apiField = regexp.MustCompile(`^[a-z][a-z_\[\]0-9]{0,63}$`)

// errorCodes keeps only well-formed codes and field names from the API's
// error array; the values it echoes back may hold student data.
func errorCodes(raw []byte) string {
	var list []struct {
		Code    string `json:"code"`
		Context string `json:"context"`
	}
	if json.Unmarshal(raw, &list) != nil {
		var envelope struct {
			Errors []struct {
				Code    string `json:"code"`
				Context string `json:"context"`
			} `json:"errors"`
		}
		if json.Unmarshal(raw, &envelope) != nil {
			return ""
		}
		list = envelope.Errors
	}
	out := []string{}
	for _, e := range list {
		if !apiCode.MatchString(e.Code) || len(out) == 8 {
			continue
		}
		if apiField.MatchString(e.Context) {
			out = append(out, e.Code+" on "+e.Context)
		} else {
			out = append(out, e.Code)
		}
	}
	return strings.Join(out, ", ")
}

// FindStudent finds the student account with email, the address UnlockEd
// signs the student in with.
func (c *Client) FindStudent(ctx context.Context, email string) (providers.User, bool, error) {
	list, err := c.accountsWhere(ctx, url.Values{"email": {email}, "roles[]": {"STUDENT"}})
	if err != nil {
		return providers.User{}, false, err
	}
	// Matching again keeps a filter the API ignores from returning someone
	// else.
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

// SetProduct gives the student product or takes it away. POST users/{id}
// replaces the whole product list and can't send an empty one, so the list is
// read first, and the last product is removed by deactivating the account.
// Giving a product to a deactivated account reactivates it with that product
// alone, not what the deactivation left behind. The API refuses (422) a list
// that leaves in a product only a sign-in can add, so that product's
// presence stops any other being taken away on its own.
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
		status, codes, err := c.post(ctx, "/users/"+student, change)
		if err != nil {
			return providers.Enrollment{}, err
		}
		if status == http.StatusNotFound {
			return providers.Enrollment{}, errStudentNotFound
		}
		if state == "active" && status == http.StatusUnprocessableEntity && strings.Contains(codes, "on products") {
			return c.grantAtSignIn(ctx, student, product, d)
		}
		if _, listed := change["products"]; listed && state == "inactive" && status == http.StatusUnprocessableEntity {
			return providers.Enrollment{}, providers.ErrPlatformRefusedWithdrawal
		}
		if status != http.StatusOK {
			reason := "Essential Education product change failed: HTTP " + strconv.Itoa(status)
			if codes != "" {
				reason += " (" + codes + ")"
			}
			return providers.Enrollment{}, errors.New(reason)
		}
	}
	return c.productState(ctx, student, product)
}

// grantAtSignIn handles a product the API refuses to assign but a SAML
// sign-in can add (practice products, seen December 3, 2026: 422
// INVALID_VALUE on products). An active account waits for the next sign-in.
// A deactivated one is reactivated only when product is all its list holds;
// otherwise it would get back products the student no longer has.
func (c *Client) grantAtSignIn(ctx context.Context, student, product string, d userDetails) (providers.Enrollment, error) {
	if d.active {
		return providers.Enrollment{}, providers.ErrGrantedAtSignIn
	}
	if len(d.Products) == 0 || slices.ContainsFunc(d.Products, func(p string) bool { return p != product }) {
		return providers.Enrollment{}, errors.New("Essential Education adds this product only at sign-in, and the student's account is inactive with other products; ask Essential Education to assign it")
	}
	status, _, err := c.post(ctx, "/users/"+student, map[string]any{"active": true})
	if err != nil {
		return providers.Enrollment{}, err
	}
	if status != http.StatusOK {
		return providers.Enrollment{}, errors.New("Essential Education account reactivation failed: HTTP " + strconv.Itoa(status))
	}
	return c.productState(ctx, student, product)
}

// Deactivate switches the student's account off without sending a product
// list, which the API refuses when it holds a product only a sign-in can add.
func (c *Client) Deactivate(ctx context.Context, student string) (bool, error) {
	if !positiveID.MatchString(student) {
		return false, errors.New("invalid Essential Education student")
	}
	d, err := c.details(ctx, student)
	if err != nil {
		return false, err
	}
	if d.active {
		status, codes, err := c.post(ctx, "/users/"+student, map[string]any{"active": false})
		if err != nil {
			return false, err
		}
		if status == http.StatusNotFound {
			return false, errStudentNotFound
		}
		if status != http.StatusOK {
			reason := "Essential Education account deactivation failed: HTTP " + strconv.Itoa(status)
			if codes != "" {
				reason += " (" + codes + ")"
			}
			return false, errors.New(reason)
		}
		if d, err = c.details(ctx, student); err != nil {
			return false, err
		}
	}
	return !d.active, nil
}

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
