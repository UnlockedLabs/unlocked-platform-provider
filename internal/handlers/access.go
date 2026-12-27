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

// unmatchedAccount is a platform account enrolled here with no single
// resident link: none, or several (Residents). NotResident is set once staff
// marked it not a resident's, and it no longer counts as unresolved.
type unmatchedAccount struct {
	ID          string            `json:"id"`
	Name        string            `json:"name,omitempty"`
	Courses     []string          `json:"courses"`
	Residents   []accountResident `json:"residents"`
	NotResident bool              `json:"not_resident"`
}

type accountResident struct {
	ID         uint   `json:"id"`
	Name       string `json:"name,omitempty"`
	FacilityID uint   `json:"facility_id"`
}

// review is what enabling enforcement would do. Token is a digest of every
// input, so enable can refuse a review that is no longer current.
type review struct {
	Enrollments map[string][]providers.Enrollment `json:"-"`
	Courses     []courseReview                    `json:"courses"`
	Accounts    []unmatchedAccount                `json:"accounts"`
	Token       string                            `json:"token"`
	Affected    int                               `json:"affected"`
	Unresolved  int                               `json:"unresolved"`
	Elsewhere   int                               `json:"unresolved_elsewhere"`

	// The connector and options it was read with, for a change that follows.
	connector providers.Connector
	options   providers.ProviderOptions
}

// has reports whether account is one of the review's unmatched accounts.
func (rv review) has(account string) bool {
	return slices.ContainsFunc(rv.Accounts, func(a unmatchedAccount) bool { return a.ID == account })
}

// buildReview must be given the facility's connector options
// (facilityOptions). It reads the platform with no transaction open.
func (s *server) buildReview(ctx context.Context, p models.Platform, c providers.Connector, facility uint, courses []providers.Course, options providers.ProviderOptions) (review, error) {
	out := review{Courses: []courseReview{}, Accounts: []unmatchedAccount{}, Enrollments: map[string][]providers.Enrollment{}}
	mapping, e := s.store.GetResidentMappings(ctx, p.ID)
	if e != nil {
		return out, e
	}
	marked, e := s.store.GetNonResidentAccounts(ctx, p.ID)
	if e != nil {
		return out, e
	}
	accounts := map[string]int{}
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
			_, isMarked := marked[enrollment.StudentID]
			isMarked = isMarked && len(m) == 0
			if len(m) != 1 {
				here := unresolvedHere(m, facility, approvedElsewhere[course.ID])
				switch {
				case here:
					out.listAccount(accounts, enrollment, course.Name, m, isMarked)
					if !isMarked {
						row.Unresolved++
					}
				case !isMarked:
					row.Elsewhere++
				}
			} else if m[0].FacilityID == facility && decision != "approved" {
				row.Affected++
			}
			digest = append(digest, []any{course.ID, enrollment.ID, enrollment.StudentID, enrollment.State, m, isMarked})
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

// listAccount adds enrollment's account to Accounts, or its course to the
// account already there.
func (rv *review) listAccount(seen map[string]int, enrollment providers.Enrollment, course string, m []models.ResidentMapping, marked bool) {
	if i, ok := seen[enrollment.StudentID]; ok {
		if !slices.Contains(rv.Accounts[i].Courses, course) {
			rv.Accounts[i].Courses = append(rv.Accounts[i].Courses, course)
		}
		return
	}
	a := unmatchedAccount{ID: enrollment.StudentID, Name: enrollment.StudentName, Courses: []string{course}, Residents: []accountResident{}, NotResident: marked}
	for _, r := range m {
		a.Residents = append(a.Residents, accountResident{ID: r.UserID, FacilityID: r.FacilityID})
	}
	seen[enrollment.StudentID] = len(rv.Accounts)
	rv.Accounts = append(rv.Accounts, a)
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
		return fail("resolve unmapped or ambiguous platform enrollments before enabling enforcement")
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
