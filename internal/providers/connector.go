package providers

import (
	"context"
	"errors"
	"fmt"
)

// ErrNotImplemented means the adapter hasn't implemented an operation, not
// that the vendor lacks the feature.
var ErrNotImplemented = errors.New("connector operation not implemented")

// Operation names a Connector method; signed requests are bound to it.
type Operation string

const (
	OpCheckConfiguration    Operation = "CheckConfiguration"
	OpListStudents          Operation = "ListStudents"
	OpCreateStudent         Operation = "CreateStudent"
	OpDeactivateStudent     Operation = "DeactivateStudent"
	OpListCourses           Operation = "ListCourses"
	OpListEnrollments       Operation = "ListEnrollments"
	OpCreateEnrollment      Operation = "CreateEnrollment"
	OpChangeEnrollmentState Operation = "ChangeEnrollmentState"
	OpListSeats             Operation = "ListSeats"
	OpAssignSeat            Operation = "AssignSeat"
	OpReleaseSeat           Operation = "ReleaseSeat"
	OpLaunchStudent         Operation = "LaunchStudent"
	OpReadProgress          Operation = "ReadProgress"
	OpReadGrades            Operation = "ReadGrades"
	OpListCertificates      Operation = "ListCertificates"
	OpDownloadCertificate   Operation = "DownloadCertificate"
	OpApplyRestrictions     Operation = "ApplyRestrictions"
)

func Operations() []Operation {
	return []Operation{
		OpCheckConfiguration, OpListStudents, OpCreateStudent, OpDeactivateStudent,
		OpListCourses, OpListEnrollments, OpCreateEnrollment, OpChangeEnrollmentState,
		OpListSeats, OpAssignSeat, OpReleaseSeat, OpLaunchStudent, OpReadProgress,
		OpReadGrades, OpListCertificates, OpDownloadCertificate, OpApplyRestrictions,
	}
}

// Mutating reports whether an operation can change provider state, so its
// requests need single-use request IDs. Launch counts because providers may
// create sessions or one-time links.
func Mutating(op Operation) bool {
	switch op {
	case OpCreateStudent, OpDeactivateStudent, OpCreateEnrollment, OpChangeEnrollmentState,
		OpAssignSeat, OpReleaseSeat, OpLaunchStudent, OpApplyRestrictions:
		return true
	}
	return false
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
	SeatConnector
	LaunchConnector
	ProgressConnector
	GradeConnector
	CertificateConnector
	RestrictionConnector
}

type ConfigurationConnector interface {
	CheckConfiguration(context.Context, SetupRequest) ([]SetupCheck, error)
}

type StudentConnector interface {
	ListStudents(context.Context, StudentQuery) ([]User, error)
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

// SuspendRemoves is implemented by connectors whose platform has no suspended
// enrollment: suspending removes the enrollment, so ListEnrollments no longer
// lists it, and ChangeEnrollmentState to "active" creates it again.
// SuspendedEnrollment is the inactive enrollment a resume starts from.
type SuspendRemoves interface {
	SuspendedEnrollment(studentID, courseID string) Enrollment
}

type SeatConnector interface {
	ListSeats(context.Context, SeatQuery) ([]Seat, error)
	AssignSeat(context.Context, SeatRequest) (Seat, error)
	ReleaseSeat(context.Context, SeatRequest) (OperationResult, error)
}

type LaunchConnector interface {
	LaunchStudent(context.Context, LaunchRequest) (LaunchResult, error)
}

type ProgressConnector interface {
	ReadProgress(context.Context, LearningRecordQuery) (LearningProgress, error)
}

type GradeConnector interface {
	ReadGrades(context.Context, LearningRecordQuery) ([]Grade, error)
}

type CertificateConnector interface {
	ListCertificates(context.Context, LearningRecordQuery) ([]Certificate, error)
	DownloadCertificate(context.Context, CertificateRequest) (CertificateDocument, error)
}

// PasswordSignIn is implemented by connectors whose launches sign the
// student in with a one-time password (LaunchResult.SignIn). EndSignIn sets
// a new random password nobody is told, so the one a launch used stops
// working; the service calls it shortly after each such launch.
type PasswordSignIn interface {
	EndSignIn(ctx context.Context, studentID string) error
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
func (u Unimplemented) ListStudents(context.Context, StudentQuery) ([]User, error) {
	return nil, u.missing(OpListStudents)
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
func (u Unimplemented) ListSeats(context.Context, SeatQuery) ([]Seat, error) {
	return nil, u.missing(OpListSeats)
}
func (u Unimplemented) AssignSeat(context.Context, SeatRequest) (Seat, error) {
	return Seat{}, u.missing(OpAssignSeat)
}
func (u Unimplemented) ReleaseSeat(context.Context, SeatRequest) (OperationResult, error) {
	return OperationResult{}, u.missing(OpReleaseSeat)
}
func (u Unimplemented) LaunchStudent(context.Context, LaunchRequest) (LaunchResult, error) {
	return LaunchResult{}, u.missing(OpLaunchStudent)
}
func (u Unimplemented) ReadProgress(context.Context, LearningRecordQuery) (LearningProgress, error) {
	return LearningProgress{}, u.missing(OpReadProgress)
}
func (u Unimplemented) ReadGrades(context.Context, LearningRecordQuery) ([]Grade, error) {
	return nil, u.missing(OpReadGrades)
}
func (u Unimplemented) ListCertificates(context.Context, LearningRecordQuery) ([]Certificate, error) {
	return nil, u.missing(OpListCertificates)
}
func (u Unimplemented) DownloadCertificate(context.Context, CertificateRequest) (CertificateDocument, error) {
	return CertificateDocument{}, u.missing(OpDownloadCertificate)
}
func (u Unimplemented) ApplyRestrictions(context.Context, RestrictionRequest) (RestrictionResult, error) {
	return RestrictionResult{}, u.missing(OpApplyRestrictions)
}
