package handlers

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewjam/saml"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// SAMLConfig is the identity provider's signing key and certificate, from
// LoadOrCreateSAMLKey. Without them SAML sign-in is refused, with Problem as
// the reason when there is one, and the rest of the service works.
type SAMLConfig struct {
	Key         crypto.Signer
	Certificate *x509.Certificate
	Problem     string
	// EntityID, when set, replaces the metadata address as the identity
	// provider's name, so a deployment whose address isn't public or
	// permanent still has a stable one. Set it with ParseSAMLEntityID.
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

func spView(sp models.SAMLServiceProvider) map[string]any {
	source := ""
	if sp.SigningCertificates != "" {
		source = "pasted"
		if sp.MetadataURL != "" {
			source = "metadata"
		}
	}
	return map[string]any{"configured": true, "entity_id": sp.EntityID, "acs_url": sp.ACSURL, "metadata_url": sp.MetadataURL, "signing_certificates": len(strings.Fields(sp.SigningCertificates)), "certificate_source": source, "certificates": certificateSummaries(sp.SigningCertificates), "metadata_read_at": sp.MetadataReadAt, "updated_at": sp.UpdatedAt}
}

const samlPath = "/api/platform-provider/saml"

func (s *server) identityProvider() (*saml.IdentityProvider, error) {
	if s.SAML.Key == nil || s.SAML.Certificate == nil {
		if s.SAML.Problem != "" {
			return nil, fail(s.SAML.Problem)
		}
		return nil, fail("SAML sign-in isn't configured for this UnlockEd deployment")
	}
	base, err := url.Parse(strings.TrimRight(s.AppURL, "/"))
	if err != nil || base.Host == "" {
		return nil, fail("SAML sign-in needs UnlockEd's public address (APP_URL)")
	}
	// The metadata is valid until the certificate expires. crewjam's default
	// is 48 hours, and platforms that honor validUntil (such as
	// SimpleSAMLphp) would stop accepting a copy sent to them two days later.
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
		ValidDuration: &valid,
		Key:           s.SAML.Key,
		Signer:        s.SAML.Key,
		Certificate:   s.SAML.Certificate,
		MetadataURL:   metadata,
		SSOURL:        sso,
		// Each connector picks its platform's NameID: an email address for
		// Essential Ed, a login name for Canvas.
		NameIDFormats:           []saml.NameIDFormat{saml.EmailAddressNameIDFormat, saml.UnspecifiedNameIDFormat},
		ServiceProviderProvider: spDirectory{store: s.store},
		AssertionMaker:          noAddressAssertions{},
		// SAML's bindings limit relay state to 80 bytes; a longer one is
		// refused here rather than truncated by a platform.
		LimitRelayStateLength: true,
		// Essential Education signs with RSA-SHA256 (checked on its staging
		// site, December 2026); a SHA-1 signature is refused.
		RejectSHA1Signatures: true,
		// A signed sign-in request is answered once: a copy sent again
		// before it expires is refused.
		ReplayCache: samlReplayCache{store: s.store},
		// crewjam's default reports through Logger, which is unset; this
		// logs here instead. The callers answer with their own message.
		OnError: func(w http.ResponseWriter, _ *http.Request, status int, err error) {
			slog.Info("SAML request refused", "status", status, "error", err)
			http.Error(w, http.StatusText(status), status)
		},
	}, nil
}

// noAddressAssertions makes crewjam's assertion without the client address
// it copies from the request: behind core that's core's own internal
// address, which platforms and the resident's browser have no use for.
type noAddressAssertions struct{}

func (noAddressAssertions) MakeAssertion(req *saml.IdpAuthnRequest, session *saml.Session) error {
	if err := (saml.DefaultAssertionMaker{}).MakeAssertion(req, session); err != nil {
		return err
	}
	if a := req.Assertion; a != nil {
		if a.Subject != nil {
			for i := range a.Subject.SubjectConfirmations {
				if d := a.Subject.SubjectConfirmations[i].SubjectConfirmationData; d != nil {
					d.Address = ""
				}
			}
		}
		for i := range a.AuthnStatements {
			a.AuthnStatements[i].SubjectLocality = nil
		}
	}
	return nil
}

// samlReplayCache records answered sign-in requests in
// platform_saml_request_replays, so every serve instance refuses a repeat.
type samlReplayCache struct{ store *database.DB }

// Consume has no request context: crewjam's ReplayCache doesn't pass one.
func (c samlReplayCache) Consume(key string, expiresAt time.Time) error {
	consumed, err := c.store.ConsumeSAMLRequest(context.Background(), key, expiresAt)
	if err != nil {
		return err
	}
	if !consumed {
		return saml.ErrAssertionReplayed
	}
	return nil
}

type spDirectory struct{ store *database.DB }

func (d spDirectory) GetServiceProvider(r *http.Request, entityID string) (*saml.EntityDescriptor, error) {
	sp, found, err := d.store.GetSAMLServiceProviderByEntityID(r.Context(), entityID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, os.ErrNotExist
	}
	yes := true
	// A platform whose signing certificate is known must sign its requests,
	// with a certificate that hasn't expired. Once all have, it has no keys
	// and its requests are refused, but launches from UnlockEd still work.
	var signed *bool
	keys := spKeyDescriptors(sp, time.Now())
	if sp.SigningCertificates != "" {
		signed = &yes
	}
	return &saml.EntityDescriptor{
		EntityID: sp.EntityID,
		SPSSODescriptors: []saml.SPSSODescriptor{{
			SSODescriptor:       saml.SSODescriptor{RoleDescriptor: saml.RoleDescriptor{ProtocolSupportEnumeration: "urn:oasis:names:tc:SAML:2.0:protocol", KeyDescriptors: keys}},
			AuthnRequestsSigned: signed,
			AssertionConsumerServices: []saml.IndexedEndpoint{{
				Binding: saml.HTTPPostBinding, Location: sp.ACSURL, Index: 1, IsDefault: &yes,
			}},
		}},
	}, nil
}

type fixedSession struct{ session *saml.Session }

func (f fixedSession) GetSession(http.ResponseWriter, *http.Request, *saml.IdpAuthnRequest) *saml.Session {
	return f.session
}

func (s *server) handleSAMLMetadata(w http.ResponseWriter, r *http.Request) error {
	idp, md, err := s.idpMetadata()
	if err != nil {
		return err
	}
	writeData(w, http.StatusOK, map[string]any{
		"entity_id":     idp.MetadataURL.String(),
		"sso_url":       idp.SSOURL.String(),
		"metadata_xml":  md,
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
	sp, found, err := s.store.GetSAMLServiceProvider(r.Context(), id)
	if err != nil {
		return err
	}
	if !found {
		writeData(w, http.StatusOK, map[string]any{"configured": false})
		return nil
	}
	writeData(w, http.StatusOK, spView(sp))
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
	p, err := s.platformByPath(r)
	if err != nil {
		return err
	}
	// A platform UnlockEd registers itself with (Canvas) gets its settings
	// from that registration: entered by hand, they'd say sign-in is set up
	// when the platform has no provider for UnlockEd.
	if c, e := s.connector(p, providers.OpCheckConfiguration); e == nil {
		if _, registrar := c.(providers.SAMLRegistrar); registrar {
			return fail("Set up " + p.Name + "'s resident sign-in with Set up resident sign-in, not by entering its SAML settings")
		}
	}
	var in struct {
		EntityID    string `json:"entity_id"`
		ACSURL      string `json:"acs_url"`
		MetadataURL string `json:"metadata_url"`
		// SigningCertificate is the platform's signing certificate (PEM, or
		// base64 DER), for a platform that publishes no metadata.
		SigningCertificate string `json:"signing_certificate"`
	}
	if !decode(w, r, 32768, &in) {
		return fail("Invalid SAML settings")
	}
	in.EntityID, in.ACSURL, in.MetadataURL = strings.TrimSpace(in.EntityID), strings.TrimSpace(in.ACSURL), strings.TrimSpace(in.MetadataURL)
	if in.EntityID == "" || len(in.EntityID) > 512 || strings.ContainsAny(in.EntityID, " \t\r\n") {
		return fail("Enter the platform's SAML entity ID")
	}
	if !validACS(in.ACSURL) {
		return fail("Enter the platform's HTTPS assertion consumer service (ACS) URL")
	}
	pasted := strings.TrimSpace(in.SigningCertificate) != ""
	if in.MetadataURL != "" && pasted {
		return fail("Enter " + p.Name + "'s SAML metadata URL or paste its signing certificate, not both")
	}
	now := time.Now()
	sp := models.SAMLServiceProvider{ProviderID: p.ID, EntityID: in.EntityID, ACSURL: in.ACSURL, MetadataURL: in.MetadataURL, ActorID: callerClaims(r).UserID, UpdatedAt: now}
	switch {
	case in.MetadataURL != "":
		certs, err := s.readSPSigningCertificates(r.Context(), in.MetadataURL, in.EntityID, in.ACSURL)
		if err != nil {
			return err
		}
		sp.SigningCertificates = strings.Join(certs, "\n")
		sp.MetadataReadAt, sp.MetadataTriedAt = &now, &now
	case pasted:
		certs, err := parseSigningCertificates(in.SigningCertificate)
		if err != nil {
			return err
		}
		sp.SigningCertificates = strings.Join(certs, "\n")
	default:
		// Saved again without either: a certificate pasted before is kept.
		if old, found, err := s.store.GetSAMLServiceProvider(r.Context(), p.ID); err != nil {
			return err
		} else if found && old.MetadataURL == "" {
			sp.SigningCertificates = old.SigningCertificates
		}
	}
	// A platform that starts its own sign-ins signs them: its signing
	// certificate, from its metadata or pasted, is required.
	if c, err := s.connector(p, providers.OpListCourses); err == nil {
		if _, started := c.(providers.SAMLPlatformStarted); started && sp.SigningCertificates == "" {
			return fail("Choose " + p.Name + "'s signing certificate file")
		}
	}
	if err := s.store.SaveSAMLServiceProvider(r.Context(), &sp); err != nil {
		return err
	}
	s.requestPlatformCheck(r.Context(), sp.ProviderID)
	writeData(w, http.StatusOK, spView(sp))
	return nil
}

// samlLaunch posts a signed assertion to p's assertion consumer service; the
// caller has already checked the resident's access to the course. A platform
// that completes only sign-ins it started (Essential Education) is instead
// sent the resident at its launch URL, with the course remembered for the
// sign-in it then asks UnlockEd for.
func (s *server) samlLaunch(w http.ResponseWriter, r *http.Request, p models.Platform, sp models.SAMLServiceProvider, course string) error {
	if err := s.samlReady(r.Context(), p, sp, callerClaims(r).FacilityID); err != nil {
		return err
	}
	if done, err := s.platformStartedLaunch(w, r, p, sp, course); done || err != nil {
		return err
	}
	idp, err := s.identityProvider()
	if err != nil {
		return err
	}
	courses, err := s.residentCourses(r, p.ID)
	if err != nil {
		return err
	}
	session, relayState, err := s.samlSession(r, p, course, courses)
	if err != nil {
		return err
	}
	// SAML limits the relay state UnlockEd sends to 80 bytes. A longer one
	// would refuse the whole sign-in, so the resident is signed in without
	// it and lands on the platform's home page instead of the course.
	if len(relayState) > saml.MaxRelayStateLength {
		slog.Warn("SAML relay state too long; signing in without it", "provider_id", p.ID, "course", course, "bytes", len(relayState), "limit", saml.MaxRelayStateLength)
		relayState = ""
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

// samlSession is who the resident is to p, as its connector describes them
// (providers.SAMLIdentifier), and where p should take them after signing in.
// course is empty for a sign-in the platform started.
func (s *server) samlSession(r *http.Request, p models.Platform, course string, courses []string) (*saml.Session, string, error) {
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
	res, err := s.store.GetResidentAtFacility(ctx, c.UserID, c.FacilityID)
	if notFound(err, "resident") {
		return nil, "", fail("Your UnlockEd account could not be read")
	}
	if err != nil {
		return nil, "", err
	}
	if res.KratosID == nil || *res.KratosID == "" {
		return nil, "", fail("Your UnlockEd account has no sign-in identity yet")
	}
	options, err := s.facilityOptions(ctx, p, conn, c.FacilityID)
	if err != nil {
		return nil, "", err
	}
	loginName, err := s.bindSAMLLogin(ctx, p, conn, res)
	if err != nil {
		return nil, "", err
	}
	subject, err := identifier.SAMLSubject(providers.SAMLStudent{ExternalID: *res.KratosID, Username: res.Username, LoginName: loginName, FirstName: res.NameFirst, LastName: res.NameLast, Course: course, Courses: courses, Options: options})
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

type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header         { return b.header }
func (b *bufferedResponse) Write(p []byte) (int, error) { return b.body.Write(p) }
func (b *bufferedResponse) WriteHeader(status int)      { b.status = status }

func randomID() string {
	b := make([]byte, 16)
	// rand.Read never fails since Go 1.24.
	_, _ = rand.Read(b)
	return "id-" + hex.EncodeToString(b)
}
