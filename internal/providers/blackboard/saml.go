package blackboard

import (
	"errors"

	"unlocked-platform-provider/internal/providers"
)

// Student sign-in. Learn has no built-in OpenID Connect (only through
// Anthology's separate Universal Authentication Solution), so residents sign
// in with SAML: the state's Learn administrator adds UnlockEd as a SAML
// authentication provider, uploads UnlockEd's metadata, and sets the
// provider to look users up by Batch UID, which is the account's externalId
// in the REST API. Accounts are created through the API (CreateStudent), so
// the provider's just-in-time account creation stays off, and the data
// source those accounts get must be allowed under the provider's compatible
// data sources.
//
// Written from Anthology's administrator documentation; not yet verified
// against a Learn site.

const (
	// AttributeBatchUID carries the same value as the NameID, for a provider
	// configured to read the user ID from an attribute.
	AttributeBatchUID = "batch_uid"
	nameIDUnspecified = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"
)

// SAMLSubject identifies the resident by their account's externalId
// (Learn's Batch UID), "unlocked:<identity>". Launching a course asks Learn
// to open it after sign-in; a sign-in Learn started returns where Learn
// asked.
func (a *Adapter) SAMLSubject(s providers.SAMLStudent) (providers.SAMLSubject, error) {
	if !residentIdentity.MatchString(s.ExternalID) {
		return providers.SAMLSubject{}, errors.New("invalid resident identity")
	}
	id := externalID(s.ExternalID)
	subject := providers.SAMLSubject{
		NameID:       id,
		NameIDFormat: nameIDUnspecified,
		Attributes:   []providers.SAMLAttribute{{Name: AttributeBatchUID, Values: []string{id}}},
	}
	if s.Course != "" {
		if !primaryID.MatchString(s.Course) {
			return providers.SAMLSubject{}, errors.New("invalid Blackboard Learn course ID")
		}
		// Learn's course launcher, as a path on the site (SAML relay state is
		// limited to 80 bytes, too short for the full address).
		subject.RelayState = "/webapps/blackboard/execute/launcher?type=Course&id=" + s.Course
	}
	return subject, nil
}

var _ providers.SAMLIdentifier = (*Adapter)(nil)
