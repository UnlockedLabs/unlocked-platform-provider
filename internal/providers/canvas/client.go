// Package canvas is the Canvas LMS provider: its API client, endpoint
// mappings, validation and pagination, behind the common Connector contract.
// Ported from UnlockEdLMSConnector's Canvas adapter.
package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"unlocked-platform-provider/internal/providers"
)

// Client is server-side only. It neither stores secrets nor establishes
// browser sessions.
type Client struct {
	base    *url.URL
	token   string
	account string
	http    *http.Client
}

type Course = providers.Course

var numeric = regexp.MustCompile(`^[1-9][0-9]*$`)
var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// NewClient checks the connection settings: an HTTPS origin with no path, an
// access key, and a numeric Canvas account ID. Redirects are never followed.
func NewClient(origin, token, account string, transport http.RoundTripper) (*Client, error) {
	c, err := newClient(origin, token, transport)
	if err != nil || !numeric.MatchString(account) {
		return nil, errors.New("Canvas requires an HTTPS origin, access key, and numeric account ID")
	}
	c.account = account
	return c, nil
}

// newClient is NewClient without an account, for calls made before the
// account is known.
func newClient(origin, token string, transport http.RoundTripper) (*Client, error) {
	u, e := url.Parse(origin)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(token) == "" {
		return nil, errors.New("Canvas requires an HTTPS origin and access key")
	}
	u.Path = ""
	return &Client{base: u, token: token, http: &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// requestJSON sends one request to the Canvas API and returns the body (at
// most 1 MiB) and status.
func (c *Client) requestJSON(ctx context.Context, method, path string, values url.Values) ([]byte, int, error) {
	var body io.Reader
	if values != nil {
		body = strings.NewReader(values.Encode())
	}
	req, e := http.NewRequestWithContext(ctx, method, c.base.String()+path, body)
	if e != nil {
		return nil, 0, e
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, e := c.http.Do(req)
	if e != nil {
		return nil, 0, errors.New("Canvas operation outcome is unknown; retry will reconcile it")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, e := io.ReadAll(io.LimitReader(resp.Body, 1024*1024+1))
	if e != nil || len(raw) > 1024*1024 {
		return nil, resp.StatusCode, errors.New("Canvas response could not be verified")
	}
	return raw, resp.StatusCode, nil
}

// statusError is a Canvas response other than 200.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("Canvas returned HTTP %d", int(e)) }

// getPages GETs path and every following page Canvas links to, on the same
// origin only, handing each page's body to each. Any failure stops with no
// partial results kept by the caller.
func (c *Client) getPages(ctx context.Context, path string, each func([]byte) error) error {
	target := c.base.String() + path
	seen := map[string]bool{}
	for page := 0; page < 100; page++ {
		u, e := url.Parse(target)
		if e != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host || u.User != nil || u.Fragment != "" {
			return errors.New("unsafe Canvas pagination URL")
		}
		if seen[target] {
			return errors.New("Canvas pagination cycle")
		}
		seen[target] = true
		req, e := http.NewRequestWithContext(ctx, "GET", target, nil)
		if e != nil {
			return errors.New("invalid Canvas request")
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		resp, e := c.http.Do(req)
		if e != nil {
			return errors.New("Canvas connection failed")
		}
		raw, e := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024+1))
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			return statusError(resp.StatusCode)
		}
		if e != nil || len(raw) > 8*1024*1024 {
			return errors.New("Canvas response exceeded limit or could not be read")
		}
		if e := each(raw); e != nil {
			return e
		}
		match := nextLink.FindStringSubmatch(resp.Header.Get("Link"))
		if len(match) == 0 {
			return nil
		}
		next, e := url.Parse(match[1])
		if e != nil {
			return errors.New("invalid Canvas pagination link")
		}
		target = u.ResolveReference(next).String()
	}
	return errors.New("Canvas pagination exceeded limit; no partial results returned")
}

// PublishedCourses lists the account's published ("available") courses,
// following Canvas pagination on the same origin only. Any failure returns no
// partial results.
func (c *Client) PublishedCourses(ctx context.Context) ([]Course, error) {
	out := []Course{}
	err := c.getPages(ctx, "/api/v1/accounts/"+c.account+"/courses?per_page=100", func(raw []byte) error {
		var batch []struct {
			ID    json.Number `json:"id"`
			Name  string      `json:"name"`
			State string      `json:"workflow_state"`
		}
		if json.Unmarshal(raw, &batch) != nil || batch == nil {
			return errors.New("invalid Canvas course collection")
		}
		for _, row := range batch {
			if row.State != "available" {
				continue
			}
			if !numeric.MatchString(row.ID.String()) || strings.TrimSpace(row.Name) == "" {
				return errors.New("invalid Canvas course record")
			}
			out = append(out, Course{ID: row.ID.String(), Name: row.Name})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
