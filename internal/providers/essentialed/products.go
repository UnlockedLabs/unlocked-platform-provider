package essentialed

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"

	"unlocked-platform-provider/internal/providers"
)

// productNames are the products the API can assign to students, by API
// identifier (Appendix A of the API documentation, latest version). Products
// a school has enabled that aren't listed here are still offered, under their
// identifier: Essential Education adds products without notice.
var productNames = map[string]string{
	"GED_ACADEMY":                    "GED Academy",
	"GED_ACADEMY_SPANISH":            "GED Academy for the Spanish Test",
	"GED_PRACTICE_ACADEMY":           "Practice Plus - GED",
	"GED_PRACTICE_ACADEMY_SPANISH":   "Practice Plus - GED for the Spanish Test",
	"HISET_ACADEMY":                  "HiSET Academy",
	"HISET_ACADEMY_SPANISH":          "HiSET Academy for the Spanish Test",
	"HISET_PRACTICE_ACADEMY":         "Practice Plus - HiSET",
	"HISET_PRACTICE_ACADEMY_SPANISH": "Practice Plus - HiSET for the Spanish Test",
	"TABE_1314_ACADEMY":              "TABE Academy (13/14)",
	"TABE_1112_ACADEMY":              "TABE Academy (11/12)",
	"CASAS_GOALS_ACADEMY":            "CASAS Goals Academy",
	"ABE_VIRTUAL_TUTOR":              "ABE Virtual Tutor",
	"COMPUTER_ESSENTIALS":            "Computer Essentials",
	"WORK_ESSENTIALS":                "Work Essentials",
	"MONEY_ESSENTIALS":               "Money Essentials",
	"COLLEGE_ESSENTIALS":             "College Essentials",
	"DREAM_CATCHER":                  "Dream Catcher",
	"MINDPLAY":                       "MindPlay",
}

// notAssignable are products the documentation says can't be assigned to
// students through the API (marked * in Appendix A). They're never offered.
var notAssignable = map[string]bool{
	"TASC_ACADEMY": true, "CASAS_ACADEMY": true, "TABE": true, "EPD": true,
	"HISET_OPT": true, "LEARN_ENGLISH": true, "CAREER_PLANNING": true,
}

var productID = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// SchoolProducts lists the products enabled for a school that can be assigned
// to its students, from the school's license usage. It returns
// providers.ErrOrgUnitNotFound when the school doesn't exist or isn't visible
// with the token.
func (c *Client) SchoolProducts(ctx context.Context, school string) ([]providers.Course, error) {
	if !positiveID.MatchString(school) {
		return nil, providers.ErrOrgUnitNotFound
	}
	status, raw, err := c.get(ctx, "/schools/"+school+"/seat-usage", nil)
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusNotFound || status == http.StatusForbidden:
		// The live API answers an unknown school with a text/html 403
		// (seen November 22, 2026), the same answer an API edge refusal
		// gives, so both are reported as a school the token can't see.
		return nil, providers.ErrOrgUnitNotFound
	case status != http.StatusOK:
		return nil, errors.New("Essential Education license usage response failed")
	}
	// The documentation describes "each record element" without saying
	// whether the records are enveloped; both shapes are accepted.
	var licenses []struct {
		Enabled []string `json:"enabled_products"`
	}
	if json.Unmarshal(raw, &licenses) != nil {
		var envelope struct {
			Records *[]struct {
				Enabled []string `json:"enabled_products"`
			} `json:"records"`
		}
		if json.Unmarshal(raw, &envelope) != nil || envelope.Records == nil {
			return nil, errors.New("invalid Essential Education license usage")
		}
		for _, l := range *envelope.Records {
			licenses = append(licenses, struct {
				Enabled []string `json:"enabled_products"`
			}{l.Enabled})
		}
	}
	result := []providers.Course{}
	seen := map[string]bool{}
	for _, l := range licenses {
		for _, id := range l.Enabled {
			if !productID.MatchString(id) {
				return nil, errors.New("invalid Essential Education product identifier")
			}
			if seen[id] || notAssignable[id] {
				continue
			}
			seen[id] = true
			name := productNames[id]
			if name == "" {
				name = id
			}
			result = append(result, providers.Course{ID: id, Name: name})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// Schools finds the district's schools from its users and classes; the API
// has no school listing and returns no school names. Labels are empty.
func (c *Client) Schools(ctx context.Context) ([]providers.OrgUnit, error) {
	users, err := c.accounts(ctx, "STUDENT", "TEACHER", "SCHOOL_ADMIN")
	if err != nil {
		return nil, err
	}
	classes, err := c.records(ctx, "/classes", url.Values{})
	if err != nil {
		return nil, err
	}
	units := map[string]*providers.OrgUnit{}
	unit := func(id string) *providers.OrgUnit {
		if units[id] == nil {
			units[id] = &providers.OrgUnit{ID: id}
		}
		return units[id]
	}
	for _, u := range users {
		id := u.schoolID()
		if id == "" {
			continue
		}
		if u.Role == "STUDENT" {
			unit(id).Students++
		} else {
			unit(id).Staff++
		}
	}
	for _, record := range classes {
		var class struct {
			School json.Number `json:"school_id"`
		}
		if json.Unmarshal(record, &class) != nil || !positiveID.MatchString(class.School.String()) {
			return nil, errors.New("invalid Essential Education class")
		}
		unit(class.School.String()).Classes++
	}
	result := make([]providers.OrgUnit, 0, len(units))
	for _, u := range units {
		result = append(result, *u)
	}
	sort.Slice(result, func(i, j int) bool {
		a, _ := strconv.ParseUint(result[i].ID, 10, 64)
		b, _ := strconv.ParseUint(result[j].ID, 10, 64)
		return a < b
	})
	return result, nil
}

// DistrictProducts is the union of every discovered school's products, for
// callers that act for no particular facility.
func (c *Client) DistrictProducts(ctx context.Context) ([]providers.Course, error) {
	schools, err := c.Schools(ctx)
	if err != nil {
		return nil, err
	}
	result := []providers.Course{}
	seen := map[string]bool{}
	for _, s := range schools {
		products, err := c.SchoolProducts(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		for _, p := range products {
			if !seen[p.ID] {
				seen[p.ID] = true
				result = append(result, p)
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// maxRosterStudents bounds the per-student reads one product roster makes.
const maxRosterStudents = 5000

// ProductEnrollments lists the students who have product assigned, in school
// when it's set. A student's products are read from their details, one
// request per student. The enrollment ID is "<product>:<student>" and the
// state follows the account's active flag; both are interpretations, not
// vendor fields.
func (c *Client) ProductEnrollments(ctx context.Context, product, school string) ([]providers.Enrollment, error) {
	if !productID.MatchString(product) || (school != "" && !positiveID.MatchString(school)) {
		return nil, errors.New("invalid Essential Education product or school")
	}
	students, err := c.accounts(ctx, "STUDENT")
	if err != nil {
		return nil, err
	}
	result := []providers.Enrollment{}
	read := 0
	for _, s := range students {
		if school != "" && s.schoolID() != school {
			continue
		}
		if read++; read > maxRosterStudents {
			return nil, errors.New("Essential Education roster exceeds the read limit; no partial results returned")
		}
		details, err := c.details(ctx, s.ID.String())
		if err != nil {
			return nil, err
		}
		active := details.active
		for _, p := range details.Products {
			if p == product {
				state := "active"
				if !active {
					state = "inactive"
				}
				result = append(result, providers.Enrollment{ID: enrollmentID(s.ID.String(), product), StudentID: s.ID.String(), CourseID: product, State: state})
				break
			}
		}
	}
	return result, nil
}
