package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

type courseReview struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Decision   string `json:"decision"`
	Revision   int    `json:"revision"`
	Affected   int    `json:"affected"`
	Unresolved int    `json:"unresolved"`
}

// review is what enabling enforcement would do. Token is a digest of every
// input, so enable can refuse a review that is no longer current.
type review struct {
	Enrollments map[string][]providers.Enrollment `json:"-"`
	Courses     []courseReview                    `json:"courses"`
	Token       string                            `json:"token"`
	Affected    int                               `json:"affected"`
	Unresolved  int                               `json:"unresolved"`
}

// buildReview must be given the facility's connector options
// (facilityOptions). It reads the platform with no transaction open.
func (s *server) buildReview(ctx context.Context, p models.Platform, c providers.Connector, facility uint, courses []providers.Course, options providers.ProviderOptions) (review, error) {
	out := review{Courses: []courseReview{}, Enrollments: map[string][]providers.Enrollment{}}
	mapping, e := s.store.GetResidentMappings(ctx, p.ID)
	if e != nil {
		return out, e
	}
	policies, e := s.store.GetCoursePolicies(ctx, p.ID, facility)
	if e != nil {
		return out, e
	}
	courses = append([]providers.Course{}, courses...)
	sort.Slice(courses, func(i, j int) bool { return courses[i].ID < courses[j].ID })
	digest := []any{p.ID, facility}
	for _, course := range courses {
		policy := policies[course.ID]
		decision := policy.Decision
		if decision == "" {
			decision = "not_reviewed"
		}
		row := courseReview{ID: course.ID, Name: course.Name, Decision: decision, Revision: policy.Revision}
		list, e := c.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: course.ID, Options: options})
		if e != nil {
			return out, providerFailed(providers.OpListEnrollments, e, "Course enrollments could not be verified")
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		out.Enrollments[course.ID] = list
		for _, enrollment := range list {
			if enrollment.State != "active" && enrollment.State != "invited" {
				continue
			}
			m := mapping[enrollment.StudentID]
			if len(m) != 1 {
				row.Unresolved++
			} else if m[0].FacilityID == facility && decision != "approved" {
				row.Affected++
			}
			digest = append(digest, []any{course.ID, enrollment.ID, enrollment.StudentID, enrollment.State, m})
		}
		out.Courses = append(out.Courses, row)
		out.Affected += row.Affected
		out.Unresolved += row.Unresolved
		digest = append(digest, []any{course.ID, decision, policy.Revision})
	}
	raw, _ := json.Marshal(digest)
	sum := sha256.Sum256(raw)
	out.Token = hex.EncodeToString(sum[:])
	return out, nil
}

// enable turns on enforcement from rv, read from the platform beforehand:
// unreviewed courses are withdrawn and suspended, and the reviewed
// enrollments of approved courses are recorded.
func (s *server) enable(ctx context.Context, p models.Platform, facility, actor uint, rv review) error {
	if rv.Unresolved > 0 {
		return fail("resolve unmapped or ambiguous LMS enrollments before enabling enforcement")
	}
	courses := make([]database.ReviewedCourse, 0, len(rv.Courses))
	for _, c := range rv.Courses {
		rc := database.ReviewedCourse{ID: c.ID, Decision: c.Decision, Revision: c.Revision}
		for _, e := range rv.Enrollments[c.ID] {
			rc.Enrollments = append(rc.Enrollments, database.ReviewedEnrollment{ID: e.ID, StudentID: e.StudentID, State: e.State})
		}
		courses = append(courses, rc)
	}
	return s.store.EnableEnforcement(ctx, p.ID, facility, actor, courses)
}
