package kolibri

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// Facility is a Kolibri facility the service's account administers.
type Facility struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// maxFacilities bounds how many facilities one lookup signs in to.
const maxFacilities = 50

// ErrNoFacility means the account administers none of the device's
// facilities.
var ErrNoFacility = errors.New("Kolibri didn't accept the service's username and password as an administrator of any facility")

// ListFacilities lists the facilities on Kolibri at site that the account in
// accessKey signs in to as an administrator. A platform's facility is chosen
// from this list, as a Canvas platform's account is.
func ListFacilities(ctx context.Context, site, accessKey string, transport http.RoundTripper) ([]Facility, error) {
	creds, err := parseCredentials(accessKey)
	if err != nil {
		return nil, err
	}
	probe, err := NewClient(site, creds.Username, creds.Password, "00000000000000000000000000000000", transport)
	if err != nil {
		return nil, err
	}
	status, raw, err := probe.raw(ctx, http.MethodGet, "/api/public/v1/facility/", nil)
	if err != nil {
		return nil, err
	}
	var all []Facility
	if status != http.StatusOK || json.Unmarshal(raw, &all) != nil {
		return nil, errors.New("Kolibri didn't list its facilities")
	}
	if len(all) > maxFacilities {
		return nil, errors.New("Kolibri lists too many facilities")
	}
	out := []Facility{}
	for _, f := range all {
		if !kolibriID.MatchString(f.ID) {
			continue
		}
		c, err := NewClient(site, creds.Username, creds.Password, f.ID, transport)
		if err != nil {
			return nil, err
		}
		s, err := c.signIn(ctx)
		if errors.Is(err, errNotAuthorized) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if s.has("admin") || s.has("superuser") {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return nil, ErrNoFacility
	}
	return out, nil
}
