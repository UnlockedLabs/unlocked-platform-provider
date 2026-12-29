package rules

import (
	"context"
	"slices"
	"strings"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// MaxSeats bounds seat quantities, well inside the integer columns, so a
// mistyped number is refused rather than failing the save.
const MaxSeats = 1_000_000

// restrictedPlatformTypes are the platform types whose connector applies
// resident restrictions. Their residents can't be enrolled or launch until the
// facility's restrictions are applied and verified: Kolibri's own defaults let
// a learner sign in with a username alone.
var restrictedPlatformTypes = map[providerplatforms.ProviderType]bool{
	providerplatforms.CanvasOSS:   true,
	providerplatforms.CanvasCloud: true,
	providerplatforms.Kolibri:     true,
}

// restrictionRole returns the verified restriction reference for the
// platform at the institution. A saved policy that isn't verified blocks
// enrollment and launch, and so does a missing one on a platform whose
// connector applies restrictions.
func restrictionRole(q *database.Queries, provider, facility uint) (string, error) {
	p, found, err := q.ResidentPolicyAt(provider, facility)
	if err != nil {
		return "", err
	}
	if !found {
		t, err := q.PlatformType(provider)
		if err != nil {
			return "", err
		}
		if restrictedPlatformTypes[t] {
			return "", database.Refuse(database.ErrRestrictionsNotApplied)
		}
		return "", nil
	}
	if p.Status != "verified" {
		return "", database.Refuse(database.ErrRestrictionsUnverified)
	}
	return p.RoleID, nil
}

// RestrictionRole is restrictionRole outside a transaction, for launch and
// the pages that say whether enrollment is paused.
func RestrictionRole(ctx context.Context, db *database.DB, provider, facility uint) (string, error) {
	return restrictionRole(db.Read(ctx), provider, facility)
}

// checkSubscription checks an allocation's subscription record as central
// office entered and attested it: scope, policy and dates, against today at
// the allocation's facility. Nothing here validates the vendor entitlement
// itself.
func checkSubscription(q *database.Queries, a models.Allocation, today models.Date) error {
	if a.SubscriptionID == nil {
		return nil
	}
	sub, found, err := q.Subscription(*a.SubscriptionID)
	if err != nil {
		return err
	}
	if !found {
		return database.Refuse(database.ErrAgreementMissing)
	}
	covered, err := q.SubscriptionCovers(sub.ID, a.FacilityID)
	if err != nil {
		return err
	}
	if sub.ProviderID != a.ProviderID || !covered || sub.Policy != a.Policy {
		return database.Refuse(database.ErrAgreementMismatch)
	}
	if !models.InTerm(sub.StartsAt, sub.EndsAt, today) {
		return database.Refuse(database.ErrAgreementTermInactive)
	}
	return nil
}

// CheckAllocationSubscription is checkSubscription outside a transaction, on
// today at the allocation's facility.
func CheckAllocationSubscription(ctx context.Context, db *database.DB, a models.Allocation) error {
	q := db.Read(ctx)
	today, err := facilityToday(q, a.FacilityID)
	if err != nil {
		return err
	}
	return checkSubscription(q, a, today)
}

// checkResumeSeat refuses resuming the resident's access on their seat,
// with ErrNoActiveSeat or ErrSeatOutsideTerm: a platform with seat
// allocations needs the resident's active seat, on an enabled allocation,
// within the allocation's and its agreement's terms on today at the
// facility.
func checkResumeSeat(q *database.Queries, provider, facility, user uint) error {
	allocations, err := q.CountAllocations(provider, facility)
	if err != nil || allocations == 0 {
		return err
	}
	seated, err := q.ActiveSeatAllocations(provider, facility, user)
	if err != nil {
		return err
	}
	if len(seated) != 1 {
		return database.Refuse(database.ErrNoActiveSeat)
	}
	a := seated[0]
	today, err := facilityToday(q, facility)
	if err != nil {
		return err
	}
	term := models.Term{AllocationStarts: a.StartsAt, AllocationEnds: a.EndsAt, SubscriptionID: a.SubscriptionID}
	if a.SubscriptionID != nil {
		sub, found, err := q.Subscription(*a.SubscriptionID)
		if err != nil {
			return err
		}
		term.SubscriptionFound, term.SubscriptionStarts, term.SubscriptionEnds = found, sub.StartsAt, sub.EndsAt
	}
	if !TermOpen(term, today) {
		return database.Refuse(database.ErrSeatOutsideTerm)
	}
	return nil
}

// TermOpen reports whether access through an allocation is current on
// today, the facility's day: within the allocation's term, if it has one,
// and its agreement's dates, if it has an agreement.
func TermOpen(t models.Term, today models.Date) bool {
	if t.AllocationStarts != nil && !models.InTerm(t.AllocationStarts, t.AllocationEnds, today) {
		return false
	}
	return t.SubscriptionID == nil || t.SubscriptionFound && models.InTerm(t.SubscriptionStarts, t.SubscriptionEnds, today)
}

// MyLearningCourses lists the resident's current courses on today, the
// facility's day.
func MyLearningCourses(ctx context.Context, db *database.DB, user, facility uint, today models.Date) ([]models.ResidentCourse, error) {
	rows, err := db.GetMyLearningCourses(ctx, user, facility)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(r models.ResidentCourse) bool { return !TermOpen(r.Term, today) }), nil
}

// ResidentCourses lists the resident's current courses at the platform on
// today, by the rule My Learning lists by.
func ResidentCourses(ctx context.Context, db *database.DB, provider, facility, user uint, today models.Date) ([]string, error) {
	rows, err := db.GetResidentCourses(ctx, provider, facility, user)
	if err != nil {
		return nil, err
	}
	courses := []string{}
	for _, r := range rows {
		if TermOpen(r.Term, today) {
			courses = append(courses, r.CourseID)
		}
	}
	return courses, nil
}

// ResidentHasCourse reports whether the resident has current, approved,
// seated access to the course on today.
func ResidentHasCourse(ctx context.Context, db *database.DB, provider, facility, user uint, course string, today models.Date) (bool, error) {
	courses, err := ResidentCourses(ctx, db, provider, facility, user, today)
	return slices.Contains(courses, course), err
}

// ApprovedCourses lists the courses approved at the institution on an
// enabled allocation within its term and its agreement's dates on today,
// the facility's day, each once.
func ApprovedCourses(ctx context.Context, db *database.DB, facility uint, today models.Date) ([]models.ApprovedCourse, error) {
	rows, err := db.GetApprovedCourses(ctx, facility)
	if err != nil {
		return nil, err
	}
	out := []models.ApprovedCourse{}
	for _, r := range rows {
		if !TermOpen(r.Term, today) {
			continue
		}
		if n := len(out); n > 0 && out[n-1].ProviderID == r.ProviderID && out[n-1].CourseID == r.CourseID {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// validateAllocation checks an allocation's seats and the term its policy
// needs.
func validateAllocation(a models.Allocation) error {
	if a.ProviderID == 0 || a.FacilityID == 0 {
		return database.Refuse(database.ErrPlatformAndFacility)
	}
	// A covered institution's allocation must give it seats; uncheck
	// "available" to pause an institution instead of zeroing its seats.
	if a.Quantity < 1 {
		return database.Refuse(database.ErrSeatsNone)
	}
	if a.Quantity > MaxSeats {
		return database.Refuse(database.ErrSeatsTooMany)
	}
	if a.Policy == "non_reusable" || a.Policy == "unverified" {
		if a.StartsAt != nil || a.EndsAt != nil {
			return database.Refuse(database.ErrTermNotUsed)
		}
		return nil
	}
	if a.Policy != "term_reusable" || a.StartsAt == nil || a.EndsAt == nil || !a.EndsAt.After(a.StartsAt.Time) {
		return database.Refuse(database.ErrTermInvalid)
	}
	return nil
}

// HistoryLocked reports whether editing an agreement from saved to in
// changes what its seat history depends on: a recorded customer or contract
// reference, the product, or a verified policy and its term. Save and Test
// setup both use it, on input trimmed and defaulted as save does.
func HistoryLocked(saved, in models.Subscription) bool {
	policy := in.Policy
	if policy == "" {
		policy = "unverified"
	}
	changed := func(old, next string) bool { return old != strings.TrimSpace(next) }
	return (saved.CustomerReference != "" && changed(saved.CustomerReference, in.CustomerReference)) ||
		(saved.ContractReference != "" && changed(saved.ContractReference, in.ContractReference)) ||
		changed(saved.Product, in.Product) ||
		(saved.Policy != "unverified" && (saved.Policy != policy || !models.SameDate(saved.StartsAt, in.StartsAt) || !models.SameDate(saved.EndsAt, in.EndsAt)))
}
