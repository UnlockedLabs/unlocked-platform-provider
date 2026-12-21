package providers

import (
	"context"
	"errors"
	"fmt"
)

// ErrNotImplemented means the adapter hasn't implemented an operation, not
// that the vendor lacks the feature.
var ErrNotImplemented = errors.New("connector operation not implemented")

// ErrEnrollmentNotFound is ChangeEnrollmentState's answer when the platform no
// longer has the enrollment, such as one removed there.
var ErrEnrollmentNotFound = errors.New("enrollment not found")

// ErrStaffEnrollment is CreateEnrollment's or ChangeEnrollmentState's answer
// when the student also teaches, designs or observes the course there, so the
// student enrollment isn't converted to the resident role (see CONNECTORS.md).
var ErrStaffEnrollment = errors.New("student also has a staff enrollment in the course")

// ErrAccountNotLinkable is CheckLinkableAccount's answer for an account
// without exactly one login the resident could sign in with.
var ErrAccountNotLinkable = errors.New("account has no single login to link")

// ErrPlatformRefusedWithdrawal is ChangeEnrollmentState's answer when the
// platform won't take one course away from an account on its own, because
// what the account keeps would hold a course only a sign-in can add.
// Switching the account off can still end it.
var ErrPlatformRefusedWithdrawal = errors.New("the platform won't remove this course while the account keeps one only a sign-in can add")

// ErrAccountNotResidents is AdoptStudent's answer when the linked account
// doesn't carry the resident's details, and ErrAccountNotLearner when it
// administers or teaches on the platform or is the service's own account.
var (
	ErrAccountNotResidents = errors.New("the linked account doesn't carry the resident's details")
	ErrAccountNotLearner   = errors.New("the linked account isn't a learner account")
)

// Operation names a Connector method.
type Operation string

const (
	OpCheckConfiguration    Operation = "CheckConfiguration"
	OpCreateStudent         Operation = "CreateStudent"
	OpDeactivateStudent     Operation = "DeactivateStudent"
	OpListCourses           Operation = "ListCourses"
	OpListEnrollments       Operation = "ListEnrollments"
	OpCreateEnrollment      Operation = "CreateEnrollment"
	OpChangeEnrollmentState Operation = "ChangeEnrollmentState"
	OpLaunchStudent         Operation = "LaunchStudent"
	OpReadProgress          Operation = "ReadProgress"
	OpApplyRestrictions     Operation = "ApplyRestrictions"
)

func Operations() []Operation {
	return []Operation{
		OpCheckConfiguration, OpCreateStudent, OpDeactivateStudent,
		OpListCourses, OpListEnrollments, OpCreateEnrollment, OpChangeEnrollmentState,
		OpLaunchStudent, OpReadProgress, OpApplyRestrictions,
	}
}

// ReadinessChecks is implemented by connectors that name the setup checks a
// platform must pass before it's ready for residents, including the
// service's own (such as "enabled"). A test missing one needs attention.
type ReadinessChecks interface {
	RequiredChecks() []string
}

// Connector is the provider contract. SupportedOperations reports implemented
// methods only; implementing an interface is not proof of capability.
type Connector interface {
	Descriptor() Descriptor
	SupportedOperations() []Operation
	ConfigurationConnector
	StudentConnector
	CourseConnector
	EnrollmentConnector
	LaunchConnector
	ProgressConnector
	RestrictionConnector
}

type ConfigurationConnector interface {
	CheckConfiguration(context.Context, SetupRequest) ([]SetupCheck, error)
}

type StudentConnector interface {
	CreateStudent(context.Context, StudentRequest) (ProvisionedUser, error)
	DeactivateStudent(context.Context, StudentRef) (OperationResult, error)
}

type CourseConnector interface {
	ListCourses(context.Context, CourseQuery) ([]Course, error)
}

type EnrollmentConnector interface {
	ListEnrollments(context.Context, EnrollmentQuery) ([]Enrollment, error)
	CreateEnrollment(context.Context, EnrollmentRequest) (Enrollment, error)
	ChangeEnrollmentState(context.Context, EnrollmentStateRequest) (Enrollment, error)
}

// StudentEnrollmentLister is implemented by connectors that can list one
// student's enrollments across the platform's courses without reading each
// course, so End access costs a call or two, not one per course.
type StudentEnrollmentLister interface {
	StudentEnrollments(ctx context.Context, studentID string) ([]Enrollment, error)
}

// EnrollmentRoster is implemented by connectors whose ListEnrollments reads
// every student to list one course (Essential Education reads each
// student's details). RosterEnrollments lists every course's enrollments,
// keyed by course ID, in that one pass.
type EnrollmentRoster interface {
	RosterEnrollments(ctx context.Context, r EnrollmentQuery) (map[string][]Enrollment, error)
}

// SuspendRemoves is implemented by connectors whose platform has no suspended
// enrollment: suspending removes the enrollment, so ListEnrollments no longer
// lists it, and ChangeEnrollmentState to "active" creates it again.
// SuspendedEnrollment is the inactive enrollment a resume starts from.
type SuspendRemoves interface {
	SuspendedEnrollment(studentID, courseID string) Enrollment
}

type LaunchConnector interface {
	LaunchStudent(context.Context, LaunchRequest) (LaunchResult, error)
}

type ProgressConnector interface {
	ReadProgress(context.Context, LearningRecordQuery) (LearningProgress, error)
}

// AccountAdopter is implemented by connectors whose platform has accounts
// Provider Platforms created and linked in its own way. Before the service
// first uses such a link, AdoptStudent checks that the account stored is r's
// and takes it over, so the connector's other calls accept it, and returns
// its ID in the form the connector uses.
type AccountAdopter interface {
	AdoptStudent(ctx context.Context, stored string, r StudentRequest) (ProvisionedUser, error)
}

// PasswordSignIn is implemented by connectors whose launches sign the
// student in with a one-time password (LaunchResult.SignIn), so My Learning
// knows to open the sign-in page before the course.
type PasswordSignIn interface {
	SignsInWithPassword()
}

// RestrictionsDrift is implemented by a connector whose restrictions are
// platform-wide settings someone can change on the platform itself (Kolibri's
// sign-in settings). RestrictionsChanged reads them without writing and
// returns what no longer matches what ApplyRestrictions set.
type RestrictionsDrift interface {
	RestrictionsChanged(ctx context.Context) ([]string, error)
}

type RestrictionConnector interface {
	ApplyRestrictions(context.Context, RestrictionRequest) (RestrictionResult, error)
}

func Supports(c Connector, op Operation) bool {
	if c == nil {
		return false
	}
	for _, supported := range c.SupportedOperations() {
		if supported == op {
			return true
		}
	}
	return false
}

// Unimplemented is embedded in provider adapters, which override only the
// operations they've verified. Its errors never include secrets.
type Unimplemented struct{ ProviderID string }

func (u Unimplemented) missing(op Operation) error {
	return fmt.Errorf("%s: %s: %w", u.ProviderID, op, ErrNotImplemented)
}

// UnimplementedError lets an adapter refuse an operation it only partly
// supports.
func (u Unimplemented) UnimplementedError(op Operation) error { return u.missing(op) }

func (u Unimplemented) SupportedOperations() []Operation { return nil }
func (u Unimplemented) CheckConfiguration(context.Context, SetupRequest) ([]SetupCheck, error) {
	return nil, u.missing(OpCheckConfiguration)
}
func (u Unimplemented) CreateStudent(context.Context, StudentRequest) (ProvisionedUser, error) {
	return ProvisionedUser{}, u.missing(OpCreateStudent)
}
func (u Unimplemented) DeactivateStudent(context.Context, StudentRef) (OperationResult, error) {
	return OperationResult{}, u.missing(OpDeactivateStudent)
}
func (u Unimplemented) ListCourses(context.Context, CourseQuery) ([]Course, error) {
	return nil, u.missing(OpListCourses)
}
func (u Unimplemented) ListEnrollments(context.Context, EnrollmentQuery) ([]Enrollment, error) {
	return nil, u.missing(OpListEnrollments)
}
func (u Unimplemented) CreateEnrollment(context.Context, EnrollmentRequest) (Enrollment, error) {
	return Enrollment{}, u.missing(OpCreateEnrollment)
}
func (u Unimplemented) ChangeEnrollmentState(context.Context, EnrollmentStateRequest) (Enrollment, error) {
	return Enrollment{}, u.missing(OpChangeEnrollmentState)
}
func (u Unimplemented) LaunchStudent(context.Context, LaunchRequest) (LaunchResult, error) {
	return LaunchResult{}, u.missing(OpLaunchStudent)
}
func (u Unimplemented) ReadProgress(context.Context, LearningRecordQuery) (LearningProgress, error) {
	return LearningProgress{}, u.missing(OpReadProgress)
}
func (u Unimplemented) ApplyRestrictions(context.Context, RestrictionRequest) (RestrictionResult, error) {
	return RestrictionResult{}, u.missing(OpApplyRestrictions)
}

// AccountLinker is implemented by connectors whose accounts staff may link
// to a resident by hand, such as a student account made at the platform
// before UnlockEd. CheckLinkableAccount refuses an account that isn't only a
// student's, and returns the login a sign-in names.
type AccountLinker interface {
	CheckLinkableAccount(ctx context.Context, studentID string) (LinkableAccount, error)
}

// LinkableAccount is the login of an account AccountLinker accepted.
type LinkableAccount struct {
	LoginID   string
	LoginName string
}
