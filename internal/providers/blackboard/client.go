// Package blackboard is the Blackboard Learn provider: its REST API client,
// authentication, endpoint mappings, validation and pagination, behind the
// common Connector contract.
//
// Learn authenticates an application registered on Anthology's developer
// portal, which issues an application ID, key and secret. Each state's Learn
// site is its own platform, with the key and secret stored encrypted on that
// platform (Credentials); nothing is shared between states. The site's Learn
// administrator authorizes the application's ID under REST API Integrations
// and chooses the Learn user it acts as; that user's role decides what the
// application may do. The service then gets tokens from the site with the
// OAuth 2.0 client credentials grant. Tokens expire (about an hour) and there is no refresh
// token: a new one is requested.
//
// Collections return {"results": [...], "paging": {"nextPage": "..."}}, where
// nextPage is a path on the same site.
//
// Written from Anthology's published REST API documentation; not yet verified
// against a Learn site, so the adapter isn't registered.
package blackboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apiPrefix = "/learn/api/public/"
	tokenPath = apiPrefix + "v1/oauth2/token"
	// pageSize is the page size requested; Learn's default is 100.
	pageSize = 100
	// maxPages bounds the paging loop; an absent nextPage is what normally
	// stops it.
	maxPages = 500
	// maxBody bounds one response.
	maxBody = 8 * 1024 * 1024
	// tokenMargin renews a token this long before it expires.
	tokenMargin = time.Minute
)

// Client is server-side only. It keeps the current access token in memory and
// nothing else; the key and secret are never logged or returned in errors.
type Client struct {
	base   string
	key    string
	secret string
	http   *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	now     func() time.Time
}

// NewClient checks the connection settings: the school's Learn site as an
// HTTPS origin with no path, and the application key and secret. Redirects
// are never followed.
func NewClient(site, key, secret string, transport http.RoundTripper) (*Client, error) {
	u, err := url.Parse(site)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" ||
		strings.TrimSpace(key) == "" || strings.TrimSpace(secret) == "" || strings.ContainsAny(key+secret, "\r\n") {
		return nil, errors.New("Blackboard Learn requires the site's HTTPS address and the application key and secret")
	}
	return &Client{
		base:   "https://" + u.Host,
		key:    key,
		secret: secret,
		now:    time.Now,
		http: &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

// errNotAuthorized means the site refused the application: it isn't
// authorized under REST API Integrations, or the key and secret are wrong.
var errNotAuthorized = errors.New("Blackboard Learn refused the application's credentials")

// accessToken returns a current token, requesting a new one when needed.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Add(tokenMargin).Before(c.expires) {
		return c.token, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+tokenPath, strings.NewReader(url.Values{"grant_type": {"client_credentials"}}.Encode()))
	if err != nil {
		return "", errors.New("invalid Blackboard Learn request")
	}
	req.SetBasicAuth(c.key, c.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", errors.New("Blackboard Learn connection failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", errors.New("Blackboard Learn token response failed")
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden {
		return "", errNotAuthorized
	}
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("Blackboard Learn token request failed")
	}
	var body struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if json.Unmarshal(raw, &body) != nil || body.AccessToken == "" || strings.ContainsAny(body.AccessToken, "\r\n") || !strings.EqualFold(body.TokenType, "bearer") || body.ExpiresIn <= 0 {
		return "", errors.New("invalid Blackboard Learn token response")
	}
	c.token = body.AccessToken
	c.expires = c.now().Add(time.Duration(body.ExpiresIn) * time.Second)
	return c.token, nil
}

// forgetToken drops a token the site no longer accepts.
func (c *Client) forgetToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token = ""
	}
}

// get sends one GET to a path under the public API and returns the status
// and body.
func (c *Client) get(ctx context.Context, pathAndQuery string) (int, []byte, error) {
	return c.send(ctx, http.MethodGet, pathAndQuery, nil)
}

// send sends one request to a path under the public API, with body as JSON
// when it isn't nil, and returns the status and response body. A token the
// site rejects is renewed once. Errors never carry credentials or the
// upstream body.
func (c *Client) send(ctx context.Context, method, pathAndQuery string, body any) (int, []byte, error) {
	if !strings.HasPrefix(pathAndQuery, apiPrefix) || strings.Contains(pathAndQuery, "..") {
		return 0, nil, errors.New("invalid Blackboard Learn path")
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, errors.New("invalid Blackboard Learn request")
		}
	}
	for attempt := 0; ; attempt++ {
		token, err := c.accessToken(ctx)
		if err != nil {
			return 0, nil, err
		}
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+pathAndQuery, reader)
		if err != nil {
			return 0, nil, errors.New("invalid Blackboard Learn request")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return 0, nil, errors.New("Blackboard Learn connection failed")
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		_ = resp.Body.Close()
		if err != nil || len(raw) > maxBody {
			return 0, nil, errors.New("Blackboard Learn response failed")
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.forgetToken(token)
			continue
		}
		return resp.StatusCode, raw, nil
	}
}

// errForbidden is a 403: the integration user's role doesn't allow the read.
var errForbidden = errors.New("Blackboard Learn denied the integration user access")

// results reads every page of a collection. It returns all records or an
// error, never a partial collection. nextPage must stay on the same
// collection path.
func (c *Client) results(ctx context.Context, path string, query url.Values) ([]json.RawMessage, error) {
	query.Set("limit", strconv.Itoa(pageSize))
	next := path + "?" + query.Encode()
	all := []json.RawMessage{}
	for page := 0; page < maxPages; page++ {
		status, raw, err := c.get(ctx, next)
		if err != nil {
			return nil, err
		}
		if status == http.StatusForbidden {
			return nil, errForbidden
		}
		if status != http.StatusOK {
			return nil, errors.New("Blackboard Learn collection response failed")
		}
		var envelope struct {
			Results []json.RawMessage `json:"results"`
			Paging  *struct {
				NextPage string `json:"nextPage"`
			} `json:"paging"`
		}
		if json.Unmarshal(raw, &envelope) != nil || envelope.Results == nil {
			return nil, errors.New("invalid Blackboard Learn collection")
		}
		all = append(all, envelope.Results...)
		if envelope.Paging == nil || envelope.Paging.NextPage == "" {
			return all, nil
		}
		u, err := url.Parse(envelope.Paging.NextPage)
		if err != nil || u.Scheme != "" || u.Host != "" || u.Path != path || len(envelope.Results) == 0 {
			return nil, errors.New("invalid Blackboard Learn pagination")
		}
		next = u.RequestURI()
	}
	return nil, errors.New("Blackboard Learn pagination exceeded limit; no partial results returned")
}
