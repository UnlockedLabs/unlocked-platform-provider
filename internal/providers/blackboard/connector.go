package blackboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

// ID is the provider ID Blackboard Learn will register under. It will also be
// UnlockEd's platform type.
const ID = "blackboard"

// operations is what this adapter implements so far: reads, creating
// students, and enrolling, suspending and resuming them. Student sign-in and
// launch come next.
var operations = []providers.Operation{
	providers.OpCheckConfiguration,
	providers.OpListStudents,
	providers.OpCreateStudent,
	providers.OpListCourses,
	providers.OpListEnrollments,
	providers.OpCreateEnrollment,
	providers.OpChangeEnrollmentState,
}

// Descriptor is Blackboard Learn's discovery entry. The adapter isn't
// registered until it's verified against a Learn site.
func Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: ID, Name: "Blackboard Learn", Status: providers.StatusNotEnabled, Operations: append([]providers.Operation{}, operations...)}
}

// Adapter exposes the Learn client through the common contract. Every
// operation it doesn't override returns providers.ErrNotImplemented.
type Adapter struct {
	providers.Unimplemented
	client *Client
}

// Credentials is the application key and secret as one platform access key.
// Each state's Learn site is its own platform with its own pair, stored
// encrypted on that platform like any other access key; none is global.
type Credentials struct {
	Key    string `json:"key"`
	Secret string `json:"secret"`
}

// maxCredentials keeps the encrypted access key within the platform column
// (255 characters after encryption and base64).
const maxCredentials = 160

// Encode returns the access key to store for c.
func (c Credentials) Encode() (string, error) {
	c.Key, c.Secret = strings.TrimSpace(c.Key), strings.TrimSpace(c.Secret)
	if c.Key == "" || c.Secret == "" || strings.ContainsAny(c.Key+c.Secret, "\r\n") {
		return "", errors.New("Enter the Blackboard application key and secret")
	}
	raw, _ := json.Marshal(c)
	if len(raw) > maxCredentials {
		return "", errors.New("The Blackboard application key and secret are too long")
	}
	return string(raw), nil
}

// parseCredentials reads an access key Encode produced. Errors never repeat
// it.
func parseCredentials(accessKey string) (Credentials, error) {
	var c Credentials
	d := json.NewDecoder(strings.NewReader(accessKey))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.More() || c.Key == "" || c.Secret == "" {
		return Credentials{}, errors.New("this platform's Blackboard application key and secret are missing or unreadable")
	}
	return c, nil
}

// Open is the registry factory: the platform's Learn site and its own
// application key and secret.
func Open(conn providers.Connection, transport http.RoundTripper) (providers.Connector, error) {
	creds, err := parseCredentials(conn.AccessKey)
	if err != nil {
		return nil, err
	}
	c, err := NewClient(conn.BaseURL, creds.Key, creds.Secret, transport)
	if err != nil {
		return nil, err
	}
	return NewAdapter(c), nil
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

func (a *Adapter) CheckConfiguration(ctx context.Context, _ providers.SetupRequest) ([]providers.SetupCheck, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpCheckConfiguration)
	}
	return a.client.CheckSetup(ctx), nil
}

// ListStudents finds the account UnlockEd created for one resident, by
// identity. Learn has no site-wide student role to list by, so an unfiltered
// listing isn't offered.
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

// CreateStudent returns the resident's Learn account, creating it if needed.
func (a *Adapter) CreateStudent(ctx context.Context, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	if a.client == nil {
		return providers.ProvisionedUser{}, a.UnimplementedError(providers.OpCreateStudent)
	}
	return a.client.CreateStudent(ctx, r)
}

// CreateEnrollment makes the student an available member of the course.
func (a *Adapter) CreateEnrollment(ctx context.Context, r providers.EnrollmentRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpCreateEnrollment)
	}
	return a.client.Enroll(ctx, r.CourseID, r.StudentID)
}

// ChangeEnrollmentState suspends or resumes a student membership.
func (a *Adapter) ChangeEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpChangeEnrollmentState)
	}
	return a.client.SetEnrollmentState(ctx, r)
}

// ListCourses lists the site's courses, without organizations or disabled
// courses.
func (a *Adapter) ListCourses(ctx context.Context, _ providers.CourseQuery) ([]providers.Course, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListCourses)
	}
	return a.client.Courses(ctx)
}

// ListEnrollments lists a course's student memberships.
func (a *Adapter) ListEnrollments(ctx context.Context, r providers.EnrollmentQuery) ([]providers.Enrollment, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListEnrollments)
	}
	return a.client.Memberships(ctx, r.CourseID)
}

var _ providers.Connector = (*Adapter)(nil)
