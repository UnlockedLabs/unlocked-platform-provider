package platpro

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewjam/saml"
	"gorm.io/gorm"

	"unlocked-platform-provider/internal/providers"
)

// UnlockEd as a SAML identity provider, for platforms whose students sign in
// with SAML (Essential Education). Students are already signed in to
// UnlockEd; launching an approved course sends the platform a signed
// assertion of who they are (IdP-initiated sign-on). The connector decides
// how the platform recognizes the student (providers.SAMLIdentifier).

// SAMLConfig is the identity provider's signing key and certificate, from
// LoadOrCreateSAMLKey. Without them SAML sign-in is refused, with Problem as
// the reason when there is one, and the rest of the service works.
type SAMLConfig struct {
	Key         crypto.Signer
	Certificate *x509.Certificate
	Problem     string
	// EntityID, when set, names this deployment's identity provider in
	// place of its metadata address. Platforms identify UnlockEd by it, so
	// it lets a deployment whose address isn't public or permanent (a local
	// test setup) still have a stable name of its own. Set it with
	// ParseSAMLEntityID.
	EntityID *url.URL
}

// ParseSAMLEntityID checks a configured entity ID: an absolute https URL
// without credentials, query or fragment, at most 1024 bytes as SAML allows.
// It need not answer; platforms use it only as a name.
func ParseSAMLEntityID(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		len(raw) > 1024 || strings.ContainsAny(raw, " \t\r\n") || u.String() != raw {
		return nil, errors.New("the SAML entity ID must be an absolute https URL without a query or fragment, at most 1024 bytes")
	}
	return u, nil
}

func publicKeysEqual(a, b crypto.PublicKey) bool {
	ea, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && ea.Equal(b)
}

// samlServiceProvider is a platform's SAML service provider.
type samlServiceProvider struct {
	ProviderID uint      `json:"provider_id" gorm:"primaryKey"`
	EntityID   string    `json:"entity_id"`
	ACSURL     string    `json:"acs_url" gorm:"column:acs_url"`
	ActorID    uint      `json:"-"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (samlServiceProvider) TableName() string { return "lms_saml_service_providers" }

const samlPath = "/api/platform-provider/saml"

// identityProvider is UnlockEd's SAML identity provider, or a page message
// when it isn't configured.
func (s *server) identityProvider() (*saml.IdentityProvider, error) {
	if s.SAML.Key == nil || s.SAML.Certificate == nil {
		if s.SAML.Problem != "" {
			return nil, fail(s.SAML.Problem)
		}
		return nil, fail("SAML sign-in isn't configured for this UnlockEd deployment")
	}
	base, err := url.Parse(strings.TrimRight(s.OIDC.AppURL, "/"))
	if err != nil || base.Host == "" {
		return nil, fail("SAML sign-in needs UnlockEd's public address (APP_URL)")
	}
	// The metadata changes only with the certificate, so it is valid until the
	// certificate expires. crewjam's default is 48 hours, and platforms that
	// honor validUntil (such as SimpleSAMLphp) would stop accepting a copy
	// sent to them two days later.
	valid := time.Until(s.SAML.Certificate.NotAfter)
	if valid <= 0 {
		return nil, fail("UnlockEd's SAML certificate has expired")
	}
	metadata, sso := *base, *base
	metadata.Path += samlPath + "/metadata"
	sso.Path += samlPath + "/sso"
	// crewjam uses MetadataURL only as the entity ID and assertion issuer;
	// the metadata itself is served from samlPath whatever it says.
	if s.SAML.EntityID != nil {
		metadata = *s.SAML.EntityID
	}
	return &saml.IdentityProvider{
		ValidDuration:           &valid,
		Key:                     s.SAML.Key,
		Signer:                  s.SAML.Key,
		Certificate:             s.SAML.Certificate,
		MetadataURL:             metadata,
		SSOURL:                  sso,
		NameIDFormats:           []saml.NameIDFormat{saml.EmailAddressNameIDFormat},
		ServiceProviderProvider: spDirectory{db: s.DB},
		// SAML's bindings limit the relay state we send to 80 bytes; a
		// longer one is refused here rather than truncated by a platform.
		LimitRelayStateLength: true,
		// crewjam's default reports through Logger, which is unset; this
		// logs here instead. The callers answer with their own message.
		OnError: func(w http.ResponseWriter, _ *http.Request, status int, err error) {
			slog.Info("SAML request refused", "status", status, "error", err)
			http.Error(w, http.StatusText(status), status)
		},
	}, nil
}

// spDirectory finds service providers by entity ID.
type spDirectory struct{ db *gorm.DB }

func (d spDirectory) GetServiceProvider(r *http.Request, entityID string) (*saml.EntityDescriptor, error) {
	var sp samlServiceProvider
	err := d.db.WithContext(r.Context()).Where("entity_id=?", entityID).First(&sp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	yes := true
	return &saml.EntityDescriptor{
		EntityID: sp.EntityID,
		SPSSODescriptors: []saml.SPSSODescriptor{{
			SSODescriptor: saml.SSODescriptor{RoleDescriptor: saml.RoleDescriptor{ProtocolSupportEnumeration: "urn:oasis:names:tc:SAML:2.0:protocol"}},
			AssertionConsumerServices: []saml.IndexedEndpoint{{
				Binding: saml.HTTPPostBinding, Location: sp.ACSURL, Index: 1, IsDefault: &yes,
			}},
		}},
	}, nil
}

// fixedSession is the signed-in resident's session for one launch.
type fixedSession struct{ session *saml.Session }

func (f fixedSession) GetSession(http.ResponseWriter, *http.Request, *saml.IdpAuthnRequest) *saml.Session {
	return f.session
}

// handleSAMLMetadata returns UnlockEd's identity provider metadata, for an
// administrator to send to the platform.
func (s *server) handleSAMLMetadata(w http.ResponseWriter, r *http.Request) error {
	idp, err := s.identityProvider()
	if err != nil {
		return err
	}
	md, err := xml.MarshalIndent(idp.Metadata(), "", "  ")
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, map[string]any{
		"entity_id":     idp.MetadataURL.String(),
		"sso_url":       idp.SSOURL.String(),
		"name_id":       "email address",
		"metadata_xml":  xml.Header + string(md),
		"cert_expires":  idp.Certificate.NotAfter,
		"cert_subject":  idp.Certificate.Subject.String(),
		"service_ready": true,
	})
	return nil
}

func (s *server) handleSAMLServiceProvider(w http.ResponseWriter, r *http.Request) error {
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid provider")
	}
	var sp samlServiceProvider
	err := s.DB.WithContext(r.Context()).Where("provider_id=?", id).First(&sp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		writeData(w, http.StatusOK, map[string]any{"configured": false})
		return nil
	}
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, map[string]any{"configured": true, "entity_id": sp.EntityID, "acs_url": sp.ACSURL, "updated_at": sp.UpdatedAt})
	return nil
}

// validACS accepts an HTTPS URL; plain HTTP only on loopback, for a local
// demonstration.
func validACS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || len(raw) > 2048 {
		return false
	}
	return u.Scheme == "https" || validBrowserOrigin(u.Scheme+"://"+u.Host) && u.Scheme == "http"
}

func (s *server) handleSAMLServiceProviderSave(w http.ResponseWriter, r *http.Request) error {
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid provider")
	}
	if _, found, err := s.anyPlatform(r.Context(), id); err != nil {
		return err
	} else if !found {
		return fail("Provider not found")
	}
	var in struct {
		EntityID string `json:"entity_id"`
		ACSURL   string `json:"acs_url"`
	}
	if !decode(w, r, 4096, &in) {
		return fail("Invalid SAML settings")
	}
	in.EntityID, in.ACSURL = strings.TrimSpace(in.EntityID), strings.TrimSpace(in.ACSURL)
	if in.EntityID == "" || len(in.EntityID) > 512 || strings.ContainsAny(in.EntityID, " \t\r\n") {
		return fail("Enter the platform's SAML entity ID")
	}
	if !validACS(in.ACSURL) {
		return fail("Enter the platform's HTTPS assertion consumer service (ACS) URL")
	}
	sp := samlServiceProvider{ProviderID: id, EntityID: in.EntityID, ACSURL: in.ACSURL, ActorID: callerClaims(r).UserID, UpdatedAt: time.Now()}
	if err := s.DB.WithContext(r.Context()).Save(&sp).Error; err != nil {
		if strings.Contains(err.Error(), "lms_saml_service_providers_entity_id_key") {
			return fail("Another platform already uses that SAML entity ID")
		}
		return err
	}
	writeData(w, http.StatusOK, map[string]any{"configured": true, "entity_id": sp.EntityID, "acs_url": sp.ACSURL, "updated_at": sp.UpdatedAt})
	return nil
}

// samlServiceProviderFor returns p's service provider, or false.
func (s *server) samlServiceProviderFor(ctx context.Context, provider uint) (samlServiceProvider, bool, error) {
	var sp samlServiceProvider
	err := s.DB.WithContext(ctx).Where("provider_id=?", provider).First(&sp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return sp, false, nil
	}
	return sp, err == nil, err
}

// samlLaunch signs the resident in to p with a SAML assertion and sends them
// to the course: an auto-submitting form posting the signed response to the
// platform's assertion consumer service. The caller has already checked the
// resident's access to the course.
func (s *server) samlLaunch(w http.ResponseWriter, r *http.Request, p platform, sp samlServiceProvider, course string) error {
	idp, err := s.identityProvider()
	if err != nil {
		return err
	}
	session, relayState, err := s.samlSession(r, p, course)
	if err != nil {
		return err
	}
	idp.SessionProvider = fixedSession{session: session}
	// Render into a buffer so a failure is answered as a page message rather
	// than a half-written form.
	rec := &bufferedResponse{header: http.Header{}, status: http.StatusOK}
	idp.ServeIDPInitiated(rec, r, sp.EntityID, relayState)
	if rec.status != http.StatusOK {
		return fail("Your sign-in to this platform could not be prepared")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(rec.body.Bytes())
	return err
}

// samlSession is who the signed-in resident is to platform p, as its
// connector describes them, and where the platform should take them after
// signing in. course is what they're launching, or empty for a sign-in the
// platform started.
func (s *server) samlSession(r *http.Request, p platform, course string) (*saml.Session, string, error) {
	ctx := r.Context()
	conn, err := s.connector(p, providers.OpListCourses)
	if err != nil {
		return nil, "", err
	}
	identifier, ok := conn.(providers.SAMLIdentifier)
	if !ok {
		return nil, "", fail("This platform's connector doesn't support SAML sign-in")
	}
	c := callerClaims(r)
	var res resident
	if err := s.DB.WithContext(ctx).Where("id=? AND facility_id=?", c.UserID, c.FacilityID).First(&res).Error; err != nil {
		return nil, "", fail("Your UnlockEd account could not be read")
	}
	if res.KratosID == nil || *res.KratosID == "" {
		return nil, "", fail("Your UnlockEd account has no sign-in identity yet")
	}
	options, err := s.facilityOptions(ctx, p, conn, c.FacilityID)
	if err != nil {
		return nil, "", err
	}
	subject, err := identifier.SAMLSubject(providers.SAMLStudent{ExternalID: *res.KratosID, FirstName: res.NameFirst, LastName: res.NameLast, Course: course, Options: options})
	if err != nil {
		if errors.Is(err, providers.ErrOrgUnitRequired) {
			return nil, "", errNoOrgUnit
		}
		return nil, "", providerFailed(providers.OpLaunchStudent, err, "Your sign-in to this platform could not be prepared")
	}
	session := &saml.Session{
		ID:           randomID(),
		CreateTime:   time.Now(),
		ExpireTime:   time.Now().Add(5 * time.Minute),
		Index:        randomID(),
		NameID:       subject.NameID,
		NameIDFormat: subject.NameIDFormat,
	}
	for _, a := range subject.Attributes {
		attr := saml.Attribute{Name: a.Name, NameFormat: "urn:oasis:names:tc:SAML:2.0:attrname-format:basic"}
		for _, v := range a.Values {
			attr.Values = append(attr.Values, saml.AttributeValue{Type: "xs:string", Value: v})
		}
		session.CustomAttributes = append(session.CustomAttributes, attr)
	}
	return session, subject.RelayState, nil
}

// bufferedResponse holds a response until it's known to have succeeded.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header         { return b.header }
func (b *bufferedResponse) Write(p []byte) (int, error) { return b.body.Write(p) }
func (b *bufferedResponse) WriteHeader(status int)      { b.status = status }

// randomID is an unguessable SAML session identifier.
func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return "id-" + hex.EncodeToString(b)
}
