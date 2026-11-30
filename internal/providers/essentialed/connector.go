package essentialed

import (
	"context"
	"errors"
	"net/http"

	"unlocked-platform-provider/internal/providers"
)

// ID is the provider ID Essential Education registers under. It is also
// UnlockEd's platform type.
const ID = "essential_ed"

// operations is what this adapter implements. Courses are products;
// providers.OrgUnitOption names the school a request acts in. Accounts aren't
// created through the API: a student's first SAML sign-in creates their
// account and adds the launched product (providers.SignInProvisioning), and
// ChangeEnrollmentState removes products and restores them to an existing
// account. Progress comes next.
var operations = []providers.Operation{
	providers.OpCheckConfiguration,
	providers.OpListStudents,
	providers.OpListCourses,
	providers.OpListEnrollments,
	providers.OpChangeEnrollmentState,
}

// Descriptor is Essential Education's discovery entry.
func Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: ID, Name: "Essential Education", Status: providers.StatusAvailable, Operations: append([]providers.Operation{}, operations...)}
}

// Adapter exposes the Essential Education client through the common contract.
// Every operation it doesn't override returns providers.ErrNotImplemented.
type Adapter struct {
	providers.Unimplemented
	client *Client
}

// Open is the registry factory. The district (the platform's account ID) is
// not needed: the API token decides which district's records are visible.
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

func (a *Adapter) CheckConfiguration(ctx context.Context, _ providers.SetupRequest) ([]providers.SetupCheck, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpCheckConfiguration)
	}
	return a.client.CheckSetup(ctx), nil
}

// ListStudents lists every student; filtering by UnlockEd identity isn't
// possible until Essential Education accounts carry one.
func (a *Adapter) ListStudents(ctx context.Context, r providers.StudentQuery) ([]providers.User, error) {
	if a.client == nil || r.ExternalID != "" {
		return nil, a.UnimplementedError(providers.OpListStudents)
	}
	return a.client.Users(ctx)
}

// ListCourses lists the products the school in the request can assign, or,
// with no school, every discovered school's products.
func (a *Adapter) ListCourses(ctx context.Context, r providers.CourseQuery) ([]providers.Course, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListCourses)
	}
	if school := r.Options[providers.OrgUnitOption]; school != "" {
		return a.client.SchoolProducts(ctx, school)
	}
	return a.client.DistrictProducts(ctx)
}

// ListEnrollments lists the students with the product assigned, in the
// request's school when it names one.
func (a *Adapter) ListEnrollments(ctx context.Context, r providers.EnrollmentQuery) ([]providers.Enrollment, error) {
	if a.client == nil {
		return nil, a.UnimplementedError(providers.OpListEnrollments)
	}
	return a.client.ProductEnrollments(ctx, r.CourseID, r.Options[providers.OrgUnitOption])
}

// ListOrgUnits lists the district's schools (providers.OrgDirectory).
func (a *Adapter) ListOrgUnits(ctx context.Context) ([]providers.OrgUnit, error) {
	return a.client.Schools(ctx)
}

// CheckOrgUnit verifies a school by reading its license usage.
func (a *Adapter) CheckOrgUnit(ctx context.Context, id string) error {
	_, err := a.client.SchoolProducts(ctx, id)
	return err
}

// ChangeEnrollmentState gives the student the product ("active") or takes it
// away ("inactive"), and returns the state Essential Education reports after.
func (a *Adapter) ChangeEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	if a.client == nil {
		return providers.Enrollment{}, a.UnimplementedError(providers.OpChangeEnrollmentState)
	}
	if r.EnrollmentID != "" && r.EnrollmentID != enrollmentID(r.StudentID, r.CourseID) {
		return providers.Enrollment{}, errors.New("Essential Education enrollment doesn't match its student and product")
	}
	return a.client.SetProduct(ctx, r.StudentID, r.CourseID, r.State)
}

// FindStudent finds the account a student's first sign-in created, by the
// address they sign in with (providers.SignInProvisioning).
func (a *Adapter) FindStudent(ctx context.Context, externalID string) (providers.User, bool, error) {
	email, err := StudentEmail(externalID)
	if err != nil {
		return providers.User{}, false, err
	}
	return a.client.FindStudent(ctx, email)
}

// StudentEnrollments lists one student's products.
func (a *Adapter) StudentEnrollments(ctx context.Context, student string) ([]providers.Enrollment, error) {
	return a.client.StudentEnrollments(ctx, student)
}

func (*Adapter) EnrollmentID(student, course string) string { return enrollmentID(student, course) }

var (
	_ providers.Connector          = (*Adapter)(nil)
	_ providers.OrgDirectory       = (*Adapter)(nil)
	_ providers.SignInProvisioning = (*Adapter)(nil)
)
