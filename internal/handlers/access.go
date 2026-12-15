package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

// courseReview's Unresolved are the unmapped or ambiguous enrollments that
// block enabling enforcement here; Elsewhere are those that may be another
// facility's, listed but not blocking (see unresolvedHere).
type courseReview struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Decision   string `json:"decision"`
	Revision   int    `json:"revision"`
	Affected   int    `json:"affected"`
	Unresolved int    `json:"unresolved"`
	Elsewhere  int    `json:"unresolved_elsewhere"`
}

// review is what enabling enforcement would do. Token is a digest of every
// input, so enable can refuse a review that is no longer current.
type review struct {
	Enrollments map[string][]providers.Enrollment `json:"-"`
	Courses     []courseReview                    `json:"courses"`
	Token       string                            `json:"token"`
	Affected    int                               `json:"affected"`
	Unresolved  int                               `json:"unresolved"`
	Elsewhere   int                               `json:"unresolved_elsewhere"`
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
	approvedElsewhere, e := s.store.GetCoursesApprovedElsewhere(ctx, p.ID, facility)
	if e != nil {
		return out, e
	}
	// Where listing one course reads every student, one pass lists them all.
	var roster map[string][]providers.Enrollment
	if r, ok := c.(providers.EnrollmentRoster); ok && len(courses) > 0 {
		if roster, e = r.RosterEnrollments(ctx, providers.EnrollmentQuery{Options: options}); e != nil {
			return out, providerFailed(providers.OpListEnrollments, e, "Course enrollments could not be verified")
		}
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
		list := append([]providers.Enrollment{}, roster[course.ID]...)
		if roster == nil {
			if list, e = c.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: course.ID, Options: options}); e != nil {
				return out, providerFailed(providers.OpListEnrollments, e, "Course enrollments could not be verified")
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		out.Enrollments[course.ID] = list
		for _, enrollment := range list {
			if enrollment.State != "active" && enrollment.State != "invited" {
				continue
			}
			m := mapping[enrollment.StudentID]
			if len(m) != 1 {
				if unresolvedHere(m, facility, approvedElsewhere[course.ID]) {
					row.Unresolved++
				} else {
					row.Elsewhere++
				}
			} else if m[0].FacilityID == facility && decision != "approved" {
				row.Affected++
			}
			digest = append(digest, []any{course.ID, enrollment.ID, enrollment.StudentID, enrollment.State, m})
		}
		out.Courses = append(out.Courses, row)
		out.Affected += row.Affected
		out.Unresolved += row.Unresolved
		out.Elsewhere += row.Elsewhere
		digest = append(digest, []any{course.ID, decision, policy.Revision, approvedElsewhere[course.ID]})
	}
	raw, _ := json.Marshal(digest)
	sum := sha256.Sum256(raw)
	out.Token = hex.EncodeToString(sum[:])
	return out, nil
}

// unresolvedHere reports whether an unmapped or ambiguous enrollment blocks
// enabling enforcement at facility, as the worker scopes them to an
// operation's facility. An ambiguous one, linked to several residents, is
// the facility's when one of them is there, or when none is at any facility.
// An unmapped one can be told apart only by its course: it may be another
// facility's when another facility approves the course, and otherwise it
// blocks, as it always did with one facility.
func unresolvedHere(m []models.ResidentMapping, facility uint, approvedElsewhere bool) bool {
	if len(m) == 0 {
		return !approvedElsewhere
	}
	return !slices.ContainsFunc(m, func(r models.ResidentMapping) bool { return r.FacilityID != 0 }) ||
		slices.ContainsFunc(m, func(r models.ResidentMapping) bool { return r.FacilityID == facility })
}

// enable turns on enforcement from rv, read from the platform beforehand:
// unreviewed courses are withdrawn and suspended, and the reviewed
// enrollments of approved courses are recorded.
func (s *server) enable(ctx context.Context, p models.Platform, facility, actor uint, rv review) error {
	if rv.Unresolved > 0 {
		return fail("resolve unmapped or ambiguous LMS enrollments before enabling enforcement")
	}
	courses := make([]rules.ReviewedCourse, 0, len(rv.Courses))
	for _, c := range rv.Courses {
		rc := rules.ReviewedCourse{ID: c.ID, Decision: c.Decision, Revision: c.Revision}
		for _, e := range rv.Enrollments[c.ID] {
			rc.Enrollments = append(rc.Enrollments, rules.ReviewedEnrollment{ID: e.ID, StudentID: e.StudentID, State: e.State})
		}
		courses = append(courses, rc)
	}
	return rules.EnableEnforcement(ctx, s.store, p.ID, facility, actor, courses)
}
