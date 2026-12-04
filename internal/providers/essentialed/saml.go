package essentialed

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// StudentEmailDomain is the domain of every student's generated email, which
// identifies them to Essential Education because the API can't set a
// username. It's never a mailbox: the domain publishes a null MX record (RFC
// 7505).
const StudentEmailDomain = "ee.unlockedlabs.org"

var identityID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// StudentEmail is the student's identity ID at StudentEmailDomain. Identity
// IDs are UUIDs, unique across deployments, with no personal information.
func StudentEmail(externalID string) (string, error) {
	if !identityID.MatchString(externalID) {
		return "", errors.New("Essential Education students are identified by their UnlockEd identity ID")
	}
	return strings.ToLower(externalID) + "@" + StudentEmailDomain, nil
}

// SAML attribute names Essential Education maps to its fields when it
// configures the integration.
const (
	AttributeEmail     = "email"
	AttributeFirstName = "first_name"
	AttributeLastName  = "last_name"
	AttributeSchoolID  = "school_id"
	// AttributeProducts is a comma-separated list added to the student's
	// account; the student is deep-linked to the first product.
	AttributeProducts = "products"
)

const nameIDEmail = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"

// SAMLSubject identifies the student by their generated email, with every
// product they have through UnlockEd and the chosen one first, so Essential
// Education opens it.
func (a *Adapter) SAMLSubject(s providers.SAMLStudent) (providers.SAMLSubject, error) {
	email, err := StudentEmail(s.ExternalID)
	if err != nil {
		return providers.SAMLSubject{}, err
	}
	school := s.Options[providers.OrgUnitOption]
	if !positiveID.MatchString(school) {
		return providers.SAMLSubject{}, providers.ErrOrgUnitRequired
	}
	products := []string{}
	seen := map[string]bool{}
	for _, product := range append([]string{s.Course}, s.Courses...) {
		if product == "" || seen[product] {
			continue
		}
		if !productID.MatchString(product) {
			return providers.SAMLSubject{}, errors.New("invalid Essential Education product")
		}
		seen[product] = true
		products = append(products, product)
	}
	if len(products) == 0 {
		return providers.SAMLSubject{}, errors.New("the student has no Essential Education products")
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
			{Name: AttributeProducts, Values: []string{strings.Join(products, ",")}},
		},
	}, nil
}

// SAMLLaunchURL is the district's entity ID
// (https://app.essentialed.com/saml/authenticate/<district>). Essential
// Education accepts an unrequested assertion but never uses it.
func (a *Adapter) SAMLLaunchURL(entityID string) (string, error) {
	u, err := url.Parse(entityID)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("Essential Education's SAML entity ID isn't its HTTPS launch URL")
	}
	return entityID, nil
}

var _ providers.SAMLPlatformStarted = (*Adapter)(nil)
