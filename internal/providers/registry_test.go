package providers

import "testing"

func TestRegistryRejectsAmbiguousNamesAndCopiesInputs(t *testing.T) {
	for _, entries := range [][]Registration{
		{{Descriptor: Descriptor{ID: ""}}},
		{{Descriptor: Descriptor{ID: "a"}, Aliases: []string{""}}},
		{{Descriptor: Descriptor{ID: "a"}, Aliases: []string{"b"}}, {Descriptor: Descriptor{ID: "b"}}},
	} {
		if _, err := NewRegistry(entries...); err == nil {
			t.Fatal("invalid registration accepted")
		}
	}
	ops := []Operation{OpListCourses}
	r, err := NewRegistry(Registration{Descriptor: Descriptor{ID: "placeholder", Status: StatusNotEnabled, Operations: ops}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Factory("placeholder"); ok {
		t.Fatal("placeholder is executable")
	}
	ops[0] = OpCreateStudent
	descriptors := r.Descriptors()
	descriptors[0].ID = "changed"
	descriptors[0].Operations[0] = OpApplyRestrictions
	got := r.Descriptors()[0]
	if got.ID != "placeholder" || got.Operations[0] != OpListCourses {
		t.Fatal("registry mutated through its inputs or discovery output")
	}
}

func TestEmptyRegistryListsNothing(t *testing.T) {
	r, err := NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if d := r.Descriptors(); d == nil || len(d) != 0 {
		t.Fatalf("expected empty non-nil list, got %#v", d)
	}
}

func TestMutatingOperationsAreClassified(t *testing.T) {
	reads := map[Operation]bool{OpCheckConfiguration: true, OpListStudents: true, OpListCourses: true, OpListEnrollments: true, OpListSeats: true, OpReadProgress: true, OpReadGrades: true, OpListCertificates: true, OpDownloadCertificate: true}
	for _, op := range Operations() {
		if Mutating(op) == reads[op] {
			t.Errorf("%s classified incorrectly", op)
		}
	}
}
