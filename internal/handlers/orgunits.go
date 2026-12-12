package handlers

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

var errNoOrgUnit = userError("Choose this facility's school for the platform in Platform Setup first")

var orgUnitPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// facilityOptions are the connector options for acting for facility f on p:
// platformOptions plus the facility's organizational unit. A connector with
// organizational units refuses a facility without one, so nothing is read or
// written in the wrong unit.
func (s *server) facilityOptions(ctx context.Context, p models.Platform, c providers.Connector, f uint) (providers.ProviderOptions, error) {
	options := platformOptions(p)
	if _, ok := c.(providers.OrgDirectory); !ok {
		return options, nil
	}
	unit, found, err := s.store.GetFacilityOrgUnit(ctx, p.ID, f)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errNoOrgUnit
	}
	options[providers.OrgUnitOption] = unit.OrgUnitID
	return options, nil
}

func (s *server) orgDirectory(p models.Platform) (providers.Connector, providers.OrgDirectory, error) {
	c, err := s.connector(p, providers.OpCheckConfiguration)
	if err != nil {
		return nil, nil, err
	}
	d, ok := c.(providers.OrgDirectory)
	if !ok {
		return nil, nil, fail("This platform doesn't place residents in schools or organizational units.")
	}
	return c, d, nil
}

// handleOrgUnits omits units with no users or classes yet; they can still be
// entered by ID.
func (s *server) handleOrgUnits(w http.ResponseWriter, r *http.Request) error {
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid provider")
	}
	p, err := s.enabledPlatform(r.Context(), id)
	if err != nil {
		return err
	}
	_, d, err := s.orgDirectory(p)
	if err != nil {
		return err
	}
	units, err := d.ListOrgUnits(r.Context())
	if err != nil {
		return providerFailed(providers.OpCheckConfiguration, err, "The platform's schools could not be read")
	}
	if units == nil {
		units = []providers.OrgUnit{}
	}
	writeData(w, http.StatusOK, map[string]any{"org_units": units})
	return nil
}

// handleFacilityOrgUnits lists the platform's facility mappings: every
// facility's for a caller who may switch facilities, otherwise their own.
func (s *server) handleFacilityOrgUnits(w http.ResponseWriter, r *http.Request) error {
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid provider")
	}
	if _, found, err := s.anyPlatform(r.Context(), id); err != nil {
		return err
	} else if !found {
		return fail("Provider not found")
	}
	claims := callerClaims(r)
	var only *uint
	if !claims.CanSwitchFacility() {
		only = &claims.FacilityID
	}
	rows, err := s.store.GetFacilityOrgUnits(r.Context(), id, only)
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, map[string]any{"facility_org_units": rows})
	return nil
}

// handleFacilityOrgUnitSave checks the school with the platform before
// saving it; the save refuses to move a facility whose residents already use
// the platform (SaveFacilityOrgUnit).
func (s *server) handleFacilityOrgUnitSave(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, err := s.accessScope(r)
	if err != nil {
		return err
	}
	var in struct {
		OrgUnitID string `json:"org_unit_id"`
	}
	if !decode(w, r, 1024, &in) || !orgUnitPattern.MatchString(in.OrgUnitID) {
		return fail("Enter the school ID from Essential Education")
	}
	_, d, err := s.orgDirectory(p)
	if err != nil {
		return err
	}
	if err := d.CheckOrgUnit(r.Context(), in.OrgUnitID); err != nil {
		if errors.Is(err, providers.ErrOrgUnitNotFound) {
			return fail("That school wasn't found, or the platform's API token can't see it")
		}
		return providerFailed(providers.OpCheckConfiguration, err, "The school could not be verified")
	}
	unit := models.FacilityOrgUnit{ProviderID: p.ID, FacilityID: f, OrgUnitID: in.OrgUnitID, ActorID: claims.UserID, UpdatedAt: time.Now()}
	if err := s.store.SaveFacilityOrgUnit(r.Context(), unit); err != nil {
		return err
	}
	s.requestPlatformCheck(r.Context(), p.ID)
	writeData(w, http.StatusOK, map[string]string{"status": "saved", "org_unit_id": in.OrgUnitID})
	return nil
}
