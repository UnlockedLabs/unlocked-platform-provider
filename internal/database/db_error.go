package database

import (
	"errors"
	"fmt"
	"net/http"

	"gorm.io/gorm"
)

// DBError is a failed query, with the status and a generic message. A status
// under 500 is the caller's mistake: the handlers word it for the page from
// the named error or the thing not found. Any other is logged and answered
// generically.
type DBError struct {
	Status      int
	Message     string
	InternalErr error
}

func (e DBError) Error() string {
	return fmt.Sprintf("db error: %s", e.InternalErr.Error())
}

func (e DBError) Unwrap() error { return e.InternalErr }

func NewDBError(err error, msg string) DBError {
	dbErr := DBError{Message: msg, InternalErr: err}
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		dbErr.Status = http.StatusBadRequest
	default:
		dbErr.Status = http.StatusInternalServerError
	}
	return dbErr
}

// internalDBError is a failed query where not finding the row can't happen,
// so even that is logged and answered generically.
func internalDBError(err error, table string) DBError {
	return DBError{Status: http.StatusInternalServerError, Message: fmt.Sprintf("error getting %s", table), InternalErr: err}
}

func newGetRecordsDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error getting %s", table))
}

func newCreateDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error creating %s", table))
}

func newUpdateDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error updating %s", table))
}

func newDeleteDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error deleting %s", table))
}

func newNotFoundDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("%s not found", table))
}

func newBadRequestDBError(err error, msg string) DBError {
	return DBError{Status: http.StatusBadRequest, Message: msg, InternalErr: err}
}

// The refusals of the rules package and of the store's own integrity checks,
// each a bad-request DBError. The handlers word them for the page.
var (
	ErrAccountLinkConflict       = errors.New("resident has more than one account link")
	ErrAccountLinkedElsewhere    = errors.New("account linked to another resident")
	ErrAccountLinkChanged        = errors.New("account link changed while ending access")
	ErrAccountLinkUnreconciled   = errors.New("confirmed enrollment has no account link")
	ErrAccountShared             = errors.New("account shared with another resident")
	ErrAccountAlreadyLinked      = errors.New("account already linked to a resident")
	ErrAccountNotCandidate       = errors.New("resident is not one of the account's links")
	ErrResidentHasAccount        = errors.New("resident already has an account on this platform")
	ErrLinkedResidentInUse       = errors.New("another linked resident still has access")
	ErrNonResidentIsLinked       = errors.New("linked account can't be marked not a resident")
	ErrResidentNotLinkable       = errors.New("resident not found at this facility")
	ErrNonResidentMarkAbsent     = errors.New("account isn't marked not a resident")
	ErrNonResidentMarkElsewhere  = errors.New("account was marked at another facility")
	ErrAccountLinksChanged       = errors.New("account's links changed")
	ErrCheckRunning              = errors.New("platform check already running")
	ErrAgreementRequired         = errors.New("allocation has no agreement")
	ErrAgreementOtherPlatform    = errors.New("agreement is not for this platform")
	ErrAgreementMoved            = errors.New("agreement moved to another platform")
	ErrAgreementMissing          = errors.New("allocation's agreement is missing")
	ErrAgreementMismatch         = errors.New("agreement does not match allocation")
	ErrAgreementTermInactive     = errors.New("agreement term not active")
	ErrAgreementHistoryLocked    = errors.New("agreement has seat history")
	ErrAgreementBelowAllocated   = errors.New("agreement quantity below its allocations")
	ErrAgreementExceeded         = errors.New("allocations exceed agreement quantity")
	ErrAllocationHistoryLocked   = errors.New("allocation has seat history")
	ErrAllocationRequired        = errors.New("no enabled allocation for platform and facility")
	ErrAllocationBelowUsed       = errors.New("allocation quantity below seats used")
	ErrApprovalsChanged          = errors.New("approvals changed since review")
	ErrCourseNotApproved         = errors.New("course not approved for facility")
	ErrCoveredFacilityGone       = errors.New("covered facility no longer exists")
	ErrCoveredFacilityAllocated  = errors.New("uncovered facility has allocations")
	ErrDismissCourseWide         = errors.New("course-wide operation can't be dismissed")
	ErrDismissRoleMove           = errors.New("role move can't be dismissed")
	ErrRoleMovePending           = errors.New("resident's enrollments are moving to the restriction role")
	ErrDuplicatePlatform         = errors.New("platform address and account taken")
	ErrEarlierAccessClosing      = errors.New("earlier course access still closing")
	ErrEndingResidentMoved       = errors.New("resident moved while ending access")
	ErrEnforcementEnabled        = errors.New("enforcement already enabled")
	ErrFacilityNotCovered        = errors.New("facility not covered by agreement")
	ErrInvalidDecision           = errors.New("invalid decision")
	ErrLicenseTermInactive       = errors.New("license term not active")
	ErrLockBusy                  = errors.New("lock wait timed out")
	ErrMappingChanged            = errors.New("resident mapping changed")
	ErrNewerPolicyRevision       = errors.New("newer policy revision applying")
	ErrNoActiveSeat              = errors.New("resident has no active seat")
	ErrNoSeatsLeft               = errors.New("no seats left")
	ErrNoSuspendedEnrollment     = errors.New("no confirmed suspended enrollment")
	ErrOperationRetrying         = errors.New("operation already retrying")
	ErrPlatformAndFacility       = errors.New("platform and facility required")
	ErrPlatformOrFacilityMissing = errors.New("platform or facility not found")
	ErrResidentOutsideFacility   = errors.New("resident outside facility")
	ErrRestrictionsChanged       = errors.New("restriction role changed")
	ErrRestrictionsNotApplied    = errors.New("restrictions not applied")
	ErrRestrictionsUnverified    = errors.New("restrictions not verified")
	ErrSAMLEntityIDTaken         = errors.New("SAML entity ID taken")
	ErrSeatEnding                = errors.New("seat still ending")
	ErrSignOnBusy                = errors.New("sign-on setup already running")
	ErrSeatOutsideTerm           = errors.New("seat outside its term")
	ErrSeatsNone                 = errors.New("allocation has no seats")
	ErrSeatsTooMany              = errors.New("seat quantity too large")
	ErrSuperseded                = errors.New("resume superseded")
	ErrTermInvalid               = errors.New("reusable seats need a term")
	ErrTermNotUsed               = errors.New("non-reusable seats have a term")
	ErrAssignmentGone            = errors.New("assignment no longer found")
	// ErrEnrolledThenRefused wraps a refusal made after the platform had
	// enrolled the resident: the enrollment is recorded and queued to close.
	ErrEnrolledThenRefused = errors.New("enrolled at the platform, then refused")
)

// SchoolInUseError refuses moving a facility to another school while its
// residents have access through School.
type SchoolInUseError struct{ School string }

func (e SchoolInUseError) Error() string { return "facility's residents use school " + e.School }
