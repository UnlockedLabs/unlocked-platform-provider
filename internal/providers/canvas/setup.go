package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

type SetupCheck = providers.SetupCheck

// CheckSetup only issues GET requests. Role permission reports do not prove token write scopes or resident SSO.
func (c *Client) CheckSetup(ctx context.Context, authProvider string) []SetupCheck {
	checks := []SetupCheck{}
	add := func(id, label, status, message string) {
		checks = append(checks, SetupCheck{ID: id, Label: label, Status: status, Message: message})
	}
	raw, code, e := c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account, nil)
	if e != nil {
		add("account", "Canvas connection and account", "fail", "Could not reach Canvas. Check the API address, TLS trust and network connection.")
		return checks
	}
	if code != 200 {
		message := "Canvas account lookup failed. Check the account ID and API authorization."
		if code == 401 {
			message = "Canvas rejected the API credential. Reconnect the authorized API integration."
		}
		if code == 403 {
			message = "Canvas denied account access. Check the integration's permissions and token scopes."
		}
		if code == 404 {
			message = "The configured Canvas account was not found or is not accessible."
		}
		add("account", "Canvas connection and account", "fail", message)
		return checks
	}
	var account struct {
		ID    json.Number `json:"id"`
		State string      `json:"workflow_state"`
	}
	if json.Unmarshal(raw, &account) != nil || account.ID.String() != c.account || account.State != "active" {
		add("account", "Canvas connection and account", "fail", "Canvas did not return the expected active account.")
		return checks
	}
	add("account", "Canvas connection and account", "pass", "Canvas accepted the credential and returned the configured active account.")
	if _, e := c.PublishedCourses(ctx); e != nil {
		add("courses", "Course access", "fail", "Could not retrieve the account's published courses. Check account permissions and API token scopes.")
	} else {
		add("courses", "Course access", "pass", "Published-course retrieval succeeded; an empty course list is allowed.")
	}
	q := url.Values{"permissions[]": {"manage_user_logins", "manage_sis"}}
	raw, code, e = c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account+"/permissions?"+q.Encode(), nil)
	var permissions map[string]bool
	if e != nil || code != 200 || json.Unmarshal(raw, &permissions) != nil {
		add("permissions", "Account provisioning role permissions", "fail", "Canvas could not report role permissions. Check access to the account permissions endpoint.")
	} else if !permissions["manage_user_logins"] || !permissions["manage_sis"] {
		add("permissions", "Account provisioning role permissions", "fail", "The Canvas role must allow managing user logins and SIS identifiers for stable resident account links.")
	} else {
		add("permissions", "Account provisioning role permissions", "pass", "Canvas reports permission to manage user logins and SIS identifiers. Write scopes are checked separately during an actual operation.")
	}
	if !numeric.MatchString(authProvider) {
		add("oidc_provider", "Canvas sign-in provider", "fail", "Register the Canvas OpenID Connect provider in Platform Setup.")
	} else {
		raw, code, e = c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account+"/authentication_providers/"+authProvider, nil)
		var provider struct {
			ID   json.Number `json:"id"`
			Type string      `json:"auth_type"`
		}
		if e != nil || code != 200 || json.Unmarshal(raw, &provider) != nil || provider.ID.String() != authProvider || provider.Type != "openid_connect" {
			add("oidc_provider", "Canvas sign-in provider", "fail", "The configured OpenID Connect provider could not be verified in this Canvas account. Check its ID and authentication-provider permissions.")
		} else {
			add("oidc_provider", "Canvas sign-in provider", "pass", "The configured OpenID Connect provider exists in Canvas. Resident sign-in has not been exercised.")
		}
	}
	c.checkInviteTools(ctx, add)
	add("write_operations", "Creating accounts and enrolling residents", "not_tested", "This read-only test does not create accounts, consume seats, or prove API write scopes and course-level enrollment permissions.")
	add("resident_sso", "Resident sign-in test", "not_tested", "A resident browser sign-in test is still required to verify the full login and redirect flow.")
	return checks
}

// inviteToolPlacements are the LTI placements through which a conference or
// collaboration tool adds people to a session. A resident's role can stop
// them creating one, but not joining one they're invited to.
var inviteToolPlacements = []struct{ placement, label string }{
	{"conference_selection", "conference"},
	{"collaboration", "collaboration"},
}

// checkInviteTools fails when the account, or a parent account, has a
// conference or collaboration tool installed as an LTI tool, and asks the
// administrator to confirm the ones the API can't see: conferencing and
// Google or Microsoft collaborations configured site-wide.
func (c *Client) checkInviteTools(ctx context.Context, add func(id, label, status, message string)) {
	found := []string{}
	for _, p := range inviteToolPlacements {
		q := url.Values{"include_parents": {"true"}, "placement": {p.placement}, "per_page": {"100"}}
		err := c.getPages(ctx, "/api/v1/accounts/"+c.account+"/external_tools?"+q.Encode(), func(raw []byte) error {
			var tools []struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &tools) != nil || tools == nil {
				return errors.New("invalid Canvas external tool collection")
			}
			for _, t := range tools {
				found = append(found, fmt.Sprintf("%s (%s)", strings.TrimSpace(t.Name), p.label))
			}
			return nil
		})
		if err != nil {
			add("invite_tools", "Conference and collaboration tools", "fail", "Canvas could not list the account's conference and collaboration tools. Check the token's access to external tools.")
			return
		}
	}
	if len(found) > 0 {
		add("invite_tools", "Conference and collaboration tools", "fail", "This Canvas account has conference or collaboration tools installed: "+strings.Join(found, ", ")+". Residents could be invited into their sessions; remove them, or turn them off for courses residents use.")
	} else {
		add("invite_tools", "Conference and collaboration tools", "pass", "No conference or collaboration tools are installed as LTI tools in this account or its parent accounts.")
	}
	add("invite_features", "Site-wide conferencing and collaborations", "manual", "Confirm in Canvas Admin that web conferencing (for example BigBlueButton) and Google or Microsoft collaborations are turned off. Canvas's API doesn't show these, and a resident's role stops them creating one but not joining one they're invited to.")
}
