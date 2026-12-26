package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// orgPlatform places accounts in a school per facility, like Essential Education.
type orgPlatform struct {
	*fakePlatform
	schools map[string][]providers.Course
	asked   []providers.ProviderOptions
}

func (o *orgPlatform) ListOrgUnits(context.Context) ([]providers.OrgUnit, error) {
	return []providers.OrgUnit{{ID: "6592", Students: 2, Staff: 1, Classes: 2}, {ID: "6593", Staff: 1}}, nil
}

func (o *orgPlatform) CheckOrgUnit(_ context.Context, id string) error {
	if _, ok := o.schools[id]; !ok {
		return providers.ErrOrgUnitNotFound
	}
	return nil
}

func (o *orgPlatform) ListCourses(_ context.Context, q providers.CourseQuery) ([]providers.Course, error) {
	o.asked = append(o.asked, q.Options)
	return o.schools[q.Options[providers.OrgUnitOption]], nil
}

func orgFixture(t *testing.T) (*fixture, *orgPlatform) {
	f := newFixture(t)
	org := &orgPlatform{fakePlatform: newFakePlatform(), schools: map[string][]providers.Course{
		"6592": {{ID: "GED_ACADEMY", Name: "GED Academy"}},
		"6593": {{ID: "WORK_ESSENTIALS", Name: "Work Essentials"}},
	}}
	registry, err := providers.NewRegistry(
		providers.Registration{Descriptor: providers.Descriptor{ID: "canvas_oss", Name: "Test connector", Status: providers.StatusAvailable, Operations: f.remote.ops},
			Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) { return f.remote, nil }},
		providers.Registration{Descriptor: providers.Descriptor{ID: "essential_ed", Name: "Test schools", Status: providers.StatusAvailable, Operations: org.ops},
			Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) { return org, nil }},
	)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Registry = registry
	f.h = Handler(f.cfg)
	return f, org
}

func TestFacilityChoosesItsSchoolBeforeApprovingProducts(t *testing.T) {
	f, org := orgFixture(t)
	const courses = "/api/platform-provider/providers/2/courses?facility_id=1"
	const units = "/api/platform-provider/providers/2/facility-org-units?facility_id=1"

	var found struct {
		OrgUnits []providers.OrgUnit `json:"org_units"`
	}
	_ = json.Unmarshal(f.ok(central, "POST", "/api/platform-provider/providers/2/org-units", map[string]any{}), &found)
	if len(found.OrgUnits) != 2 || found.OrgUnits[0].ID != "6592" {
		t.Fatal(found)
	}

	// Nothing is listed or approved for a facility without a school.
	f.refused(warden, "POST", courses, map[string]any{}, string(errNoOrgUnit))
	f.refused(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "approved"}, string(errNoOrgUnit))

	f.refused(central, "PUT", units, map[string]string{"org_unit_id": "9999"}, "That school wasn't found, or the platform's API token can't see it")
	f.refused(central, "PUT", units, map[string]string{"org_unit_id": "65 92"}, "Enter the school ID from Essential Education")
	f.refused(warden, "PUT", units, map[string]string{"org_unit_id": "6592"}, "System administrator access required")
	f.ok(central, "PUT", units, map[string]string{"org_unit_id": "6592"})

	var rows struct {
		Rows []models.FacilityOrgUnit `json:"facility_org_units"`
	}
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/providers/2/facility-org-units", nil), &rows)
	if len(rows.Rows) != 1 || rows.Rows[0].FacilityID != 1 || rows.Rows[0].OrgUnitID != "6592" {
		t.Fatal(rows)
	}

	var listed struct {
		Courses []providers.Course `json:"courses"`
	}
	_ = json.Unmarshal(f.ok(warden, "POST", courses, map[string]any{}), &listed)
	if len(listed.Courses) != 1 || listed.Courses[0].ID != "GED_ACADEMY" || org.asked[len(org.asked)-1][providers.OrgUnitOption] != "6592" {
		t.Fatal(listed, org.asked)
	}
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "approved"})
	f.refused(warden, "PATCH", "/api/platform-provider/providers/2/courses/WORK_ESSENTIALS/approval?facility_id=1", map[string]string{"decision": "approved"}, "Published course not found")

	// The school can change until residents have access through it.
	f.ok(central, "PUT", units, map[string]string{"org_unit_id": "6593"})
	f.ok(central, "PUT", units, map[string]string{"org_unit_id": "6592"})
	coreExec(t, f.owner, `INSERT INTO provider.platform_course_assignments(provider_id,facility_id,course_id,user_id,enrollment_id,desired) VALUES (2,1,'GED_ACADEMY',101,'GED_ACADEMY:1','active')`)
	f.refused(central, "PUT", units, map[string]string{"org_unit_id": "6593"}, "Residents at this facility already have access through school 6592; their accounts can't move to another school")
	f.ok(central, "PUT", units, map[string]string{"org_unit_id": "6592"})

	// Platforms without schools are unaffected and refuse the directory.
	f.refused(central, "POST", "/api/platform-provider/providers/1/org-units", map[string]any{}, "This platform doesn't place residents in schools or organizational units.")
	f.ok(warden, "POST", "/api/platform-provider/providers/1/courses?facility_id=1", map[string]any{})
}

// TestOnlySystemAdminsMapSchools checks a facility's school is set and read
// only on Platform Setup: a facility admin could otherwise put their
// residents in another facility's school.
func TestOnlySystemAdminsMapSchools(t *testing.T) {
	f, _ := orgFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6592"})
	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=2", map[string]string{"org_unit_id": "6593"})
	var rows struct {
		Rows []models.FacilityOrgUnit `json:"facility_org_units"`
	}
	_ = json.Unmarshal(f.ok(central, "GET", "/api/platform-provider/providers/2/facility-org-units", nil), &rows)
	if len(rows.Rows) != 2 {
		t.Fatal(rows)
	}
	f.refused(warden, "GET", "/api/platform-provider/providers/2/facility-org-units", nil, "System administrator access required")
	f.refused(warden, "POST", "/api/platform-provider/providers/2/org-units", map[string]any{}, "System administrator access required")
	f.refused(residentOne, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6593"}, "System administrator access required")
}

func TestResidentsSeeTheirSchoolsProductNames(t *testing.T) {
	f, org := orgFixture(t)
	f.ok(central, "PUT", "/api/platform-provider/providers/2/facility-org-units?facility_id=1", map[string]string{"org_unit_id": "6592"})
	f.ok(warden, "PATCH", "/api/platform-provider/providers/2/courses/GED_ACADEMY/approval?facility_id=1", map[string]string{"decision": "approved"})
	var sub models.Subscription
	_ = json.Unmarshal(f.ok(central, "PUT", "/api/platform-provider/subscriptions", map[string]any{"provider_id": 2, "product": "GED Academy", "quantity": 2, "policy": "unverified", "covered_facility_ids": []uint{1}}), &sub)
	f.ok(central, "PUT", "/api/platform-provider/allocations", map[string]any{"provider_id": 2, "facility_id": 1, "quantity": 1, "enabled": true, "subscription_id": sub.ID})
	org.asked = nil

	var out struct {
		Available []availableCourse `json:"available_courses"`
	}
	_ = json.Unmarshal(f.ok(residentOne, "GET", "/api/platform-provider/my-learning", nil), &out)
	var found bool
	for _, c := range out.Available {
		if c.ProviderID == 2 {
			found = c.CourseID == "GED_ACADEMY" && c.CourseName == "GED Academy"
		}
	}
	if !found || len(org.asked) != 1 || org.asked[0][providers.OrgUnitOption] != "6592" {
		t.Fatal(out.Available, org.asked)
	}
}
