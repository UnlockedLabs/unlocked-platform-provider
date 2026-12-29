package providers

import (
	"context"
	"errors"
)

// OrgUnitOption is the option holding the provider school or org unit a
// facility's residents belong to, set from the facility's mapping.
const OrgUnitOption = "org_unit_id"

// BrowserOriginOption is the resident-facing platform address, which may
// differ from the API address. The platform receives sign-ins there.
const BrowserOriginOption = "browser_origin"

// MappedOrgUnitsOption is the SetupRequest option listing, comma-separated,
// the org units the platform's facilities are mapped to, so a connection
// test can check those instead of reading the whole directory.
const MappedOrgUnitsOption = "mapped_org_unit_ids"

// ErrOrgUnitRequired is returned by a connector that can't act for a facility
// until the facility is mapped to one of its organizational units.
var ErrOrgUnitRequired = errors.New("facility has no organizational unit in this provider")

var ErrOrgUnitNotFound = errors.New("organizational unit not found")

// OrgUnit is an organizational unit found in the provider. Its counts help an
// administrator recognize it.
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
	ListOrgUnits(ctx context.Context) ([]OrgUnit, error)
	CheckOrgUnit(ctx context.Context, id string) error
}
