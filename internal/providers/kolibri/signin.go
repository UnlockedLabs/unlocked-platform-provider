package kolibri

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// SupportedVersions are the Kolibri versions whose sign-in was tested to
// accept a form post from another site, which launches rely on.
var SupportedVersions = []string{"0.19.5"}

// SignInLaunch sets a one-time password on student's account and returns the
// sign-in form the browser posts before opening the class. Kolibri has no
// single sign-on; EndSignIn soon replaces the password, so UnlockEd never
// stores one and none works twice.
func (c *Client) SignInLaunch(ctx context.Context, origin, student, class string) (providers.LaunchResult, error) {
	base, err := browserBase(origin)
	if err != nil {
		return providers.LaunchResult{}, err
	}
	if !kolibriID.MatchString(student) || (class != "" && !kolibriID.MatchString(class)) {
		return providers.LaunchResult{}, errors.New("Invalid Kolibri launch")
	}
	a, err := c.residentAccountDetails(ctx, student)
	if err != nil {
		return providers.LaunchResult{}, err
	}
	password, err := c.setPassword(ctx, student)
	if err != nil {
		return providers.LaunchResult{}, err
	}
	next := "/learn/#/home"
	if class != "" {
		// Kolibri 0.19 serves a learner's class under Learn's home; an
		// unknown route falls back to home.
		next = "/learn/#/home/classes/" + class
	}
	return providers.LaunchResult{
		URL: base + next,
		SignIn: &providers.SignInForm{
			Action: base + "/api/auth/session/",
			Fields: map[string]string{"username": a.Username, "password": password, "facility": c.facility},
		},
	}, nil
}

func (c *Client) EndSignIn(ctx context.Context, student string) error {
	if !kolibriID.MatchString(student) {
		return errors.New("Invalid Kolibri account")
	}
	if _, err := c.residentAccountDetails(ctx, student); err != nil {
		return err
	}
	_, err := c.setPassword(ctx, student)
	return err
}

func (c *Client) setPassword(ctx context.Context, student string) (string, error) {
	password, err := unusablePassword()
	if err != nil {
		return "", err
	}
	status, _, err := c.call(ctx, http.MethodPatch, "/api/auth/facilityuser/"+student+"/", map[string]string{"password": password})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", errors.New("Kolibri didn't accept the resident's sign-in password")
	}
	return password, nil
}

func (c *Client) residentAccountDetails(ctx context.Context, student string) (account, error) {
	var a account
	found, err := c.getJSON(ctx, "/api/auth/facilityuser/"+student+"/", &a)
	if err != nil {
		return account{}, err
	}
	if !found || a.ID != student || !a.resident(c.facility) || a.Username == "" {
		return account{}, errors.New("The resident's Kolibri account isn't a learner account UnlockEd created in this facility")
	}
	return a, nil
}

func browserBase(origin string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("Kolibri's browser address isn't set")
	}
	return u.Scheme + "://" + u.Host, nil
}

func (c *Client) checkVersion(ctx context.Context) (string, string) {
	status, raw, err := c.anonymous(ctx, http.MethodGet, "/api/public/info/", nil)
	var info struct {
		Version string `json:"kolibri_version"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(raw, &info) != nil || info.Version == "" {
		return "fail", "Couldn't read Kolibri's version."
	}
	if !slices.Contains(SupportedVersions, info.Version) {
		return "fail", "This Kolibri is version " + info.Version + ". UnlockEd works with Kolibri " + strings.Join(SupportedVersions, ", ") + "."
	}
	return "pass", "Kolibri " + info.Version + " is a version UnlockEd works with."
}

// checkFormSignIn checks that Kolibri's sign-in accepts a form post from
// another site: a made-up account must be answered as not found, not
// refused.
func (c *Client) checkFormSignIn(ctx context.Context) (string, string) {
	form := url.Values{"username": {"unlocked_sign_in_check"}, "password": {"x"}, "facility": {c.facility}}
	status, raw, err := c.anonymous(ctx, http.MethodPost, "/api/auth/session/", form)
	if err != nil {
		return "fail", "Couldn't check Kolibri's sign-in."
	}
	var errs []struct {
		ID string `json:"id"`
	}
	if status == http.StatusBadRequest && json.Unmarshal(raw, &errs) == nil && len(errs) > 0 && (errs[0].ID == "NOT_FOUND" || errs[0].ID == "INVALID_CREDENTIALS") {
		return "pass", "Kolibri accepts UnlockEd's sign-in for residents."
	}
	return "fail", "Kolibri's sign-in refuses posts from other sites, so UnlockEd can't sign residents in to this Kolibri."
}

// anonymous sends one request without the service's session, as a browser's
// sign-in form would.
func (c *Client) anonymous(ctx context.Context, method, path string, form url.Values) (int, []byte, error) {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client := &http.Client{Transport: c.http.Transport, Timeout: c.http.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	return resp.StatusCode, raw, err
}
