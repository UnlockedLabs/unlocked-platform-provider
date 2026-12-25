package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

// The page's wording for what the store refuses, as core's handlers word
// their store's errors. A handler whose sentence differs picks its own at
// the call site.

// ruleMessages word the rules the store checks under its locks.
var ruleMessages = map[error]string{
	database.ErrAccountLinkConflict:       "This resident has more than one account link for this platform. Review resident account links before enrolling.",
	database.ErrAccountLinkedElsewhere:    "LMS account link is ambiguous; review resident account links before enrolling",
	database.ErrAccountLinkChanged:        "LMS account link changed; retry ending access",
	database.ErrAccountLinkUnreconciled:   "LMS account link must be reconciled before releasing this seat",
	database.ErrAccountShared:             "Your account on this platform is also linked to another resident. Ask staff to fix the account links.",
	database.ErrAccountAlreadyLinked:      "This account is already linked to a resident. Review again to see it.",
	database.ErrAccountNotCandidate:       "Choose one of the residents this account is linked to",
	database.ErrResidentHasAccount:        "This resident already has an account on this platform",
	database.ErrLinkedResidentInUse:       "Another resident linked to this account still has a seat or a course change on this platform. End their access first, or finish or dismiss the change.",
	database.ErrNonResidentIsLinked:       "This account is linked to a resident, so it can't be marked as not a resident",
	database.ErrResidentNotLinkable:       "Choose an active resident at this facility",
	database.ErrNonResidentMarkAbsent:     "This account isn't marked as not a resident",
	database.ErrNonResidentMarkElsewhere:  "This account was marked as not a resident at another facility. Only staff there can undo it.",
	database.ErrAccountLinksChanged:       "This account's links changed. Review again.",
	database.ErrAgreementRequired:         "Select the agreement that funds this allocation",
	database.ErrAgreementOtherPlatform:    "Choose an agreement for this platform",
	database.ErrAgreementMoved:            "An existing agreement cannot be moved to another platform",
	database.ErrAgreementMissing:          "Agreement record is unavailable",
	database.ErrAgreementMismatch:         "Agreement scope or policy does not match the facility allocation",
	database.ErrAgreementTermInactive:     "The configured agreement term is not active",
	database.ErrAgreementHistoryLocked:    "This agreement has seat history; preserve its customer/contract references, product, verified policy and term",
	database.ErrAgreementBelowAllocated:   "Purchased quantity cannot be smaller than the total facility allocations, including disabled allocations",
	database.ErrAgreementExceeded:         "Facility allocations would exceed the agreement's purchased quantity",
	database.ErrAllocationHistoryLocked:   "This allocation already has seat history; retain its license policy and term",
	database.ErrAllocationRequired:        "Seats must be allocated for this platform and facility",
	database.ErrAllocationBelowUsed:       "Seat quantity cannot be smaller than reserved, active and consumed seats",
	database.ErrApprovalsChanged:          "approvals changed; review again",
	database.ErrAssignmentGone:            "Resident enrollment no longer found in this facility",
	database.ErrCourseNotApproved:         "The course must be approved for this facility",
	database.ErrCoveredFacilityGone:       "A covered facility no longer exists",
	database.ErrCoveredFacilityAllocated:  "Retain facilities that already have allocations under this agreement",
	database.ErrDismissCourseWide:         "A course-wide suspension keeps a withdrawn course checked for new enrollments, so it can't be dismissed. Fix what it reports on the platform, then retry it.",
	database.ErrDismissRoleMove:           "The resident can't open courses until this enrollment is moved to the resident role, so it can't be dismissed. Fix what it reports on the platform, then retry it, or end the resident's access.",
	database.ErrRoleMovePending:           "Your courses on this platform are being updated. Try again in a few minutes.",
	database.ErrDuplicatePlatform:         "A platform for this address and account already exists",
	database.ErrEarlierAccessClosing:      "The resident's earlier access to this course is still closing. Try again once it has ended.",
	database.ErrEndingResidentMoved:       "Resident changed facility; seat closure requires review",
	database.ErrEnforcementEnabled:        "Enforcement is already enabled",
	database.ErrFacilityNotCovered:        "This facility is not covered by the selected agreement",
	database.ErrInvalidDecision:           "invalid decision",
	database.ErrLicenseTermInactive:       "The license term is not active",
	database.ErrLockBusy:                  "Another change for this resident or facility is still running. Try again in a minute.",
	database.ErrMappingChanged:            "Resident mapping changed; review and retry required",
	database.ErrNewerPolicyRevision:       "A newer policy revision is already being applied",
	database.ErrNoActiveSeat:              "This resident has no active seat. Enroll them in the course again instead.",
	database.ErrNoSeatsLeft:               "No seats remain in this facility's allocation",
	database.ErrNoSuspendedEnrollment:     "no confirmed suspended enrollment for this resident",
	database.ErrOperationRetrying:         "This operation is already being retried",
	database.ErrPlatformAndFacility:       "Choose a platform and facility",
	database.ErrPlatformOrFacilityMissing: "Platform or facility not found",
	database.ErrResidentOutsideFacility:   "Resident is outside this facility",
	database.ErrRestrictionsChanged:       "The resident restrictions changed",
	database.ErrRestrictionsNotApplied:    "Apply resident restrictions for this facility on Platform Setup before enrolling residents or opening courses",
	database.ErrRestrictionsUnverified:    "Central office must resolve resident feature restrictions before enrollment or launch",
	database.ErrSAMLEntityIDTaken:         "Another platform already uses that SAML entity ID",
	database.ErrSignOnBusy:                "Resident sign-in is already being set up for this platform. Try again in a minute.",
	database.ErrSeatEnding:                "This resident's access is still closing. Try again once it has ended.",
	database.ErrSeatOutsideTerm:           "The resident's seat is outside its license or agreement term, so access can't be resumed.",
	database.ErrSeatsNone:                 "Assign at least 1 seat to this facility",
	database.ErrSeatsTooMany:              "Seat quantities must be 1,000,000 or fewer",
	database.ErrSuperseded:                "Resume cancelled because course approval or resident access changed",
	database.ErrTermInvalid:               "Reusable seats require a valid license start and end",
	database.ErrTermNotUsed:               "Non-reusable seats do not use a license term",
}

// providerMessages word what a platform refuses for a reason that retrying
// won't change: Essential Education refusing a withdrawal, and Kolibri
// accounts Provider Platforms linked that UnlockEd won't take over.
var providerMessages = map[error]string{
	providers.ErrPlatformRefusedWithdrawal: "Essential Education won't remove this course while the resident has a course only a sign-in can add. End the resident's access, or ask Essential Education to remove the course.",
	providers.ErrAccountNotResidents:       "The Kolibri account linked to this resident by Provider Platforms isn't theirs: its Identifier isn't their UnlockEd user ID, or its username isn't their UnlockEd username. UnlockEd won't use it. Review the account in Kolibri and the resident's account link.",
	providers.ErrAccountNotLinkable:        "This platform account doesn't have exactly one login in the platform's account, so UnlockEd can't sign a resident in as it. Fix its logins on the platform, or mark it as not a resident.",
	providers.ErrAccountNotLearner:         "The Kolibri account linked to this resident by Provider Platforms is an admin, a coach or the service's own account. UnlockEd won't use it. Review the account in Kolibri and the resident's account link.",
}

// msgEndAccessRefused is End access's answer when Essential Education won't
// remove one of the facility's courses on its own, because the account
// would keep a course only a sign-in can add, and the account can't be
// switched off instead. Retrying won't change it until the course is gone.
const msgEndAccessRefused = "Essential Education won't remove this facility's course from the resident's account on its own while the account keeps a course only a sign-in can add. Ask Essential Education to remove the course, then retry. The seat remains assigned."

// msgEndAccessRefusedElsewhere is msgEndAccessRefused when the account isn't
// switched off because another facility still has a course on it.
const msgEndAccessRefusedElsewhere = "Essential Education won't remove this facility's course from the resident's account on its own while the account keeps a course only a sign-in can add, and the account can't be switched off because another facility still has a course on it. Ask Essential Education to remove the course, or end the resident's access at the other facility, then retry. The seat remains assigned."

// accessEndedNote is left on a resident's suspensions and resumes that
// ending their access cancels.
const accessEndedNote = "Cancelled because the resident's platform access ended"

// msgOperationDismissed is left on a failed operation staff dismissed.
const msgOperationDismissed = "Dismissed by staff. The platform was left as it is; check it there if this resident or course still needs changing."

// msgAccountNotReviewed refuses linking or marking an account that isn't
// one of the facility's unmatched accounts.
const msgAccountNotReviewed = "This account isn't one of this facility's unmatched accounts. Review again."

// recordMessages word a store failure on a given thing by its generic
// message: mostly a row that isn't there.
var recordMessages = map[string]string{
	"active resident not found":                  "Choose an active resident at this facility",
	"agreement not found":                        "Agreement not found",
	"allocation not found":                       "Allocation not found",
	"course decision not found":                  "Course policy could not be verified",
	"facility allocation not found":              "Facility allocation not found",
	"facility not found":                         "Facility not found",
	"failed operation not found":                 "Failed operation not found in this facility",
	"launch config not found":                    "Staff must finish configuring platform launch",
	"seat not found":                             "Resident has no assigned seat",
	"sign-on client not found":                   "Client not found",
	"error updating requested course assignment": "Could not save enrollment request",
}

// dbMessage is the page's sentence for de, a DBError under 500 that err
// carries. One with no wording shows its generic message, as core's do.
func dbMessage(err error, de database.DBError) string {
	msg := de.Message
	var school database.SchoolInUseError
	if errors.As(de, &school) {
		msg = "Residents at this facility already have access through school " + school.School + "; their accounts can't move to another school"
	} else if m, ok := recordMessages[de.Message]; ok {
		msg = m
	}
	for rule, m := range ruleMessages {
		if errors.Is(de, rule) {
			msg = m
		}
	}
	if errors.Is(err, database.ErrEnrolledThenRefused) {
		msg = strings.TrimSuffix(msg, ".") + ". The platform enrolled the resident before this changed; that enrollment is recorded and queued to be closed."
	}
	return msg
}

// notFound reports whether err is the store not finding thing, for a
// handler that words it its own way.
func notFound(err error, thing string) bool {
	var de database.DBError
	return errors.As(err, &de) && de.Message == thing+" not found" && de.Status < http.StatusInternalServerError
}

// restrictionsMessage is the message saved with resident restrictions the
// platform has applied.
func restrictionsMessage(r rules.AppliedRestrictions, moving int) string {
	if r.Verified && len(r.Issues) == 0 {
		msg := "LMS resident restrictions verified. New enrollments use the verified restrictions."
		switch {
		case moving == 1:
			msg += " 1 existing enrollment is being moved to the resident role. That resident can't open courses on this platform until it's moved."
		case moving > 1:
			msg += fmt.Sprintf(" %d existing enrollments are being moved to the resident role. Each resident can't open courses on this platform until theirs is moved.", moving)
		}
		return msg
	}
	return strings.Join(r.Issues, " ") + " New enrollment and launch are blocked."
}
