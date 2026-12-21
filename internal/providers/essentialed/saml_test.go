package essentialed

import (
	"errors"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

func TestStudentsSignInAsTheirGeneratedAddress(t *testing.T) {
	a := NewAdapter(&Client{})
	student := providers.SAMLStudent{
		ExternalID: "5F0C2B1E-8A3D-4C2B-9E1F-0A1B2C3D4E5F",
		FirstName:  " Resident ",
		LastName:   "One",
		Course:     "GED_ACADEMY",
		Courses:    []string{"COMPUTER_ESSENTIALS", "GED_ACADEMY", "WORK_ESSENTIALS"},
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
	want := map[string]string{"email": email, "first_name": "Resident", "last_name": "One", "school_id": "6592", "products": "GED_ACADEMY,COMPUTER_ESSENTIALS,WORK_ESSENTIALS"}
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
		"bad_other_product":  func(s *providers.SAMLStudent) { s.Courses = []string{"GED_ACADEMY", "x,y"} },
		"no_products":        func(s *providers.SAMLStudent) { s.Course, s.Courses = "", nil },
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

// A sign-in Essential Education started on its own carries every product,
// with none chosen first.
func TestPlatformStartedSignInCarriesEveryProduct(t *testing.T) {
	a := NewAdapter(&Client{})
	got, err := a.SAMLSubject(providers.SAMLStudent{
		ExternalID: "5f0c2b1e-8a3d-4c2b-9e1f-0a1b2c3d4e5f",
		FirstName:  "Resident",
		LastName:   "One",
		Courses:    []string{"GED_ACADEMY", "TABE1314_PRACTICE_ACADEMY"},
		Options:    providers.ProviderOptions{providers.OrgUnitOption: "6592"},
	})
	if err != nil {
		t.Fatal(err)
	}
	last := got.Attributes[len(got.Attributes)-1]
	if last.Name != "products" || len(last.Values) != 1 || last.Values[0] != "GED_ACADEMY,TABE1314_PRACTICE_ACADEMY" || got.RelayState != "" {
		t.Fatal(got)
	}
}

func TestLaunchGoesToTheDistrictsLaunchURL(t *testing.T) {
	a := NewAdapter(&Client{})
	const launch = "https://app.essentialed.com/saml/authenticate/unlocked-labs-api-test-district"
	if got, err := a.SAMLLaunchURL(launch); err != nil || got != launch {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "http://app.essentialed.com/saml/authenticate/x", "unlocked-labs-api-test-district", "https://user@app.essentialed.com/x"} {
		if _, err := a.SAMLLaunchURL(bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}
