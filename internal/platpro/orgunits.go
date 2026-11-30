package platpro

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"unlocked-platform-provider/internal/providers"
)

// facilityOrgUnit is the organizational unit in a platform (an Essential
// Education school, ...) that a facility's residents belong to.
type facilityOrgUnit struct {
	ProviderID uint      `json:"provider_id" gorm:"primaryKey"`
	FacilityID uint      `json:"facility_id" gorm:"primaryKey"`
	OrgUnitID  string    `json:"org_unit_id"`
	ActorID    uint      `json:"-"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (facilityOrgUnit) TableName() string { return "lms_facility_org_units" }

// errNoOrgUnit is the page's message for a facility not yet mapped.
var errNoOrgUnit = userError("Choose this facility's school for the platform in Platform Setup first")

var orgUnitPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// facilityOptions are the connector options for acting for facility f on p:
// platformOptions plus the facility's organizational unit. A connector with
// organizational units refuses a facility without one, so nothing is read or
// written in the wrong unit.
func (s *server) facilityOptions(ctx context.Context, p platform, c providers.Connector, f uint) (providers.ProviderOptions, error) {
	options := platformOptions(p)
	if _, ok := c.(providers.OrgDirectory); !ok {
		return options, nil
	}
	var unit facilityOrgUnit
	err := s.DB.WithContext(ctx).Where("provider_id=? AND facility_id=?", p.ID, f).First(&unit).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errNoOrgUnit
	}
	if err != nil {
		return nil, err
	}
	options[providers.OrgUnitOption] = unit.OrgUnitID
	return options, nil
}

// orgDirectory opens p's connector and requires organizational units.
func (s *server) orgDirectory(p platform) (providers.Connector, providers.OrgDirectory, error) {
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

// handleOrgUnits lists the organizational units the connector can see, to
// help an administrator choose one. Units with no users or classes yet don't
// appear; they can still be entered by ID.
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
	q := s.DB.WithContext(r.Context()).Where("provider_id=?", id)
	if !claims.CanSwitchFacility() {
		q = q.Where("facility_id=?", claims.FacilityID)
	}
	rows := []facilityOrgUnit{}
	if err := q.Order("facility_id").Find(&rows).Error; err != nil {
		return err
	}
	writeData(w, http.StatusOK, map[string]any{"facility_org_units": rows})
	return nil
}

// handleFacilityOrgUnitSave sets the facility's organizational unit after the
// connector confirms it exists. Accounts are created in the unit and can't
// move (an Essential Education school can't be changed after an account is
// created), so a facility whose residents already have course access or
// enrollment requests on the platform can't be moved to another unit.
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
	err = s.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockScope(tx, p.ID, f); err != nil {
			return err
		}
		var current facilityOrgUnit
		err := tx.Where("provider_id=? AND facility_id=?", p.ID, f).First(&current).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && current.OrgUnitID != in.OrgUnitID {
			var used int64
			if err := tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=?", p.ID, f).Count(&used).Error; err != nil {
				return err
			}
			if used == 0 {
				if err := tx.Model(&enrollmentRequest{}).Where("provider_id=? AND facility_id=?", p.ID, f).Count(&used).Error; err != nil {
					return err
				}
			}
			if used > 0 {
				return fail("Residents at this facility already have access through school " + current.OrgUnitID + "; their accounts can't move to another school")
			}
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"org_unit_id", "actor_id", "updated_at"}),
		}).Create(&facilityOrgUnit{ProviderID: p.ID, FacilityID: f, OrgUnitID: in.OrgUnitID, ActorID: claims.UserID, UpdatedAt: time.Now()}).Error
	})
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, map[string]string{"status": "saved", "org_unit_id": in.OrgUnitID})
	return nil
}
