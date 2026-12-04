// Package essentialed is the Essential Education provider, ported from
// UnlockEdLMSConnector. Its curriculum is the product (GED Academy, ...),
// licensed per school, so an UnlockEd course is a product and a student is in
// it when the product is assigned to their account. A school is the
// facility's org unit. The base URL includes the API's version prefix
// (https://api.essentialed.com/v20181129).
package essentialed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const (
	pageSize = 100
	maxPages = 500
	maxBody  = 8 * 1024 * 1024
	// Without a User-Agent the API answers with an HTML page.
	userAgent = "unlocked-platform-provider"
)

type Client struct {
	base  string
	token string
	http  *http.Client
}

// NewClient requires an HTTPS base URL with its version prefix and an API
// token. The client never follows redirects.
func NewClient(base, token string, transport http.RoundTripper) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" || strings.Contains(u.Path, "..") || strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("Essential Education requires an HTTPS API base URL and API token")
	}
	return &Client{
		base:  strings.TrimRight(u.String(), "/"),
		token: token,
		http: &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

var positiveID = regexp.MustCompile(`^[1-9][0-9]*$`)

// get sends one GET. Its errors never carry the token or the upstream body.
func (c *Client) get(ctx context.Context, path string, query url.Values) (int, []byte, error) {
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, errors.New("invalid Essential Education request")
	}
	req.Header.Set("X-API-Token", c.token)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, errors.New("Essential Education connection failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return 0, nil, errors.New("Essential Education response failed")
	}
	return resp.StatusCode, raw, nil
}

// records reads every page of a collection, returning all records or an
// error, never a partial collection.
func (c *Client) records(ctx context.Context, path string, query url.Values) ([]json.RawMessage, error) {
	result := []json.RawMessage{}
	offset := 0
	for page := 0; page < maxPages; page++ {
		query.Set("limit", strconv.Itoa(pageSize))
		query.Set("start", strconv.Itoa(offset))
		status, raw, err := c.get(ctx, path, query)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, errors.New("Essential Education collection response failed")
		}
		var envelope struct {
			Records []json.RawMessage `json:"records"`
			AtEnd   json.RawMessage   `json:"at_end"`
		}
		if json.Unmarshal(raw, &envelope) != nil || envelope.Records == nil || len(envelope.Records) > pageSize {
			return nil, errors.New("invalid Essential Education collection")
		}
		atEnd, err := activeFlag(envelope.AtEnd)
		if err != nil {
			return nil, errors.New("invalid Essential Education collection")
		}
		result = append(result, envelope.Records...)
		offset += len(envelope.Records)
		if atEnd {
			return result, nil
		}
		if len(envelope.Records) == 0 {
			return nil, errors.New("Essential Education pagination ended without completion")
		}
	}
	return nil, errors.New("Essential Education pagination exceeded limit; no partial results returned")
}

// activeFlag reads the API's booleans, which are true/false or 1/0.
func activeFlag(raw json.RawMessage) (bool, error) {
	switch strings.TrimSpace(string(raw)) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	}
	return false, errors.New("unverified Essential Education boolean")
}

// account is a record from the user listing. The live API names the email
// field email_address, not the documented "email" (confirmed against the live
// API on November 22, 2026).
type account struct {
	ID       json.Number     `json:"id"`
	Username string          `json:"username"`
	Email    string          `json:"email_address"`
	First    string          `json:"first_name"`
	Last     string          `json:"last_name"`
	Role     string          `json:"role"`
	Active   json.RawMessage `json:"active"`
	School   *struct {
		ID json.Number `json:"id"`
	} `json:"school"`
}

func (a account) schoolID() string {
	if a.School == nil || !positiveID.MatchString(a.School.ID.String()) {
		return ""
	}
	return a.School.ID.String()
}

func (c *Client) accounts(ctx context.Context, roles ...string) ([]account, error) {
	return c.accountsWhere(ctx, url.Values{"roles[]": roles})
}

func (c *Client) accountsWhere(ctx context.Context, query url.Values) ([]account, error) {
	raw, err := c.records(ctx, "/users", query)
	if err != nil {
		return nil, err
	}
	result := []account{}
	seen := map[string]bool{}
	for _, record := range raw {
		var a account
		if json.Unmarshal(record, &a) != nil || !positiveID.MatchString(a.ID.String()) || seen[a.ID.String()] {
			return nil, errors.New("invalid or repeated Essential Education user")
		}
		if _, err := activeFlag(a.Active); err != nil {
			return nil, err
		}
		seen[a.ID.String()] = true
		result = append(result, a)
	}
	return result, nil
}

func (c *Client) Users(ctx context.Context) ([]providers.User, error) {
	list, err := c.accounts(ctx, "STUDENT")
	if err != nil {
		return nil, err
	}
	result := []providers.User{}
	for _, a := range list {
		active, _ := activeFlag(a.Active)
		username := a.Username
		if username == "" {
			username = a.Email
		}
		result = append(result, providers.User{ID: a.ID.String(), Username: username, FirstName: a.First, LastName: a.Last, Active: active})
	}
	return result, nil
}

// CheckSetup reads schools, their products and students. It changes nothing
// in Essential Education.
func (c *Client) CheckSetup(ctx context.Context) []providers.SetupCheck {
	checks := []providers.SetupCheck{}
	schools, err := c.Schools(ctx)
	switch {
	case err != nil:
		checks = append(checks,
			providers.SetupCheck{ID: "schools", Label: "Essential Education schools", Status: "fail", Message: "Schools could not be read from the district's users and classes. Check the API base URL, API token, TLS trust and token access."},
			providers.SetupCheck{ID: "courses", Label: "Essential Education products", Status: "not_tested", Message: "Products are read per school; no school could be read."})
	case len(schools) == 0:
		checks = append(checks,
			providers.SetupCheck{ID: "schools", Label: "Essential Education schools", Status: "pass", Message: "The API answered, but no school has users or classes yet. Enter a school ID from Essential Education for each facility."},
			providers.SetupCheck{ID: "courses", Label: "Essential Education products", Status: "not_tested", Message: "Products are read per school; enter a school ID for a facility first."})
	default:
		checks = append(checks, providers.SetupCheck{ID: "schools", Label: "Essential Education schools", Status: "pass", Message: "Found " + strconv.Itoa(len(schools)) + " school(s) in the district's users and classes."})
		if _, err := c.SchoolProducts(ctx, schools[0].ID); err != nil {
			checks = append(checks, providers.SetupCheck{ID: "courses", Label: "Essential Education products", Status: "fail", Message: "The products licensed to school " + schools[0].ID + " could not be read. Check token access."})
		} else {
			checks = append(checks, providers.SetupCheck{ID: "courses", Label: "Essential Education products", Status: "pass", Message: "The products licensed to school " + schools[0].ID + " were read. An empty list is allowed."})
		}
	}
	if _, err := c.Users(ctx); err != nil {
		checks = append(checks, providers.SetupCheck{ID: "users", Label: "Essential Education student access", Status: "fail", Message: "Student retrieval failed. Check token scope and API configuration."})
	} else {
		checks = append(checks, providers.SetupCheck{ID: "users", Label: "Essential Education student access", Status: "pass", Message: "The API returned a complete student collection. No identity links were changed."})
	}
	return append(checks,
		providers.SetupCheck{ID: "write_operations", Label: "Student creation and enrollment", Status: "not_tested", Message: "A student's account is created, and the product they open added, the first time they sign in from UnlockEd. Removing and restoring products changes their Essential Education account. This check changed nothing."})
}
