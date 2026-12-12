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
	// Username is the resident's UnlockEd username.
	Username string
	// LoginName is the name of the student's platform login, from
	// SAMLLoginBinder, for connectors that bind logins.
	LoginName string
	FirstName string
	LastName  string
	Course    string
	Courses   []string
	Options   ProviderOptions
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

// SAMLRegistrar is implemented by connectors that register UnlockEd's
// identity provider with the platform themselves (Canvas), instead of an
// administrator entering the platform's SAML settings.
type SAMLRegistrar interface {
	SAMLIdentifier
	RegisterSAML(context.Context, SAMLRegistration) (SAMLRegistered, error)
}

// SAMLRegistration is UnlockEd's identity provider metadata to register.
// ExistingID is the platform's ID for an earlier registration, updated in
// place when it's still there.
type SAMLRegistration struct {
	IdPMetadata string
	// IdPEntityID is UnlockEd's entity ID in IdPMetadata.
	IdPEntityID string
	ExistingID  string
	Options     ProviderOptions
}

// SAMLRegistered is what the platform answers: its ID for the
// registration, which students' logins are bound to, and the platform's own
// SAML settings for UnlockEd to send sign-ins to.
type SAMLRegistered struct {
	ID                  string
	EntityID            string
	ACSURL              string
	SigningCertificates []string
}

// SAMLLoginBinder is implemented by connectors whose students' logins must
// point at the registration from RegisterSAML (Canvas). BindSAMLLogin makes
// the student's login use it, and changes nothing when it already does. It
// returns the login's name, which the sign-in must name (LoginName): the
// UnlockEd username can change after the login was made.
//
// BindSAMLLogins does the same for many students at once, such as every
// linked student when sign-in is set up, so none is left on a sign-in that
// may be removed. Logins left unmoved (Left) are moved at launch.
type SAMLLoginBinder interface {
	BindSAMLLogin(context.Context, SAMLLogin) (string, error)
	BindSAMLLogins(context.Context, []SAMLLogin, ProviderOptions) (SAMLLoginsBound, error)
}

// SAMLLoginsBound counts the logins BindSAMLLogins moved and those it
// couldn't, such as when it ran out of time.
type SAMLLoginsBound struct {
	Moved int `json:"moved"`
	Left  int `json:"left"`
}

// SAMLLogin is the student's platform account and login, and the
// registration (Options) it should use.
type SAMLLogin struct {
	StudentID string
	LoginID   string
	Username  string
	Options   ProviderOptions
}

// ErrGrantedAtSignIn is ChangeEnrollmentState's answer when the platform adds
// a course to an existing account only at the student's next sign-in, from
// that sign-in's assertion.
var ErrGrantedAtSignIn = errors.New("the platform adds this course only when the student signs in")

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
