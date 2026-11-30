package platpro

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/crewjam/saml"
)

// Sign-in a platform starts. UnlockEd's metadata names a sign-in address
// (SSOURL) that a platform sends a student to when it wants them signed in:
// for example, a resident whose Blackboard session ran out who chooses
// UnlockEd on Learn's sign-in page. Launching from UnlockEd doesn't use it.
//
// The request reaches this service through core, so the resident is signed
// in to UnlockEd. A resident with current access to a course on that platform
// is signed in to it and returned to where the platform asked. Every other
// request, including one this service can't check, ends on the resident's
// Learning Platforms page in UnlockEd instead of an error.

// myLearningPath is the resident's Learning Platforms page in UnlockEd.
const myLearningPath = "/learning-platforms/my-learning"

func (s *server) handleSAMLSignIn(w http.ResponseWriter, r *http.Request) error {
	if err := s.platformStartedSignIn(w, r); err != nil {
		slog.Info("platform-started SAML sign-in sent to UnlockEd", "reason", err)
		http.Redirect(w, r, myLearningPath, http.StatusSeeOther)
	}
	return nil
}

// platformStartedSignIn answers the platform's request with a signed
// response, or returns why it didn't, having written nothing.
func (s *server) platformStartedSignIn(w http.ResponseWriter, r *http.Request) error {
	if callerClaims(r).Role != users.Student {
		return errors.New("not a resident")
	}
	idp, err := s.identityProvider()
	if err != nil {
		return err
	}
	signIn := &platformSession{s: s, r: r}
	idp.SessionProvider = signIn
	rec := &bufferedResponse{header: http.Header{}, status: http.StatusOK}
	idp.ServeSSO(rec, r)
	if signIn.err != nil {
		return signIn.err
	}
	if rec.status != http.StatusOK || rec.body.Len() == 0 {
		return errors.New("the platform's sign-in request was refused")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(rec.body.Bytes())
	return err
}

// platformSession decides who the resident is to the platform that sent a
// request crewjam has validated: a known service provider, signed if it says
// it signs, asking for its own registered ACS.
type platformSession struct {
	s   *server
	r   *http.Request
	err error
}

func (p *platformSession) GetSession(_ http.ResponseWriter, _ *http.Request, req *saml.IdpAuthnRequest) *saml.Session {
	session, err := p.s.platformStartedSession(p.r, req.ServiceProviderMetadata.EntityID)
	if err != nil {
		p.err = err
		return nil
	}
	return session
}

// platformStartedSession is the resident's session for the platform whose
// service provider is entityID, when they have current access to a course
// there.
func (s *server) platformStartedSession(r *http.Request, entityID string) (*saml.Session, error) {
	ctx := r.Context()
	c := callerClaims(r)
	var sp samlServiceProvider
	if err := s.DB.WithContext(ctx).Where("entity_id=?", entityID).First(&sp).Error; err != nil {
		return nil, errors.New("unknown service provider")
	}
	p, err := s.enabledPlatform(ctx, sp.ProviderID)
	if err != nil {
		return nil, errors.New("platform not enabled")
	}
	if _, err := residentPolicyRole(s.DB.WithContext(ctx), sp.ProviderID, c.FacilityID); err != nil {
		return nil, err
	}
	var count int64
	err = s.DB.WithContext(ctx).Table("lms_course_assignments a").Joins(currentAccessJoins).
		Joins("JOIN users u ON u.id=a.user_id AND u.deleted_at IS NULL AND u.deactivated_at IS NULL").
		Where("a.provider_id=? AND a.facility_id=? AND a.user_id=? AND "+currentAccessWhere, sp.ProviderID, c.FacilityID, c.UserID).
		Count(&count).Error
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, errors.New("no current course on this platform")
	}
	session, _, err := s.samlSession(r, p, "")
	return session, err
}
