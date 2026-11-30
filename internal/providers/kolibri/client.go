// Package kolibri is the Kolibri provider: its API client, authentication,
// endpoint mappings, validation and pagination, behind the common Connector
// contract.
//
// Unlocked Labs runs Kolibri itself, one per deployment, built from this
// repository's kolibri/ directory, behind TLS. The service signs in to Kolibri's API with
// a Kolibri account that administers the facility and has device permissions
// (Credentials, stored encrypted on the platform). Kolibri's API uses Django
// session cookies and CSRF tokens, so every operation starts by signing in.
//
// Residents sign in to Kolibri through UnlockEd's sign-on and the
// kolibri_unlocked_signin add-on, which matches the resident's permanent
// sign-in ID to the account whose Identifier is "unlocked:<id>". This
// connector creates those accounts; the add-on never does.
//
// Written against Kolibri 0.19.5's API (kolibri/core/auth/api.py and
// kolibri/core/device/api.py) and verified against a local Kolibri 0.19.5.
package kolibri

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// pageSize is the page size requested from paginated lists.
	pageSize = 100
	// maxPages bounds a paging loop: 50,000 accounts at pageSize.
	maxPages = 500
	// maxBody bounds one response.
	maxBody = 8 * 1024 * 1024
)

// kolibriID is the form of every Kolibri object ID: 32 hex digits.
var kolibriID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Client is server-side only. It keeps Kolibri's session cookies in memory
// and nothing else; the password is never logged or returned in errors.
type Client struct {
	base     string
	username string
	password string
	facility string
	http     *http.Client
	signedIn bool
}

// NewClient checks the connection settings: Kolibri's HTTPS address with no
// path (the password goes with every sign-in, so Kolibri sits behind TLS like
// every platform), the service's Kolibri account, and the facility's ID.
// Redirects are never followed.
func NewClient(site, username, password, facility string, transport http.RoundTripper) (*Client, error) {
	u, err := url.Parse(site)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" ||
		strings.TrimSpace(username) == "" || password == "" || strings.ContainsAny(username+password, "\r\n") {
		return nil, errors.New("Kolibri requires its HTTPS address and the service's Kolibri username and password")
	}
	if !kolibriID.MatchString(facility) {
		return nil, errors.New("Choose the Kolibri facility this platform uses")
	}
	jar, _ := cookiejar.New(nil)
	return &Client{
		base:     u.Scheme + "://" + u.Host,
		username: username,
		password: password,
		facility: facility,
		http: &http.Client{Transport: transport, Jar: jar, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

// errNotAuthorized means Kolibri refused the service's account.
var errNotAuthorized = errors.New("Kolibri refused the service's username or password for this facility")

// errForbidden means the service's account isn't allowed to do something.
var errForbidden = errors.New("The service's Kolibri account isn't allowed to do this. It must administer the facility and have device permissions.")

// session is what Kolibri reports about the signed-in account.
type session struct {
	UserID           string   `json:"user_id"`
	Kind             []string `json:"kind"`
	CanManageContent bool     `json:"can_manage_content"`
	FacilityID       string   `json:"facility_id"`
}

func (s session) has(kind string) bool {
	for _, k := range s.Kind {
		if k == kind {
			return true
		}
	}
	return false
}

// signIn signs the service's account in to the facility and returns the
// session. Kolibri sets its CSRF cookie on any session request, so a GET
// comes first.
func (c *Client) signIn(ctx context.Context) (session, error) {
	if _, _, err := c.raw(ctx, http.MethodGet, "/api/auth/session/", nil); err != nil {
		return session{}, err
	}
	status, raw, err := c.raw(ctx, http.MethodPost, "/api/auth/session/", map[string]string{"username": c.username, "password": c.password, "facility": c.facility})
	if err != nil {
		return session{}, err
	}
	if status == http.StatusUnauthorized || status == http.StatusBadRequest || status == http.StatusForbidden {
		return session{}, errNotAuthorized
	}
	if status != http.StatusOK {
		return session{}, errors.New("Kolibri sign-in failed")
	}
	var s session
	if json.Unmarshal(raw, &s) != nil || !kolibriID.MatchString(s.UserID) {
		return session{}, errors.New("invalid Kolibri session")
	}
	if s.FacilityID != c.facility {
		return session{}, errNotAuthorized
	}
	c.signedIn = true
	return s, nil
}

// call signs in if needed, then makes one API request.
func (c *Client) call(ctx context.Context, method, path string, body any) (int, []byte, error) {
	if !c.signedIn {
		if _, err := c.signIn(ctx); err != nil {
			return 0, nil, err
		}
	}
	return c.raw(ctx, method, path, body)
}

// raw makes one request. Unsafe methods carry the CSRF token and the Referer
// Django requires over HTTPS.
func (c *Client) raw(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, errors.New("invalid Kolibri request")
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return 0, nil, errors.New("invalid Kolibri request")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-CSRFToken", c.csrfToken())
		req.Header.Set("Referer", c.base+"/")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, errors.New("Kolibri connection failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return 0, nil, errors.New("Kolibri response failed")
	}
	return resp.StatusCode, raw, nil
}

func (c *Client) csrfToken() string {
	u, _ := url.Parse(c.base + "/")
	for _, ck := range c.http.Jar.Cookies(u) {
		if ck.Name == "kolibri_csrftoken" {
			return ck.Value
		}
	}
	return ""
}

// settledByReading reports whether a write's status leaves the outcome to be
// read back: success, a 400 from a concurrent identical write, or a server
// error after which the write may or may not have happened.
func settledByReading(status int) bool {
	return status == http.StatusOK || status == http.StatusCreated || status == http.StatusBadRequest || status >= 500
}

// getJSON GETs path into v. 404 is reported as found=false.
func (c *Client) getJSON(ctx context.Context, path string, v any) (bool, error) {
	status, raw, err := c.call(ctx, http.MethodGet, path, nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusNotFound:
		return false, nil
	case status == http.StatusForbidden:
		return false, errForbidden
	case status != http.StatusOK:
		return false, errors.New("Kolibri request failed")
	}
	if json.Unmarshal(raw, v) != nil {
		return false, errors.New("invalid Kolibri response")
	}
	return true, nil
}

// pages GETs every page of a paginated list into each.
func pages[T any](ctx context.Context, c *Client, path string, each func(T)) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; page <= maxPages; page++ {
		var body struct {
			Results []T `json:"results"`
			Count   int `json:"count"`
		}
		found, err := c.getJSON(ctx, path+sep+"page_size="+strconv.Itoa(pageSize)+"&page="+strconv.Itoa(page), &body)
		if err != nil {
			return err
		}
		if !found {
			// Kolibri answers 404 for a page past the end; page 1 always
			// exists.
			if page == 1 {
				return errors.New("Kolibri list not found")
			}
			return nil
		}
		for _, r := range body.Results {
			each(r)
		}
		if page*pageSize >= body.Count || len(body.Results) == 0 {
			return nil
		}
	}
	return errors.New("Kolibri list is too long")
}
