package blackboard

import (
	"errors"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const (
	// AttributeBatchUID repeats the NameID for a provider configured to read
	// the user ID from an attribute.
	AttributeBatchUID = "batch_uid"
	nameIDUnspecified = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"
)

// SAMLSubject identifies the resident by their externalId, which Learn's SAML
// provider looks up as the Batch UID. Learn has no built-in OpenID Connect.
// Accounts come from CreateStudent, so the provider's just-in-time creation
// stays off. Written from Anthology's administrator documentation.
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
		// A path, since relay state's 80 bytes can't hold the full address.
		subject.RelayState = "/webapps/blackboard/execute/launcher?type=Course&id=" + s.Course
	}
	return subject, nil
}

var _ providers.SAMLIdentifier = (*Adapter)(nil)
