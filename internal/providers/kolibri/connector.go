package kolibri

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const ID = "kolibri"

const (
	OptionBrowserOrigin = "browser_origin"
)

var operations = []providers.Operation{
	providers.OpCheckConfiguration,
	providers.OpCreateStudent,
	providers.OpListCourses,
	providers.OpListEnrollments,
	providers.OpCreateEnrollment,
	providers.OpChangeEnrollmentState,
	providers.OpLaunchStudent,
	providers.OpReadProgress,
	providers.OpApplyRestrictions,
}

func Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: ID, Name: "Kolibri", Status: providers.StatusAvailable, Operations: append([]providers.Operation{}, operations...)}
}

// Credentials is the service's Kolibri account, stored encrypted as the
// platform's access key. Each deployment's Kolibri has its own; none is
// global.
type Credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// maxCredentials keeps the access key within the platform column's 255
// characters after encryption and base64.
const maxCredentials = 160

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

func parseCredentials(accessKey string) (Credentials, error) {
	var c Credentials
	d := json.NewDecoder(strings.NewReader(accessKey))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.More() || c.Username == "" || c.Password == "" {
		return Credentials{}, errors.New("this platform's Kolibri username and password are missing or unreadable")
	}
	return c, nil
}

// Open uses the platform's account ID as the Kolibri facility.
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

// RequiredChecks are the setup checks the platform must pass before it's
// ready for residents.
func (a *Adapter) RequiredChecks() []string {
	return []string{"enabled", "browser_origin", "connection", "facility_admin", "device_permissions", "kolibri_version", "resident_sign_in"}
}

func (a *Adapter) CheckConfiguration(ctx context.Context, r providers.SetupRequest) ([]providers.SetupCheck, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpCheckConfiguration)
	}
	return a.client.CheckSetup(ctx), nil
}

func (a *Adapter) CreateStudent(ctx context.Context, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	if a.client == nil {
		return providers.ProvisionedUser{}, a.UnimplementedError(providers.OpCreateStudent)
	}
	return a.client.CreateStudent(ctx, r)
}

func (a *Adapter) AdoptStudent(ctx context.Context, stored string, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	if a.client == nil {
		return providers.ProvisionedUser{}, a.UnimplementedError(providers.OpCreateStudent)
	}
	return a.client.AdoptStudent(ctx, stored, r)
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

func (a *Adapter) StudentEnrollments(ctx context.Context, student string) ([]providers.Enrollment, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListEnrollments)
	}
	return a.client.StudentEnrollments(ctx, student)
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

func (a *Adapter) ReadProgress(ctx context.Context, r providers.LearningRecordQuery) (providers.LearningProgress, error) {
	if a.client == nil {
		return providers.LearningProgress{}, a.UnimplementedError(providers.OpReadProgress)
	}
	return a.client.Progress(ctx, r.CourseID, r.StudentID)
}

func (a *Adapter) SuspendedEnrollment(studentID, courseID string) providers.Enrollment {
	return enrollment(courseID, studentID, "inactive")
}

func (a *Adapter) ApplyRestrictions(ctx context.Context, r providers.RestrictionRequest) (providers.RestrictionResult, error) {
	if a.client == nil {
		return providers.RestrictionResult{}, a.UnimplementedError(providers.OpApplyRestrictions)
	}
	return a.client.ApplyRestrictions(ctx, r)
}

func (a *Adapter) RestrictionsChanged(ctx context.Context) ([]string, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpApplyRestrictions)
	}
	s, err := a.client.readSettings(ctx)
	if err != nil {
		return nil, err
	}
	return s.unsafe(), nil
}

func (a *Adapter) LaunchStudent(ctx context.Context, r providers.LaunchRequest) (providers.LaunchResult, error) {
	if a.client == nil {
		return providers.LaunchResult{}, a.UnimplementedError(providers.OpLaunchStudent)
	}
	return a.client.SignInLaunch(ctx, r.Options[OptionBrowserOrigin], r.StudentID, r.CourseID)
}

// SignsInWithPassword marks Kolibri launches as signing the resident in
// with a one-time password.
func (*Adapter) SignsInWithPassword() {}

var (
	_ providers.Connector      = (*Adapter)(nil)
	_ providers.SuspendRemoves = (*Adapter)(nil)
	_ providers.PasswordSignIn = (*Adapter)(nil)
	_ providers.AccountAdopter = (*Adapter)(nil)

	_ providers.RestrictionsDrift = (*Adapter)(nil)
)
