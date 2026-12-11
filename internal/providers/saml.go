package providers

import (
	"context"
	"errors"
)

// SAMLStudent is the resident a SAML sign-in is for. Course is what they're
// launching, empty when the platform started the sign-in; Courses is every
// course they have on the platform.
type SAMLStudent struct {
	ExternalID string
	FirstName  string
	LastName   string
	Course     string
	Courses    []string
	Options    ProviderOptions
}

// SAMLSubject is who a SAML assertion says the student is to the provider:
// the subject's NameID and the attributes sent with it.
type SAMLSubject struct {
	NameID       string
	NameIDFormat string
	Attributes   []SAMLAttribute
	// RelayState is the course to open after sign-in. SAML limits it to 80
	// bytes; a longer one is dropped and the student lands on the home page.
	RelayState string
}

type SAMLAttribute struct {
	Name   string
	Values []string
}

// SAMLIdentifier is implemented by connectors whose students sign in through
// UnlockEd as a SAML identity provider. The connector decides how the
// provider recognizes the student.
type SAMLIdentifier interface {
	SAMLSubject(SAMLStudent) (SAMLSubject, error)
}

// SAMLPlatformStarted is implemented by connectors whose platform completes
// only sign-ins it started itself (SP-initiated). Launching a course sends
// the student to the platform's launch URL instead of posting an assertion;
// the platform then asks UnlockEd's identity provider who the student is.
type SAMLPlatformStarted interface {
	SAMLIdentifier
	SAMLLaunchURL(entityID string) (string, error)
}

// ErrGrantedAtSignIn is ChangeEnrollmentState's answer when the platform adds
// a course to an existing account only at the student's next sign-in, from
// that sign-in's assertion.
var ErrGrantedAtSignIn = errors.New("the platform adds this course only when the student signs in")

// ErrPlatformRefusedWithdrawal is ChangeEnrollmentState's answer when the
// platform won't take one course away from an account on its own, because
// what the account keeps would hold a course only a sign-in can add.
// Switching the account off can still end it.
var ErrPlatformRefusedWithdrawal = errors.New("the platform won't remove this course while the account keeps one only a sign-in can add")

// OpFindStudent names SignInProvisioning.FindStudent in errors and logs.
const OpFindStudent Operation = "FindStudent"

// SignInProvisioning is implemented by connectors whose platform creates a
// student's account and grants the launched course at their first SAML
// sign-in (just-in-time provisioning). Enrolling creates nothing; the service
// links the account after that sign-in.
type SignInProvisioning interface {
	SAMLIdentifier
	// FindStudent finds the account the platform created for an UnlockEd
	// identity; found is false until the student has signed in.
	FindStudent(ctx context.Context, externalID string) (user User, found bool, err error)
	StudentEnrollments(ctx context.Context, studentID string) ([]Enrollment, error)
	EnrollmentID(studentID, course string) string
}
