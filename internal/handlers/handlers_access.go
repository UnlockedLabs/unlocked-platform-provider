package handlers

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/UnlockedLabs/unlocked-contracts/identity"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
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

func (s *server) accessScope(r *http.Request) (models.Platform, uint, *identity.Claims, error) {
	claims := callerClaims(r)
	id, ok := pathID(r, "id")
	if !ok {
		return models.Platform{}, 0, claims, fail("Invalid provider")
	}
	f := claims.FacilityID
	if raw := r.URL.Query().Get("facility_id"); raw != "" {
		n, e := strconv.ParseUint(raw, 10, 32)
		if e != nil || n == 0 {
			return models.Platform{}, 0, claims, fail("Select a facility")
		}
		if !claims.CanSwitchFacility() && uint(n) != claims.FacilityID {
			return models.Platform{}, 0, claims, fail("Facility is outside your scope")
		}
		f = uint(n)
	}
	if f == 0 {
		return models.Platform{}, 0, claims, fail("Select a facility before changing course access")
	}
	if _, e := s.store.GetFacilityByID(r.Context(), f); e != nil {
		return models.Platform{}, 0, claims, e
	}
	p, e := s.enabledPlatform(r.Context(), id)
	return p, f, claims, e
}

// handleProviderCourses with facility_id lists what that facility can approve
// (for Essential Education, its school's products).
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
	access, e := s.store.GetCourseAccess(r.Context(), p.ID, f)
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]any{"policies": access.Policies, "operations": access.Operations, "assignments": access.Assignments, "enabled": access.Enabled, "facility_id": f})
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
	if e = s.store.SaveCourseDecision(r.Context(), p.ID, f, claims.UserID, course, in.Decision); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "saved"})
	return nil
}

func (s *server) reviewAccess(r *http.Request) (models.Platform, uint, *identity.Claims, review, error) {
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
	rv, e := s.buildReview(r.Context(), p, c, f, courses, options)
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
	if e = s.enable(r.Context(), p, f, claims.UserID, rv); e != nil {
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
	if e = s.store.ResumeCourseAccess(r.Context(), p.ID, f, claims.UserID, user, r.PathValue("course")); e != nil {
		switch {
		case errors.Is(e, database.ErrCourseNotApproved):
			return fail("course must be approved before resuming")
		case errors.Is(e, database.ErrResidentOutsideFacility):
			return fail("resident is outside facility")
		}
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "pending"})
	return nil
}

func (s *server) handleDismiss(w http.ResponseWriter, r *http.Request) error {
	p, f, claims, e := s.accessScope(r)
	if e != nil {
		return e
	}
	id, ok := pathID(r, "operation")
	if !ok {
		return fail("Invalid operation")
	}
	if e = s.store.DismissCourseOperation(r.Context(), p.ID, f, claims.UserID, id, msgOperationDismissed); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "cancelled"})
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
	if e = s.store.RetryCourseOperation(r.Context(), p.ID, f, claims.UserID, id); e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": "pending"})
	return nil
}
