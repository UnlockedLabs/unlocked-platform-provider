package kolibri

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

// ID is Kolibri's provider ID and UnlockEd platform type.
const ID = "kolibri"

const (
	// OptionBrowserOrigin is the resident-facing Kolibri address
	// LaunchStudent sends the browser to (the same option Canvas uses).
	OptionBrowserOrigin = "browser_origin"
	// OptionSignInClientID is this deployment's Kolibri sign-on client, which
	// the setup check expects Kolibri's sign-in to use.
	OptionSignInClientID = "signin_client_id"
	// OptionSignInRedirectURI is where UnlockEd's sign-on returns residents
	// to Kolibri, as registered for that client.
	OptionSignInRedirectURI = "signin_redirect_uri"
)

var operations = []providers.Operation{
	providers.OpCheckConfiguration,
	providers.OpListStudents,
	providers.OpCreateStudent,
	providers.OpListCourses,
	providers.OpListEnrollments,
	providers.OpCreateEnrollment,
	providers.OpChangeEnrollmentState,
	providers.OpLaunchStudent,
	providers.OpApplyRestrictions,
}

// Descriptor is Kolibri's discovery entry.
func Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: ID, Name: "Kolibri", Status: providers.StatusAvailable, Operations: append([]providers.Operation{}, operations...)}
}

// Credentials is the service's Kolibri account as one platform access key.
// Each deployment's Kolibri is its own platform with its own account, stored
// encrypted on that platform; none is global.
type Credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// maxCredentials keeps the encrypted access key within the platform column
// (255 characters after encryption and base64).
const maxCredentials = 160

// Encode returns the access key to store for c.
func (c Credentials) Encode() (string, error) {
	c.Username = strings.TrimSpace(c.Username)
	if c.Username == "" || c.Password == "" || strings.ContainsAny(c.Username+c.Password, "\r\n") {
		return "", errors.New("Enter the service's Kolibri username and password")
	}
	raw, _ := json.Marshal(c)
	if len(raw) > maxCredentials {
		return "", errors.New("The Kolibri username and password are too long")
	}
	return string(raw), nil
}

// parseCredentials reads an access key Encode produced. Errors never repeat
// it.
func parseCredentials(accessKey string) (Credentials, error) {
	var c Credentials
	d := json.NewDecoder(strings.NewReader(accessKey))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.More() || c.Username == "" || c.Password == "" {
		return Credentials{}, errors.New("this platform's Kolibri username and password are missing or unreadable")
	}
	return c, nil
}

// Open is the registry factory: the platform's Kolibri, the service's
// account, and the facility (the platform's account ID).
func Open(conn providers.Connection, transport http.RoundTripper) (providers.Connector, error) {
	creds, err := parseCredentials(conn.AccessKey)
	if err != nil {
		return nil, err
	}
	c, err := NewClient(conn.BaseURL, creds.Username, creds.Password, conn.AccountID, transport)
	if err != nil {
		return nil, err
	}
	return NewAdapter(c), nil
}

// Adapter exposes the Kolibri client through the common contract. Every
// operation it doesn't override returns providers.ErrNotImplemented.
type Adapter struct {
	providers.Unimplemented
	client *Client
}

func NewAdapter(client *Client) *Adapter {
	return &Adapter{Unimplemented: providers.Unimplemented{ProviderID: ID}, client: client}
}

func (*Adapter) Descriptor() providers.Descriptor { return Descriptor() }

func (a *Adapter) SupportedOperations() []providers.Operation {
	if a.client == nil {
		return nil
	}
	return append([]providers.Operation{}, operations...)
}

func (a *Adapter) CheckConfiguration(ctx context.Context, r providers.SetupRequest) ([]providers.SetupCheck, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpCheckConfiguration)
	}
	return a.client.CheckSetup(ctx, r.Options[OptionSignInClientID], r.Options[OptionSignInRedirectURI]), nil
}

// ListStudents finds the account UnlockEd created for one resident.
func (a *Adapter) ListStudents(ctx context.Context, r providers.StudentQuery) ([]providers.User, error) {
	if a.client == nil || r.ExternalID == "" {
		return nil, a.UnimplementedError(providers.OpListStudents)
	}
	u, found, err := a.client.StudentByIdentity(ctx, r.ExternalID)
	if err != nil || !found {
		return []providers.User{}, err
	}
	return []providers.User{u}, nil
}

func (a *Adapter) CreateStudent(ctx context.Context, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	if a.client == nil {
		return providers.ProvisionedUser{}, a.UnimplementedError(providers.OpCreateStudent)
	}
	return a.client.CreateStudent(ctx, r)
}

func (a *Adapter) ListCourses(ctx context.Context, _ providers.CourseQuery) ([]providers.Course, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListCourses)
	}
	return a.client.Classes(ctx)
}

func (a *Adapter) ListEnrollments(ctx context.Context, r providers.EnrollmentQuery) ([]providers.Enrollment, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListEnrollments)
	}
	return a.client.Enrollments(ctx, r.CourseID)
}

func (a *Adapter) CreateEnrollment(ctx context.Context, r providers.EnrollmentRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpCreateEnrollment)
	}
	return a.client.Enroll(ctx, r.CourseID, r.StudentID)
}

func (a *Adapter) ChangeEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpChangeEnrollmentState)
	}
	return a.client.SetEnrollmentState(ctx, r)
}

// SuspendedEnrollment is a removed class membership, which resuming adds
// back. Kolibri has no suspended membership.
func (a *Adapter) SuspendedEnrollment(studentID, courseID string) providers.Enrollment {
	return enrollment(courseID, studentID, "inactive")
}

func (a *Adapter) ApplyRestrictions(ctx context.Context, r providers.RestrictionRequest) (providers.RestrictionResult, error) {
	if a.client == nil {
		return providers.RestrictionResult{}, a.UnimplementedError(providers.OpApplyRestrictions)
	}
	return a.client.ApplyRestrictions(ctx, r)
}

// LaunchStudent sends the resident through UnlockEd's sign-on into the
// class. It makes no Kolibri request: the sign-in add-on signs the resident
// in to their own account.
func (a *Adapter) LaunchStudent(_ context.Context, r providers.LaunchRequest) (providers.LaunchResult, error) {
	if a.client == nil {
		return providers.LaunchResult{}, a.UnimplementedError(providers.OpLaunchStudent)
	}
	target, err := LaunchURL(r.Options[OptionBrowserOrigin], r.CourseID)
	return providers.LaunchResult{URL: target}, err
}

// LaunchURL is the add-on's sign-in address on Kolibri's browser address,
// returning to the class's page in Learn (or Learn's home without a class).
func LaunchURL(origin, class string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("Kolibri's browser address isn't set")
	}
	next := "/learn/#/home"
	if class != "" {
		if !kolibriID.MatchString(class) {
			return "", errors.New("Invalid class")
		}
		// Kolibri 0.19 serves a learner's class under Learn's home; an
		// unknown route falls back to home.
		next = "/learn/#/home/classes/" + class
	}
	return u.Scheme + "://" + u.Host + "/oidcauthenticate/?" + url.Values{"next": {next}}.Encode(), nil
}

var (
	_ providers.Connector      = (*Adapter)(nil)
	_ providers.SuspendRemoves = (*Adapter)(nil)
)
