package essentialed

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// ID is the provider ID and also UnlockEd's platform type.
const ID = "essential_ed"

// operations omits CreateStudent and CreateEnrollment: a student's first SAML
// sign-in creates their account with the launched product
// (providers.SignInProvisioning).
var operations = []providers.Operation{
	providers.OpCheckConfiguration,
	providers.OpListCourses,
	providers.OpListEnrollments,
	providers.OpChangeEnrollmentState,
	providers.OpReadProgress,
	providers.OpDeactivateStudent,
}

func Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: ID, Name: "Essential Education", Status: providers.StatusAvailable, Operations: append([]providers.Operation{}, operations...)}
}

type Adapter struct {
	providers.Unimplemented
	client *Client
}

// Open ignores the account ID: the API token decides which district's records
// are visible.
func Open(conn providers.Connection, transport http.RoundTripper) (providers.Connector, error) {
	c, err := NewClient(conn.BaseURL, conn.AccessKey, transport)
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
	return []string{"enabled", "sso_registration", "schools", "users"}
}

func (a *Adapter) CheckConfiguration(ctx context.Context, r providers.SetupRequest) ([]providers.SetupCheck, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpCheckConfiguration)
	}
	schools := []string{}
	for _, id := range strings.Split(r.Options[providers.MappedOrgUnitsOption], ",") {
		if positiveID.MatchString(id) {
			schools = append(schools, id)
		}
	}
	return a.client.CheckSetup(ctx, schools), nil
}

func (a *Adapter) ListCourses(ctx context.Context, r providers.CourseQuery) ([]providers.Course, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListCourses)
	}
	if school := r.Options[providers.OrgUnitOption]; school != "" {
		return a.client.SchoolProducts(ctx, school)
	}
	return a.client.DistrictProducts(ctx)
}

func (a *Adapter) ListEnrollments(ctx context.Context, r providers.EnrollmentQuery) ([]providers.Enrollment, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListEnrollments)
	}
	return a.client.ProductEnrollments(ctx, r.CourseID, r.Options[providers.OrgUnitOption])
}

func (a *Adapter) RosterEnrollments(ctx context.Context, r providers.EnrollmentQuery) (map[string][]providers.Enrollment, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListEnrollments)
	}
	return a.client.Roster(ctx, r.Options[providers.OrgUnitOption])
}

func (a *Adapter) ListOrgUnits(ctx context.Context) ([]providers.OrgUnit, error) {
	return a.client.Schools(ctx)
}

func (a *Adapter) CheckOrgUnit(ctx context.Context, id string) error {
	_, err := a.client.SchoolProducts(ctx, id)
	return err
}

func (a *Adapter) ChangeEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpChangeEnrollmentState)
	}
	if r.EnrollmentID != "" && r.EnrollmentID != enrollmentID(r.StudentID, r.CourseID) {
		return providers.Enrollment{}, errors.New("Essential Education enrollment doesn't match its student and product")
	}
	return a.client.SetProduct(ctx, r.StudentID, r.CourseID, r.State)
}

func (a *Adapter) DeactivateStudent(ctx context.Context, r providers.StudentRef) (providers.OperationResult, error) {
	if a.client == nil {
		return providers.OperationResult{}, a.UnimplementedError(providers.OpDeactivateStudent)
	}
	off, err := a.client.Deactivate(ctx, r.StudentID)
	return providers.OperationResult{Confirmed: off}, err
}

func (a *Adapter) ReadProgress(ctx context.Context, r providers.LearningRecordQuery) (providers.LearningProgress, error) {
	if a.client == nil {
		return providers.LearningProgress{}, a.UnimplementedError(providers.OpReadProgress)
	}
	return a.client.Progress(ctx, r.StudentID, r.CourseID)
}

func (a *Adapter) FindStudent(ctx context.Context, externalID string) (providers.User, bool, error) {
	email, err := StudentEmail(externalID)
	if err != nil {
		return providers.User{}, false, err
	}
	return a.client.FindStudent(ctx, email)
}

func (a *Adapter) StudentEnrollments(ctx context.Context, student string) ([]providers.Enrollment, error) {
	return a.client.StudentEnrollments(ctx, student)
}

func (*Adapter) EnrollmentID(student, course string) string { return enrollmentID(student, course) }

var (
	_ providers.Connector          = (*Adapter)(nil)
	_ providers.OrgDirectory       = (*Adapter)(nil)
	_ providers.SignInProvisioning = (*Adapter)(nil)
)
