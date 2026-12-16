package canvas

import (
	"context"
	"net/http"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const ID = "canvas"

const (
	// OptionAuthenticationProviderID is the account's SAML authentication
	// provider for UnlockEd (RegisterSAML), which residents' logins are bound
	// to.
	OptionAuthenticationProviderID = "authentication_provider_id"
	// OptionBrowserOrigin is the resident-facing Canvas address, which may
	// differ from the API address. Canvas receives sign-ins there.
	OptionBrowserOrigin = "browser_origin"
	// OptionRestrictionReference is the resident role, an ApplyRestrictions
	// Reference, that CreateEnrollment enrolls under and that
	// ChangeEnrollmentState makes an enrollment active under.
	OptionRestrictionReference = "restriction_reference"
	// OptionIdPEntityID is UnlockEd's SAML entity ID now, which the setup
	// check compares with the one Canvas's sign-in provider expects.
	OptionIdPEntityID = "idp_entity_id"
)

var operations = []providers.Operation{
	providers.OpCheckConfiguration,
	providers.OpCreateStudent,
	providers.OpListCourses,
	providers.OpListEnrollments,
	providers.OpCreateEnrollment,
	providers.OpChangeEnrollmentState,
	providers.OpReadProgress,
	providers.OpApplyRestrictions,
}

func Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: ID, Name: "Canvas", Status: providers.StatusAvailable, Operations: append([]providers.Operation{}, operations...)}
}

type Adapter struct {
	providers.Unimplemented
	client *Client
}

func Open(conn providers.Connection, transport http.RoundTripper) (providers.Connector, error) {
	c, err := NewClient(conn.BaseURL, conn.AccessKey, conn.AccountID, transport)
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

// RequiredChecks are the setup checks the platform must pass before it's
// ready for residents.
func (a *Adapter) RequiredChecks() []string {
	return []string{"enabled", "sso_registration", "browser_origin", "account", "courses", "permissions", "sign_in_provider", "invite_tools"}
}

func (a *Adapter) CheckConfiguration(ctx context.Context, r providers.SetupRequest) ([]providers.SetupCheck, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpCheckConfiguration)
	}
	return a.client.CheckSetup(ctx, r.Options[OptionAuthenticationProviderID], r.Options[OptionIdPEntityID]), nil
}

func (a *Adapter) CreateStudent(ctx context.Context, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	if a.client == nil {
		return providers.ProvisionedUser{}, a.UnimplementedError(providers.OpCreateStudent)
	}
	return a.client.Provision(ctx, r.ExternalID, r.DisplayName, r.Username, r.Options[OptionAuthenticationProviderID])
}

func (a *Adapter) CreateEnrollment(ctx context.Context, r providers.EnrollmentRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpCreateEnrollment)
	}
	return a.client.EnrollResident(ctx, r.CourseID, r.StudentID, r.Options[OptionRestrictionReference])
}

func (a *Adapter) ChangeEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpChangeEnrollmentState)
	}
	return a.client.SetEnrollmentState(ctx, r.CourseID, r.EnrollmentID, r.StudentID, r.State, r.Options[OptionRestrictionReference])
}

func (a *Adapter) ApplyRestrictions(ctx context.Context, r providers.RestrictionRequest) (providers.RestrictionResult, error) {
	if a.client == nil {
		return providers.RestrictionResult{}, a.UnimplementedError(providers.OpApplyRestrictions)
	}
	return a.client.ApplyRestrictions(ctx, r)
}

func (a *Adapter) ListCourses(ctx context.Context, _ providers.CourseQuery) ([]providers.Course, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListCourses)
	}
	return a.client.PublishedCourses(ctx)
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

func (a *Adapter) ReadProgress(ctx context.Context, r providers.LearningRecordQuery) (providers.LearningProgress, error) {
	if a.client == nil {
		return providers.LearningProgress{}, a.UnimplementedError(providers.OpReadProgress)
	}
	v, err := a.client.Progress(ctx, r.CourseID, r.StudentID)
	if err != nil {
		return providers.LearningProgress{}, err
	}
	result := providers.LearningProgress{Available: v.Available}
	if v.Available {
		result.Completed = &v.Completed
		result.Total = &v.Total
	}
	return result, nil
}

var (
	_ providers.Connector       = (*Adapter)(nil)
	_ providers.SAMLRegistrar   = (*Adapter)(nil)
	_ providers.SAMLLoginBinder = (*Adapter)(nil)
)
