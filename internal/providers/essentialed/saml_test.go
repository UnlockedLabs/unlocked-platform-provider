package essentialed

import (
	"errors"
	"testing"

	"unlocked-platform-provider/internal/providers"
)

func TestStudentsSignInAsTheirGeneratedAddress(t *testing.T) {
	a := NewAdapter(&Client{})
	student := providers.SAMLStudent{
		ExternalID: "5F0C2B1E-8A3D-4C2B-9E1F-0A1B2C3D4E5F",
		FirstName:  " Resident ",
		LastName:   "One",
		Course:     "GED_ACADEMY",
		Options:    providers.ProviderOptions{providers.OrgUnitOption: "6592"},
	}
	got, err := a.SAMLSubject(student)
	if err != nil {
		t.Fatal(err)
	}
	const email = "5f0c2b1e-8a3d-4c2b-9e1f-0a1b2c3d4e5f@ee.unlockedlabs.org"
	if got.NameID != email || got.NameIDFormat != nameIDEmail {
		t.Fatal(got)
	}
	want := map[string]string{"email": email, "first_name": "Resident", "last_name": "One", "school_id": "6592", "products": "GED_ACADEMY"}
	if len(got.Attributes) != len(want) {
		t.Fatal(got.Attributes)
	}
	for _, attr := range got.Attributes {
		if len(attr.Values) != 1 || attr.Values[0] != want[attr.Name] {
			t.Fatal(attr)
		}
	}
	for name, change := range map[string]func(*providers.SAMLStudent){
		"not_an_identity_id": func(s *providers.SAMLStudent) { s.ExternalID = "residentone" },
		"no_school":          func(s *providers.SAMLStudent) { s.Options = nil },
		"bad_product":        func(s *providers.SAMLStudent) { s.Course = "GED Academy" },
		"no_last_name":       func(s *providers.SAMLStudent) { s.LastName = " " },
	} {
		s := student
		change(&s)
		if _, err := a.SAMLSubject(s); err == nil {
			t.Fatal("accepted", name)
		} else if name == "no_school" && !errors.Is(err, providers.ErrOrgUnitRequired) {
			t.Fatal(err)
		}
	}
}
