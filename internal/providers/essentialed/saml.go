package essentialed

import (
	"errors"
	"regexp"
	"strings"

	"unlocked-platform-provider/internal/providers"
)

// StudentEmailDomain is the domain of the email address every student
// account UnlockEd creates or signs in to carries. The address identifies the
// student to Essential Education (its SAML sign-in matches accounts by
// username or email, and the API can't set a username) and is never a
// mailbox: the domain publishes a null MX record (RFC 7505), so nothing sent
// to it can be delivered.
const StudentEmailDomain = "ee.unlockedlabs.org"

var identityID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// StudentEmail is the student's address: their UnlockEd identity ID at
// StudentEmailDomain. Identity IDs are UUIDs, unique across UnlockEd
// deployments, and carry no personal information.
func StudentEmail(externalID string) (string, error) {
	if !identityID.MatchString(externalID) {
		return "", errors.New("Essential Education students are identified by their UnlockEd identity ID")
	}
	return strings.ToLower(externalID) + "@" + StudentEmailDomain, nil
}

// SAML attribute names UnlockEd sends. Essential Education maps them to its
// fields when it configures the integration.
const (
	AttributeEmail     = "email"
	AttributeFirstName = "first_name"
	AttributeLastName  = "last_name"
	AttributeSchoolID  = "school_id"
	// AttributeProducts is Essential Education's optional products field: a
	// comma-separated list that is added to the student's account, with the
	// student deep-linked to the first product.
	AttributeProducts = "products"
)

const nameIDEmail = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"

// SAMLSubject identifies the student to Essential Education by their
// generated email address, in their facility's school, launching the product
// they chose.
func (a *Adapter) SAMLSubject(s providers.SAMLStudent) (providers.SAMLSubject, error) {
	email, err := StudentEmail(s.ExternalID)
	if err != nil {
		return providers.SAMLSubject{}, err
	}
	school := s.Options[providers.OrgUnitOption]
	if !positiveID.MatchString(school) {
		return providers.SAMLSubject{}, providers.ErrOrgUnitRequired
	}
	if !productID.MatchString(s.Course) {
		return providers.SAMLSubject{}, errors.New("invalid Essential Education product")
	}
	if strings.TrimSpace(s.FirstName) == "" || strings.TrimSpace(s.LastName) == "" {
		return providers.SAMLSubject{}, errors.New("Essential Education requires the student's first and last name")
	}
	return providers.SAMLSubject{
		NameID:       email,
		NameIDFormat: nameIDEmail,
		Attributes: []providers.SAMLAttribute{
			{Name: AttributeEmail, Values: []string{email}},
			{Name: AttributeFirstName, Values: []string{strings.TrimSpace(s.FirstName)}},
			{Name: AttributeLastName, Values: []string{strings.TrimSpace(s.LastName)}},
			{Name: AttributeSchoolID, Values: []string{school}},
			{Name: AttributeProducts, Values: []string{s.Course}},
		},
	}, nil
}

var _ providers.SAMLIdentifier = (*Adapter)(nil)
