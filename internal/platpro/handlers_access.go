package platpro

import (
	"net/http"
	"strconv"

	"github.com/UnlockedLabs/unlocked-contracts/identity"

	"unlocked-platform-provider/internal/providers"
)

// workflowFacility is the facility a request acts on: the caller's own, or
// facility_id when the caller may switch facilities.
func workflowFacility(r *http.Request) (uint, error) {
	c := callerClaims(r)
	f := c.FacilityID
	if raw := r.URL.Query().Get("facility_id"); raw != "" {
		n, e := strconv.ParseUint(raw, 10, 32)
		if e != nil || n == 0 {
			return 0, fail("Select a facility")
		}
		if !c.CanSwitchFacility() && uint(n) != f {
			return 0, fail("Facility is outside your scope")
		}
		f = uint(n)
	}
	if f == 0 {
		return 0, fail("Select a facility")
	}
	return f, nil
}

// accessScope resolves the enabled platform in the path and the facility the
// request acts on.
func (s *server) accessScope(r *http.Request) (platform, uint, *identity.Claims, error) {
	claims := callerClaims(r)
	id, ok := pathID(r, "id")
	if !ok {
		return platform{}, 0, claims, fail("Invalid provider")
	}
	f := claims.FacilityID
	if raw := r.URL.Query().Get("facility_id"); raw != "" {
		n, e := strconv.ParseUint(raw, 10, 32)
		if e != nil || n == 0 {
			return platform{}, 0, claims, fail("Select a facility")
		}
		if !claims.CanSwitchFacility() && uint(n) != claims.FacilityID {
			return platform{}, 0, claims, fail("Facility is outside your scope")
		}
		f = uint(n)
	}
	if f == 0 {
		return platform{}, 0, claims, fail("Select a facility before changing course access")
	}
	var fac facility
	if s.DB.WithContext(r.Context()).First(&fac, f).Error != nil {
		return platform{}, 0, claims, fail("Facility not found")
	}
	p, e := s.enabledPlatform(r.Context(), id)
	return p, f, claims, e
}

// handleProviderCourses lists a platform's published courses from its LMS.
// With facility_id, the list is what that facility can approve (for
// Essential Education, its school's products).
func (s *server) handleProviderCourses(w http.ResponseWriter, r *http.Request) error {
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid provider ID")
	}
	p, found, err := s.anyPlatform(r.Context(), id)
	if err != nil {
		return err
	}
	if !found {
		return fail("Provider not found")
	}
	if _, err := s.enabledPlatform(r.Context(), id); err != nil {
		return fail("Enable the learning platform before querying courses")
	}
	c, err := s.connector(p, providers.OpListCourses)
	if err != nil {
		return err
	}
	query := providers.CourseQuery{}
	if r.URL.Query().Get("facility_id") != "" {
		f, err := workflowFacility(r)
		if err != nil {
			return err
		}
		if query.Options, err = s.facilityOptions(r.Context(), p, c, f); err != nil {
			return err
		}
	}
	rows, err := c.ListCourses(r.Context(), query)
	if err != nil {
		return providerFailed(providers.OpListCourses, err, "The connector could not retrieve LMS courses")
	}
	if rows == nil {
		rows = []providers.Course{}
	}
	writeData(w, http.StatusOK, map[string]any{"courses": rows})
	return nil
}

func (s *server) handleAccess(w http.ResponseWriter, r *http.Request) error {
	p, f, _, e := s.accessScope(r)
	if e != nil {
		return e
	}
	db := s.DB.WithContext(r.Context())
	policies := []coursePolicy{}
	operations := []courseOperation{}
	var setting courseSetting
	if e = db.Where("provider_id=? AND facility_id=?", p.ID, f).Find(&policies).Error; e != nil {
		return e
	}
	if e = db.Where("provider_id=? AND facility_id=?", p.ID, f).Order("id DESC").Limit(100).Find(&operations).Error; e != nil {
		return e
	}
	if e = db.Where("provider_id=? AND facility_id=?", p.ID, f).Limit(1).Find(&setting).Error; e != nil {
		return e
	}
	// gorm fills an embedded struct only when its type name is exported.
	type CourseAssignment courseAssignment
	type assignmentView struct {
		CourseAssignment
		ResidentName string `json:"resident_name"`
	}
	assignments := []assignmentView{}
	if e = db.Table("lms_course_assignments a").Select("a.*,u.name_first || ' ' || u.name_last AS resident_name").Joins("JOIN users u ON u.id=a.user_id").Where("a.provider_id=? AND a.facility_id=?", p.ID, f).Scan(&assignments).Error; e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]any{"policies": policies, "operations": operations, "assignments": assignments, "enabled": setting.Enabled, "facility_id": f})
	return nil
}

func (s *server) handleDecision(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, e := s.accessScope(r)
	if e != nil {
		return e
	}
	var in struct {
		Decision string `json:"decision"`
	}
	if !decode(w, r, 2048, &in) {
		return fail("Invalid decision request")
	}
	course := r.PathValue("course")
	if len(course) == 0 || len(course) > 128 {
		return fail("Invalid course")
	}
	if in.Decision == "approved" {
		c, e := s.connector(p, providers.OpListCourses)
		if e != nil {
			return e
		}
		options, e := s.facilityOptions(r.Context(), p, c, f)
		if e != nil {
			return e
		}
		courses, e := c.ListCourses(r.Context(), providers.CourseQuery{Options: options})
		if e != nil {
			return providerFailed(providers.OpListCourses, e, "Course availability could not be verified")
		}
		found := false
		for _, c := range courses {
			if c.ID == course {
				found = true
			}
		}
		if !found {
			return fail("Published course not found")
		}
	}
	if e = decide(r.Context(), s.DB, p.ID, f, claims.UserID, course, in.Decision); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "saved"})
	return nil
}

func (s *server) reviewAccess(r *http.Request) (platform, uint, *identity.Claims, review, error) {
	p, f, claims, e := s.accessScope(r)
	if e != nil {
		return p, f, claims, review{}, e
	}
	c, e := s.connector(p, providers.OpListCourses)
	if e != nil {
		return p, f, claims, review{}, e
	}
	if e := require(c, providers.OpListEnrollments); e != nil {
		return p, f, claims, review{}, e
	}
	options, e := s.facilityOptions(r.Context(), p, c, f)
	if e != nil {
		return p, f, claims, review{}, e
	}
	courses, e := c.ListCourses(r.Context(), providers.CourseQuery{Options: options})
	if e != nil {
		return p, f, claims, review{}, providerFailed(providers.OpListCourses, e, "Course inventory could not be verified")
	}
	rv, e := buildReview(r.Context(), s.DB.WithContext(r.Context()), p, c, f, courses, options)
	return p, f, claims, rv, e
}

func (s *server) handleReview(w http.ResponseWriter, r *http.Request) error {
	_, _, _, rv, e := s.reviewAccess(r)
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, rv)
	return nil
}

func (s *server) handleEnable(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Token   string `json:"token"`
		Confirm bool   `json:"confirm"`
	}
	if !decode(w, r, 2048, &in) || !in.Confirm {
		return fail("Review and confirmation are required")
	}
	p, f, claims, rv, e := s.reviewAccess(r)
	if e != nil {
		return e
	}
	if in.Token == "" || in.Token != rv.Token {
		return fail("Course approvals or enrollments changed; review again")
	}
	if e = enable(r.Context(), s.DB, p, f, claims.UserID, rv); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "enabled"})
	return nil
}

func (s *server) handleResume(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, e := s.accessScope(r)
	if e != nil {
		return e
	}
	user, ok := pathID(r, "user")
	if !ok {
		return fail("Invalid resident")
	}
	db := s.DB.WithContext(r.Context())
	var allocated int64
	if err := db.Model(&allocation{}).Where("provider_id=? AND facility_id=?", p.ID, f).Count(&allocated).Error; err != nil {
		return err
	}
	if allocated > 0 {
		var valid int64
		if err := db.Table("lms_seat_assignments s").Joins("JOIN lms_allocations a ON a.id=s.allocation_id").Where("a.provider_id=? AND a.facility_id=? AND a.enabled AND s.user_id=? AND s.status='active' AND (a.starts_at IS NULL OR (a.starts_at<=now() AND a.ends_at>now()))", p.ID, f, user).Count(&valid).Error; err != nil {
			return err
		}
		if valid != 1 {
			return fail("An active platform seat is required before resuming a course")
		}
	}
	if e = resume(r.Context(), s.DB, p.ID, f, claims.UserID, user, r.PathValue("course")); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "pending"})
	return nil
}

func (s *server) handleRetry(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, e := s.accessScope(r)
	if e != nil {
		return e
	}
	id, ok := pathID(r, "operation")
	if !ok {
		return fail("Invalid operation")
	}
	if e = retry(r.Context(), s.DB, p.ID, f, claims.UserID, id); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "pending"})
	return nil
}
