package providers

import "context"

// SAMLStudent is the resident a SAML sign-in is for. ExternalID is
// UnlockEd's stable identifier for the student (their identity ID); Course
// is what they're launching, or empty when the platform started the sign-in
// (a connector that can't sign a student in without a course returns an
// error). Options carries the facility's connector
// options, including OrgUnitOption.
type SAMLStudent struct {
	ExternalID string
	FirstName  string
	LastName   string
	Course     string
	Options    ProviderOptions
}

// SAMLSubject is who a SAML assertion says the student is to the provider:
// the subject's NameID and the attributes sent with it.
type SAMLSubject struct {
	NameID       string
	NameIDFormat string
	// Attributes are sent in this order, each with its values.
	Attributes []SAMLAttribute
	// RelayState is where the platform should take the student after
	// signing in (the course), for platforms that honor it. SAML limits it
	// to 80 bytes. Empty leaves it to the platform.
	RelayState string
}

type SAMLAttribute struct {
	Name   string
	Values []string
}

// SAMLIdentifier is implemented by connectors whose students sign in through
// UnlockEd as a SAML identity provider. The service signs and sends the
// assertion; the connector decides how the provider recognizes the student.
type SAMLIdentifier interface {
	SAMLSubject(SAMLStudent) (SAMLSubject, error)
}

// SignInProvisioning is implemented by connectors whose platform creates a
// student's account, and grants the course they launch, the first time they
// sign in through UnlockEd (SAML just-in-time provisioning). Enrolling such a
// student creates nothing at the platform: the course waits for the first
// sign-in, and the service then links the account the platform created.
// Courses are removed, and restored for an existing account, with
// ChangeEnrollmentState.
type SignInProvisioning interface {
	SAMLIdentifier
	// FindStudent finds the account the platform created for an UnlockEd
	// identity (SAMLStudent.ExternalID). found is false until the student
	// has signed in.
	FindStudent(ctx context.Context, externalID string) (user User, found bool, err error)
	// StudentEnrollments lists one student's enrollments.
	StudentEnrollments(ctx context.Context, studentID string) ([]Enrollment, error)
	// EnrollmentID is the ID ListEnrollments and StudentEnrollments give a
	// student's enrollment in a course.
	EnrollmentID(studentID, course string) string
}
