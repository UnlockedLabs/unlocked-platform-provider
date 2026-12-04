package kolibri

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// learnerSettings must all be false. Every Kolibri facility preset leaves one
// unsafe: "formal" lets learners sign in with a username alone, and the others
// let them sign up, rename themselves and delete their accounts.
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

// landingSignIn is the landing page that doesn't imply guest access; Kolibri
// treats guest access as on whenever the landing page is Learn.
const landingSignIn = "sign-in"

type settings struct {
	datasetID string
	learner   map[string]bool
	guest     bool
	landing   string
	// unassigned lets learners browse every channel, beyond their classes,
	// and sends one opening a class to the Library. It only changes
	// Kolibri's pages; the content API still answers any learner.
	unassigned bool
}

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

// restrictionLevels are all enforced by design: Kolibri 0.19.5, which the
// image pins, has no discussions, messaging, learner rosters, collaborations
// or conferences.
var restrictionLevels = map[string][]string{
	"discussions":    {"off", "read_only", "participate"},
	"messaging":      {"on", "off"},
	"roster":         {"on", "off"},
	"collaborations": {"on", "off"},
	"conferences":    {"on", "off"},
}

// ApplyRestrictions makes the facility's sign-in settings safe and is
// verified only when they read back safe. There is no Reference, since
// Kolibri has no per-allocation object.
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

func (c *Client) CheckSetup(ctx context.Context) []providers.SetupCheck {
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
		add("sign_in_settings", "Resident sign-in settings", "pass", "Learners need a password to sign in, can't create or change accounts and see only what their classes assign, and guest access is off.")
	}
	status, message := c.checkVersion(ctx)
	add("kolibri_version", "Kolibri version", status, message)
	status, message = c.checkFormSignIn(ctx)
	add("resident_sign_in", "Resident sign-in", status, message)
	return checks
}
