package kolibri

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

// Kolibri's sign-in settings. Every Kolibri facility preset leaves at least
// one of these unsafe for residents: "formal" lets learners sign in with a
// username alone, the others let them sign up, rename themselves and delete
// their accounts. Guest access opens Kolibri's pages to visitors who aren't
// signed in, and Kolibri treats it as on whenever the device's landing page
// is Learn. Kolibri also lets learners browse every channel on the device,
// beyond what their classes assign, unless the device says otherwise; with
// that on, residents could reach content UnlockEd never approved, and Kolibri
// sends a learner opening a class to its Library instead. ApplyRestrictions
// makes them all safe and reads them back.
//
// The device setting only changes Kolibri's pages: Kolibri's content API
// still answers any signed-in learner. UnlockEd's Kolibri add-on refuses
// content to visitors who aren't signed in.

// learnerSettings are the facility settings that must all be false.
var learnerSettings = []string{
	"learner_can_login_with_no_password",
	"learner_can_sign_up",
	"learner_can_edit_username",
	"learner_can_edit_name",
	"learner_can_edit_password",
	"learner_can_delete_account",
}

var settingLabels = map[string]string{
	"learner_can_login_with_no_password":       "learners can sign in without a password",
	"learner_can_sign_up":                      "learners can create accounts",
	"learner_can_edit_username":                "learners can change their username",
	"learner_can_edit_name":                    "learners can change their name",
	"learner_can_edit_password":                "learners can change their password",
	"learner_can_delete_account":               "learners can delete their account",
	"allow_guest_access":                       "Kolibri's pages are open to visitors who aren't signed in",
	"allow_learner_unassigned_resource_access": "learners can browse resources their classes don't assign",
}

// landingSignIn is the device landing page that doesn't imply guest access.
const landingSignIn = "sign-in"

// settings is what Kolibri reports for the facility and device.
type settings struct {
	datasetID string
	learner   map[string]bool
	guest     bool
	landing   string
	// unassigned is whether learners can browse beyond their classes.
	unassigned bool
}

// unsafe lists the settings that aren't safe, as labels.
func (s settings) unsafe() []string {
	var out []string
	for _, k := range learnerSettings {
		if v, ok := s.learner[k]; !ok || v {
			out = append(out, settingLabels[k])
		}
	}
	if s.guest || s.landing != landingSignIn {
		out = append(out, settingLabels["allow_guest_access"])
	}
	if s.unassigned {
		out = append(out, settingLabels["allow_learner_unassigned_resource_access"])
	}
	return out
}

func (c *Client) readSettings(ctx context.Context) (settings, error) {
	var f struct {
		ID      string         `json:"id"`
		Dataset map[string]any `json:"dataset"`
	}
	found, err := c.getJSON(ctx, "/api/auth/facility/"+c.facility+"/", &f)
	if err != nil {
		return settings{}, err
	}
	if !found || f.ID != c.facility {
		return settings{}, errors.New("The Kolibri facility wasn't found")
	}
	s := settings{learner: map[string]bool{}}
	s.datasetID, _ = f.Dataset["id"].(string)
	if !kolibriID.MatchString(s.datasetID) {
		return settings{}, errors.New("invalid Kolibri facility settings")
	}
	for _, k := range learnerSettings {
		if v, ok := f.Dataset[k].(bool); ok {
			s.learner[k] = v
		}
	}
	var d struct {
		LandingPage      string `json:"landing_page"`
		AllowGuestAccess *bool  `json:"allow_guest_access"`
		AllowUnassigned  *bool  `json:"allow_learner_unassigned_resource_access"`
	}
	if found, err = c.getJSON(ctx, "/api/device/devicesettings/", &d); err != nil {
		return settings{}, err
	}
	if !found || d.AllowGuestAccess == nil || d.AllowUnassigned == nil {
		return settings{}, errors.New("invalid Kolibri device settings")
	}
	s.guest, s.landing, s.unassigned = *d.AllowGuestAccess, d.LandingPage, *d.AllowUnassigned
	return s, nil
}

// secure turns the unsafe settings off and reads them back.
func (c *Client) secure(ctx context.Context) (settings, error) {
	s, err := c.readSettings(ctx)
	if err != nil {
		return settings{}, err
	}
	patch := map[string]bool{}
	for _, k := range learnerSettings {
		patch[k] = false
	}
	status, _, err := c.call(ctx, http.MethodPatch, "/api/auth/facilitydataset/"+s.datasetID+"/", patch)
	if err != nil {
		return settings{}, err
	}
	if status == http.StatusForbidden {
		return settings{}, errForbidden
	}
	if status != http.StatusOK {
		return settings{}, errors.New("Kolibri didn't change the facility's sign-in settings")
	}
	status, _, err = c.call(ctx, http.MethodPatch, "/api/device/devicesettings/", map[string]any{"allow_guest_access": false, "landing_page": landingSignIn, "allow_learner_unassigned_resource_access": false})
	if err != nil {
		return settings{}, err
	}
	if status == http.StatusForbidden {
		return settings{}, errForbidden
	}
	if status != http.StatusOK {
		return settings{}, errors.New("Kolibri didn't turn off guest access")
	}
	return c.readSettings(ctx)
}

// restrictionLevels are the restriction names UnlockEd sends and the levels
// each may have. Kolibri 0.19.5 has none of these features: no discussions,
// messaging, class rosters for learners (a learner's API sees only their own
// account), collaborations or conferences. Any requested level is therefore
// enforced by Kolibri's design; the image pins that version.
var restrictionLevels = map[string][]string{
	"discussions":    {"off", "read_only", "participate"},
	"messaging":      {"on", "off"},
	"roster":         {"on", "off"},
	"collaborations": {"on", "off"},
	"conferences":    {"on", "off"},
}

// ApplyRestrictions reports UnlockEd's restrictions as enforced by Kolibri's
// design and makes the facility's sign-in settings safe. It is verified only
// when those settings read back safe. Kolibri has no per-allocation object,
// so there is no Reference.
func (c *Client) ApplyRestrictions(ctx context.Context, r providers.RestrictionRequest) (providers.RestrictionResult, error) {
	result := providers.RestrictionResult{Enforced: []string{}, Unsupported: []string{}}
	for name, level := range r.Restrictions {
		if contains(restrictionLevels[name], level) {
			result.Enforced = append(result.Enforced, name)
		} else {
			result.Unsupported = append(result.Unsupported, name)
		}
	}
	sort.Strings(result.Enforced)
	sort.Strings(result.Unsupported)
	s, err := c.secure(ctx)
	if err != nil {
		return providers.RestrictionResult{}, err
	}
	result.Verified = len(s.unsafe()) == 0 && len(result.Unsupported) == 0
	return result, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// CheckSetup reports whether the platform is ready. It only reads.
func (c *Client) CheckSetup(ctx context.Context, signInClientID, redirectURI string) []providers.SetupCheck {
	checks := []providers.SetupCheck{}
	add := func(id, label, status, message string) {
		checks = append(checks, providers.SetupCheck{ID: id, Label: label, Status: status, Message: message})
	}
	s, err := c.signIn(ctx)
	if err != nil {
		add("connection", "Kolibri sign-in", "fail", err.Error())
		return checks
	}
	add("connection", "Kolibri sign-in", "pass", "The service signed in to the facility.")
	if s.has("admin") || s.has("superuser") {
		add("facility_admin", "Facility administrator", "pass", "The service's account administers the facility.")
	} else {
		add("facility_admin", "Facility administrator", "fail", "Make the service's Kolibri account an administrator of the facility.")
	}
	if s.has("superuser") || s.CanManageContent {
		add("device_permissions", "Device permissions", "pass", "The service's account can change device settings.")
	} else {
		add("device_permissions", "Device permissions", "fail", "Give the service's Kolibri account device permissions; it needs them to turn off guest access.")
	}
	if settings, err := c.readSettings(ctx); err != nil {
		add("sign_in_settings", "Resident sign-in settings", "fail", err.Error())
	} else if unsafe := settings.unsafe(); len(unsafe) > 0 {
		add("sign_in_settings", "Resident sign-in settings", "fail", "Not yet safe: "+strings.Join(unsafe, "; ")+". UnlockEd turns these off when resident restrictions are applied.")
	} else {
		add("sign_in_settings", "Resident sign-in settings", "pass", "Learners sign in only through UnlockEd, can't create or change accounts and see only what their classes assign, and Kolibri sends visitors who aren't signed in to its sign-in page.")
	}
	status, message := c.checkAddon(ctx, signInClientID, redirectURI)
	add("sign_in_addon", "UnlockEd sign-in add-on", status, message)
	status, message = c.checkContentGate(ctx)
	add("content_sign_in", "Content for signed-in residents only", status, message)
	return checks
}

// contentProbes are requested without a session: the content API and a
// content file. UnlockEd's add-on refuses both with 403; Kolibri alone
// answers the first and reports the made-up file missing.
var contentProbes = []string{"/api/content/channel/", "/content/storage/0/0/00000000000000000000000000000000.mp4"}

// checkContentGate checks that Kolibri refuses its content to requests that
// aren't signed in.
func (c *Client) checkContentGate(ctx context.Context) (string, string) {
	anonymous := &http.Client{
		Transport:     c.http.Transport,
		Timeout:       c.http.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, path := range contentProbes {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
		if err != nil {
			return "fail", "Couldn't check whether Kolibri's content needs a sign-in."
		}
		resp, err := anonymous.Do(req)
		if err != nil {
			return "fail", "Couldn't check whether Kolibri's content needs a sign-in."
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			return "fail", "Kolibri shows its content to visitors who aren't signed in. Use UnlockEd's Kolibri image."
		}
	}
	return "pass", "Kolibri shows its content only to people who are signed in."
}

// checkAddon checks that Kolibri's sign-in starts at UnlockEd with this
// deployment's client and PKCE, which only the kolibri_unlocked_signin
// add-on uses, and asks to return to the callback registered for it.
func (c *Client) checkAddon(ctx context.Context, clientID, redirectURI string) (string, string) {
	if clientID == "" {
		return "not_tested", "Register Kolibri's sign-in first."
	}
	status, raw, err := c.rawLocation(ctx, "/oidcauthenticate/")
	if err != nil || status != http.StatusFound {
		return "fail", "Kolibri didn't start an UnlockEd sign-in. Use UnlockEd's Kolibri image."
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "fail", "Kolibri's sign-in address is invalid."
	}
	q := u.Query()
	if q.Get("client_id") != clientID {
		return "fail", "Kolibri's sign-in uses a different client. Check its KOLIBRI_UNLOCKED_CLIENT_ID."
	}
	if q.Get("code_challenge") == "" {
		return "fail", "Kolibri's sign-in isn't UnlockEd's add-on. Use UnlockEd's Kolibri image."
	}
	if q.Get("redirect_uri") != redirectURI {
		return "fail", "Kolibri asks UnlockEd's sign-in to return residents to " + q.Get("redirect_uri") + ", not " + redirectURI + ", so every resident sign-in would be refused. Set Kolibri's KOLIBRI_UNLOCKED_PUBLIC_URL to the service's KOLIBRI_BROWSER_URL."
	}
	return "pass", "Kolibri sends residents to UnlockEd's sign-in."
}

// rawLocation GETs path without signing in and returns the redirect target.
func (c *Client) rawLocation(ctx context.Context, path string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location"), nil
}
