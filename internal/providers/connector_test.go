package providers_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"unlocked-platform-provider/internal/providers"
)

// skeletonAdapter is test-only. It shows the intended pattern for a provider
// package: compose Unimplemented, override nothing, advertise nothing.
type skeletonAdapter struct{ providers.Unimplemented }

func (skeletonAdapter) Descriptor() providers.Descriptor {
	return providers.Descriptor{ID: "skeleton", Name: "Skeleton", Status: "not_enabled"}
}

var _ providers.Connector = skeletonAdapter{}

func TestUnimplementedConnectorFailsClosed(t *testing.T) {
	var a providers.Connector = skeletonAdapter{providers.Unimplemented{ProviderID: "skeleton"}}
	if len(a.SupportedOperations()) != 0 {
		t.Fatal("unimplemented connector advertises operations")
	}
	ctx := context.Background()
	calls := map[string]func() error{
		"CheckConfiguration": func() error { _, e := a.CheckConfiguration(ctx, providers.SetupRequest{}); return e },
		"ListStudents":       func() error { _, e := a.ListStudents(ctx, providers.StudentQuery{}); return e },
		"CreateStudent":      func() error { _, e := a.CreateStudent(ctx, providers.StudentRequest{}); return e },
		"DeactivateStudent":  func() error { _, e := a.DeactivateStudent(ctx, providers.StudentRef{}); return e },
		"ListCourses":        func() error { _, e := a.ListCourses(ctx, providers.CourseQuery{}); return e },
		"ListEnrollments":    func() error { _, e := a.ListEnrollments(ctx, providers.EnrollmentQuery{}); return e },
		"CreateEnrollment":   func() error { _, e := a.CreateEnrollment(ctx, providers.EnrollmentRequest{}); return e },
		"ChangeEnrollmentState": func() error {
			_, e := a.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{})
			return e
		},
		"ListSeats":           func() error { _, e := a.ListSeats(ctx, providers.SeatQuery{}); return e },
		"AssignSeat":          func() error { _, e := a.AssignSeat(ctx, providers.SeatRequest{}); return e },
		"ReleaseSeat":         func() error { _, e := a.ReleaseSeat(ctx, providers.SeatRequest{}); return e },
		"LaunchStudent":       func() error { _, e := a.LaunchStudent(ctx, providers.LaunchRequest{}); return e },
		"ReadProgress":        func() error { _, e := a.ReadProgress(ctx, providers.LearningRecordQuery{}); return e },
		"ReadGrades":          func() error { _, e := a.ReadGrades(ctx, providers.LearningRecordQuery{}); return e },
		"ListCertificates":    func() error { _, e := a.ListCertificates(ctx, providers.LearningRecordQuery{}); return e },
		"DownloadCertificate": func() error { _, e := a.DownloadCertificate(ctx, providers.CertificateRequest{}); return e },
		"ApplyRestrictions":   func() error { _, e := a.ApplyRestrictions(ctx, providers.RestrictionRequest{}); return e },
	}
	if len(calls) != len(providers.Operations()) {
		t.Fatalf("test covers %d of %d operations", len(calls), len(providers.Operations()))
	}
	for _, op := range providers.Operations() {
		if providers.Supports(a, op) {
			t.Errorf("%s reported as supported", op)
		}
	}
	for name, call := range calls {
		err := call()
		if !errors.Is(err, providers.ErrNotImplemented) {
			t.Errorf("%s: expected ErrNotImplemented, got %v", name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "skeleton: "+name) {
			t.Errorf("%s: error lacks provider/operation context: %v", name, err)
		}
	}
}
