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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type Client struct {
	base    *url.URL
	token   string
	account string
	http    *http.Client

	rootMu sync.Mutex
	root   string
	chain  []string
}

type Course = providers.Course

var numeric = regexp.MustCompile(`^[1-9][0-9]*$`)
var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// NewClient requires an HTTPS origin with no path, an access key and a
// numeric account ID. The client never follows redirects.
func NewClient(origin, token, account string, transport http.RoundTripper) (*Client, error) {
	c, err := newClient(origin, token, transport)
	if err != nil || !numeric.MatchString(account) {
		return nil, errors.New("Canvas requires an HTTPS origin, access key, and numeric account ID")
	}
	c.account = account
	return c, nil
}

// rootAccount returns the configured account's root account, which is the
// configured account itself unless it's a sub-account. Canvas keeps every
// login and sign-in provider on the root account, even for a user made in a
// sub-account. It's read once per client.
func (c *Client) rootAccount(ctx context.Context) (string, error) {
	c.rootMu.Lock()
	defer c.rootMu.Unlock()
	if c.root != "" {
		return c.root, nil
	}
	raw, code, err := c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account, nil)
	if err != nil {
		return "", err
	}
	var account struct {
		ID   json.Number `json:"id"`
		Root json.Number `json:"root_account_id"`
	}
	if code != 200 || json.Unmarshal(raw, &account) != nil || account.ID.String() != c.account {
		return "", errors.New("Canvas's account couldn't be read. Check the account ID and API authorization.")
	}
	root := account.Root.String()
	if root == "" {
		root = c.account
	}
	if !numeric.MatchString(root) {
		return "", errors.New("Canvas returned an invalid root account")
	}
	c.root = root
	return root, nil
}

// accountChain returns the configured account and every account above it,
// up to the root account, for checks Canvas answers per account, such as
// who its admins are.
func (c *Client) accountChain(ctx context.Context) ([]string, error) {
	root, err := c.rootAccount(ctx)
	if err != nil {
		return nil, err
	}
	c.rootMu.Lock()
	defer c.rootMu.Unlock()
	if c.chain != nil {
		return c.chain, nil
	}
	chain := []string{c.account}
	for id := c.account; id != root; {
		if len(chain) > 20 {
			return nil, errors.New("Canvas returned too many parent accounts")
		}
		raw, code, err := c.requestJSON(ctx, "GET", "/api/v1/accounts/"+id, nil)
		if err != nil {
			return nil, err
		}
		var account struct {
			ID     json.Number `json:"id"`
			Parent json.Number `json:"parent_account_id"`
		}
		if code != 200 || json.Unmarshal(raw, &account) != nil || account.ID.String() != id {
			return nil, errors.New("Canvas's parent accounts couldn't be read. Check the API authorization.")
		}
		id = account.Parent.String()
		if id == "" {
			id = root
		}
		if !numeric.MatchString(id) || slices.Contains(chain, id) {
			return nil, errors.New("Canvas returned an invalid parent account")
		}
		chain = append(chain, id)
	}
	c.chain = chain
	return chain, nil
}

func newClient(origin, token string, transport http.RoundTripper) (*Client, error) {
	u, e := url.Parse(origin)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(token) == "" {
		return nil, errors.New("Canvas requires an HTTPS origin and access key")
	}
	u.Path = ""
	return &Client{base: u, token: token, http: &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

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

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("Canvas returned HTTP %d", int(e)) }

// getPages GETs path and every next page Canvas links to, following links on
// the same origin only so a forged Link header can't redirect the token.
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
