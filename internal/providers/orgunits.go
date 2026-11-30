package providers

import (
	"context"
	"errors"
)

// OrgUnitOption carries the organizational unit a request acts in: the
// provider's school, org unit or similar that a facility's residents belong
// to. The service sets it from the facility's mapping; connectors without org
// units ignore it.
const OrgUnitOption = "org_unit_id"

// ErrOrgUnitRequired is returned by a connector that can't act for a facility
// until the facility is mapped to one of its organizational units.
var ErrOrgUnitRequired = errors.New("facility has no organizational unit in this provider")

// ErrOrgUnitNotFound is returned when an organizational unit doesn't exist or
// isn't visible with the platform's credentials.
var ErrOrgUnitNotFound = errors.New("organizational unit not found")

// OrgUnit is an organizational unit the connector found in the provider.
// Label is empty where the provider exposes no name. The counts are what the
// connector saw, to help an administrator recognize the unit.
type OrgUnit struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Students int    `json:"students"`
	Staff    int    `json:"staff"`
	Classes  int    `json:"classes"`
}

// OrgDirectory is implemented by connectors whose accounts belong to an
// organizational unit chosen per facility.
type OrgDirectory interface {
	// ListOrgUnits lists the units visible with the platform's credentials.
	ListOrgUnits(ctx context.Context) ([]OrgUnit, error)
	// CheckOrgUnit returns nil when id exists and is visible, or
	// ErrOrgUnitNotFound.
	CheckOrgUnit(ctx context.Context, id string) error
}
