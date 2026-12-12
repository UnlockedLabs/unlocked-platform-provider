package handlers

import (
	"context"
	"encoding/xml"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewjam/saml"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
)

// idpMetadata is the identity provider's metadata as platforms are given
// it. Platforms send residents to UnlockEd with a plain link
// (HTTP-Redirect): a form posted from the platform's site can't work,
// because the browser leaves the resident's UnlockEd login off a cross-site
// POST and core refuses one without its CSRF token.
func (s *server) idpMetadata() (*saml.IdentityProvider, string, error) {
	idp, err := s.identityProvider()
	if err != nil {
		return nil, "", err
	}
	meta := idp.Metadata()
	for i := range meta.IDPSSODescriptors {
		sso := meta.IDPSSODescriptors[i].SingleSignOnServices[:0]
		for _, e := range meta.IDPSSODescriptors[i].SingleSignOnServices {
			if e.Binding == saml.HTTPRedirectBinding {
				sso = append(sso, e)
			}
		}
		meta.IDPSSODescriptors[i].SingleSignOnServices = sso
	}
	md, err := xml.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, "", err
	}
	return idp, xml.Header + string(md), nil
}

// handleSAMLRegister sets up resident sign-in on a platform whose connector
// registers UnlockEd itself (Canvas): it saves UnlockEd's identity provider
// in the platform and the platform's SAML settings here.
func (s *server) handleSAMLRegister(w http.ResponseWriter, r *http.Request) error {
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid provider")
	}
	p, found, err := s.anyPlatform(r.Context(), id)
	if err != nil {
		return err
	} else if !found {
		return fail("Provider not found")
	}
	sp, logins, err := s.registerSAML(r.Context(), p, callerClaims(r).UserID)
	if err != nil {
		return err
	}
	view := spView(sp)
	view["logins"] = logins
	writeData(w, http.StatusOK, view)
	return nil
}

// registerTime bounds registering with the platform and loginMoveTime
// moving residents' logins after it, so setup answers within the page's 30
// seconds; logins left are moved at launch or by setting up again.
const (
	registerTime  = 12 * time.Second
	loginMoveTime = 12 * time.Second
)

// registerSAML registers UnlockEd with p, which must have a resident
// browser address, and saves what p answers. Doing it again updates both,
// such as after the browser address changes. It then moves linked residents'
// logins to the registration (moveSAMLLogins). One registration of p runs
// at a time, so two at once can't each add a provider to the platform.
func (s *server) registerSAML(ctx context.Context, p models.Platform, actor uint) (sp models.SAMLServiceProvider, logins providers.SAMLLoginsBound, err error) {
	err = s.store.TryWithSignOnLock(ctx, p.ID, func() error {
		regCtx, cancel := context.WithTimeout(ctx, registerTime)
		defer cancel()
		var id string
		sp, id, err = s.saveSAMLRegistration(regCtx, p, actor)
		if err != nil {
			if regCtx.Err() != nil && ctx.Err() == nil {
				return fail(p.Name + " didn't answer in time. Try setting up resident sign-in again.")
			}
			return err
		}
		p.ExternalAuthProviderID = id
		s.requestPlatformCheck(ctx, p.ID)
		logins = s.moveSAMLLogins(ctx, p)
		return nil
	})
	return sp, logins, err
}

func (s *server) saveSAMLRegistration(ctx context.Context, p models.Platform, actor uint) (models.SAMLServiceProvider, string, error) {
	conn, err := s.connector(p, providers.OpCheckConfiguration)
	if err != nil {
		return models.SAMLServiceProvider{}, "", err
	}
	reg, ok := conn.(providers.SAMLRegistrar)
	if !ok {
		return models.SAMLServiceProvider{}, "", fail("Set up " + p.Name + "'s resident sign-in by entering its SAML settings")
	}
	origin, err := s.store.GetBrowserOrigin(ctx, p.ID)
	if err != nil {
		return models.SAMLServiceProvider{}, "", err
	}
	if !validBrowserOrigin(origin) {
		return models.SAMLServiceProvider{}, "", fail("Save " + p.Name + "'s resident browser address before setting up resident sign-in")
	}
	idp, metadata, err := s.idpMetadata()
	if err != nil {
		return models.SAMLServiceProvider{}, "", err
	}
	options := platformOptions(p)
	options[canvas.OptionBrowserOrigin] = origin
	got, err := reg.RegisterSAML(ctx, providers.SAMLRegistration{IdPMetadata: metadata, IdPEntityID: idp.MetadataURL.String(), ExistingID: p.ExternalAuthProviderID, Options: options})
	if err != nil {
		// The connector's messages are written for the system admins who
		// set platforms up.
		slog.Warn("SAML registration failed", "provider_id", p.ID, "error", err)
		return models.SAMLServiceProvider{}, "", fail(err.Error())
	}
	if !numericID(got.ID) || got.EntityID == "" || len(got.EntityID) > 512 || !validACS(got.ACSURL) {
		slog.Warn("SAML registration answered without usable settings", "provider_id", p.ID, "entity_id", got.EntityID, "acs_url", got.ACSURL)
		return models.SAMLServiceProvider{}, "", fail(p.Name + " didn't return the SAML settings UnlockEd needs")
	}
	sp := models.SAMLServiceProvider{ProviderID: p.ID, EntityID: got.EntityID, ACSURL: got.ACSURL, SigningCertificates: strings.Join(got.SigningCertificates, "\n"), ActorID: actor, UpdatedAt: time.Now()}
	if err := s.store.SaveSAMLRegistration(ctx, &sp, got.ID); err != nil {
		return models.SAMLServiceProvider{}, "", err
	}
	return sp, got.ID, nil
}

// moveSAMLLogins moves every linked resident's login on p to UnlockEd's
// registration, for connectors that need it (providers.SAMLLoginBinder), so
// removing the sign-in it replaced doesn't remove them. It's best effort:
// what it can't do in loginMoveTime is moved at each resident's launch.
func (s *server) moveSAMLLogins(ctx context.Context, p models.Platform) providers.SAMLLoginsBound {
	conn, err := s.connector(p, providers.OpCheckConfiguration)
	if err != nil {
		return providers.SAMLLoginsBound{}
	}
	binder, ok := conn.(providers.SAMLLoginBinder)
	if !ok {
		return providers.SAMLLoginsBound{}
	}
	rows, err := s.store.GetResidentLinks(ctx, p.ID)
	if err != nil {
		slog.Warn("list residents' logins to move", "provider_id", p.ID, "error", err)
		return providers.SAMLLoginsBound{}
	}
	if len(rows) == 0 {
		return providers.SAMLLoginsBound{}
	}
	logins := make([]providers.SAMLLogin, 0, len(rows))
	for _, m := range rows {
		l := providers.SAMLLogin{StudentID: m.ExternalUserID, Username: m.ExternalUsername}
		if m.ExternalLoginID != nil {
			l.LoginID = *m.ExternalLoginID
		}
		logins = append(logins, l)
	}
	ctx, cancel := context.WithTimeout(ctx, loginMoveTime)
	defer cancel()
	got, err := binder.BindSAMLLogins(ctx, logins, platformOptions(p))
	if err != nil {
		slog.Warn("move residents' logins", "provider_id", p.ID, "error", err)
		return providers.SAMLLoginsBound{Left: len(logins)}
	}
	if got.Left > 0 {
		slog.Warn("some residents' logins weren't moved", "provider_id", p.ID, "moved", got.Moved, "left", got.Left)
	}
	return got
}

// bindSAMLLogin points the resident's login on p at UnlockEd's registration,
// for connectors that need it (providers.SAMLLoginBinder), such as a login
// made for the sign-in SAML replaced, and returns the login's name.
func (s *server) bindSAMLLogin(ctx context.Context, p models.Platform, conn providers.Connector, res models.Resident) (string, error) {
	binder, ok := conn.(providers.SAMLLoginBinder)
	if !ok {
		return "", nil
	}
	account, found, err := s.store.GetResidentAccount(ctx, p.ID, res.ID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fail("Your LMS account link is not ready")
	}
	login := ""
	if account.ExternalLoginID != nil {
		login = *account.ExternalLoginID
	}
	name, err := binder.BindSAMLLogin(ctx, providers.SAMLLogin{StudentID: account.ExternalUserID, LoginID: login, Username: account.ExternalUsername, Options: platformOptions(p)})
	if err != nil {
		return "", providerFailed(providers.OpLaunchStudent, err, "Your sign-in to this platform could not be prepared")
	}
	return name, nil
}

func numericID(s string) bool {
	if s == "" || len(s) > 19 {
		return false
	}
	for i, c := range s {
		if c < '0' || c > '9' || (i == 0 && c == '0') {
			return false
		}
	}
	return true
}
