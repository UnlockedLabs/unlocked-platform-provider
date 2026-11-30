package canvas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"unlocked-platform-provider/internal/providers"
)

// Resident restrictions, ported from UnlockEdLMSConnector's resident policy.
// Canvas enforces them through a custom student role per seat allocation,
// labelled "UnlockEd Resident allocation <ScopeID>", whose permissions are
// set, locked and read back. The role's ID is the result's Reference, which
// enrollments then use.
//
// Restriction names and levels (UnlockEd's):
//   - discussions: off | read_only | participate
//   - messaging, roster, collaborations, conferences: on | off
//
// collaborations and conferences "off" removes the permission to create
// them; Canvas's role API can't also stop a resident joining one they are
// invited to.

// rolePermissions maps restrictions to the Canvas role permissions that
// enforce them. Any other name is unsupported.
func rolePermissions(r map[string]string) (map[string]bool, []string, []string, error) {
	perms := map[string]bool{"moderate_forum": false, "send_messages_all": false}
	enforced, unsupported := []string{}, []string{}
	onOff := func(name string) (bool, error) {
		switch r[name] {
		case "on":
			return true, nil
		case "off":
			return false, nil
		}
		return false, fmt.Errorf("invalid %s restriction", name)
	}
	for name, level := range r {
		switch name {
		case "discussions":
			if level != "off" && level != "read_only" && level != "participate" {
				return nil, nil, nil, errors.New("invalid discussions restriction")
			}
			perms["read_forum"] = level != "off"
			perms["create_forum"] = level == "participate"
			perms["post_to_forum"] = level == "participate"
		case "messaging":
			v, e := onOff(name)
			if e != nil {
				return nil, nil, nil, e
			}
			perms["send_messages"] = v
		case "roster":
			v, e := onOff(name)
			if e != nil {
				return nil, nil, nil, e
			}
			perms["read_roster"] = v
		case "collaborations":
			v, e := onOff(name)
			if e != nil {
				return nil, nil, nil, e
			}
			perms["create_collaborations"] = v
		case "conferences":
			v, e := onOff(name)
			if e != nil {
				return nil, nil, nil, e
			}
			perms["create_conferences"] = v
		default:
			unsupported = append(unsupported, name)
			continue
		}
		enforced = append(enforced, name)
	}
	return perms, enforced, unsupported, nil
}

type canvasRole struct {
	ID          json.Number `json:"id"`
	Label       string      `json:"label"`
	Base        string      `json:"base_role_type"`
	State       string      `json:"workflow_state"`
	Permissions map[string]struct {
		Enabled bool `json:"enabled"`
	} `json:"permissions"`
}

// ApplyRestrictions creates or updates the allocation's resident role and
// verifies every permission by reading the role back.
func (c *Client) ApplyRestrictions(ctx context.Context, req providers.RestrictionRequest) (providers.RestrictionResult, error) {
	if !numeric.MatchString(req.ScopeID) {
		return providers.RestrictionResult{}, errors.New("invalid restriction scope")
	}
	expected, enforced, unsupported, e := rolePermissions(req.Restrictions)
	if e != nil {
		return providers.RestrictionResult{}, e
	}
	label := "UnlockEd Resident allocation " + req.ScopeID
	var role canvasRole
	for page := 1; page <= 20; page++ {
		raw, status, e := c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account+"/roles?per_page=100&page="+strconv.Itoa(page), nil)
		if e != nil || status != 200 {
			return providers.RestrictionResult{}, errors.New("Cannot inspect Canvas roles")
		}
		var rows []canvasRole
		if json.Unmarshal(raw, &rows) != nil || rows == nil {
			return providers.RestrictionResult{}, errors.New("Invalid Canvas roles")
		}
		for _, r := range rows {
			if r.Label == label && r.State != "inactive" {
				if role.ID != "" {
					return providers.RestrictionResult{}, errors.New("Ambiguous resident role")
				}
				role = r
			}
		}
		if len(rows) < 100 {
			break
		}
		if page == 20 {
			return providers.RestrictionResult{}, errors.New("Role inventory exceeds verification limit")
		}
	}
	values := url.Values{}
	for permission, enabled := range expected {
		values.Set("permissions["+permission+"][explicit]", "true")
		values.Set("permissions["+permission+"][enabled]", strconv.FormatBool(enabled))
		values.Set("permissions["+permission+"][locked]", "true")
	}
	method, path := "PUT", "/api/v1/accounts/"+c.account+"/roles/"+role.ID.String()
	if role.ID == "" {
		method = "POST"
		path = "/api/v1/accounts/" + c.account + "/roles"
		values.Set("label", label)
		values.Set("base_role_type", "StudentEnrollment")
	} else if role.Base != "StudentEnrollment" {
		return providers.RestrictionResult{}, errors.New("Resident role has an unexpected base role")
	}
	raw, status, e := c.requestJSON(ctx, method, path, values)
	if e != nil || status < 200 || status >= 300 {
		return providers.RestrictionResult{}, errors.New("Canvas role update was not confirmed")
	}
	if json.Unmarshal(raw, &role) != nil || !numeric.MatchString(role.ID.String()) {
		return providers.RestrictionResult{}, errors.New("Invalid Canvas role result")
	}
	raw, status, e = c.requestJSON(ctx, "GET", "/api/v1/accounts/"+c.account+"/roles/"+role.ID.String(), nil)
	if e != nil || status != 200 || json.Unmarshal(raw, &role) != nil || role.Label != label || role.Base != "StudentEnrollment" {
		return providers.RestrictionResult{}, errors.New("Canvas role readback failed")
	}
	for key, want := range expected {
		got, ok := role.Permissions[key]
		if !ok || got.Enabled != want {
			return providers.RestrictionResult{}, fmt.Errorf("Canvas could not verify permission %s", key)
		}
	}
	return providers.RestrictionResult{Reference: role.ID.String(), Enforced: enforced, Unsupported: unsupported, Verified: true}, nil
}
