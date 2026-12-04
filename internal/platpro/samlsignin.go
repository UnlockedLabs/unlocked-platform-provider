package platpro

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/crewjam/saml"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const myLearningPath = "/learning-platforms/my-learning"

// handleSAMLSignIn is the SSOURL a platform sends a student to when it wants
// them signed in; launches come back here only from a platform that completes
// only sign-ins it started (Essential Education). Every request it can't
// answer, including one it can't check, ends on My Learning, not an error.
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
	// The course chosen in UnlockEd is forgotten only once its sign-in is
	// ready to send, so a request that fails can be tried again with it.
	if signIn.choice != nil {
		if err := s.DB.WithContext(r.Context()).Where("provider_id=? AND user_id=? AND course_id=? AND created_at=?", signIn.choice.ProviderID, signIn.choice.UserID, signIn.choice.CourseID, signIn.choice.CreatedAt).Delete(&samlLaunchChoice{}).Error; err != nil {
			slog.Warn("forget launched course", "provider_id", signIn.choice.ProviderID, "error", err)
		}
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
	s      *server
	r      *http.Request
	err    error
	choice *samlLaunchChoice
}

func (p *platformSession) GetSession(_ http.ResponseWriter, _ *http.Request, req *saml.IdpAuthnRequest) *saml.Session {
	session, err := p.s.platformStartedSession(p.r, req.ServiceProviderMetadata.EntityID, &p.choice)
	if err != nil {
		p.err = err
		return nil
	}
	return session
}

func (s *server) platformStartedSession(r *http.Request, entityID string, chosen **samlLaunchChoice) (*saml.Session, error) {
	ctx := r.Context()
	c := callerClaims(r)
	var sp samlServiceProvider
	if err := s.DB.WithContext(ctx).Where("entity_id=?", entityID).First(&sp).Error; err != nil {
		return nil, errors.New("unknown service provider")
	}
	// Without the platform's signing certificate, crewjam can't tell its
	// requests from forged ones.
	if sp.SigningCertificates == "" {
		return nil, errors.New("platform's signing certificate isn't saved")
	}
	p, err := s.enabledPlatform(ctx, sp.ProviderID)
	if err != nil {
		return nil, errors.New("platform not enabled")
	}
	if _, err := residentPolicyRole(s.DB.WithContext(ctx), sp.ProviderID, c.FacilityID); err != nil {
		return nil, err
	}
	courses, err := s.residentCourses(r, sp.ProviderID)
	if err != nil {
		return nil, err
	}
	if len(courses) == 0 {
		return nil, errors.New("no current course on this platform")
	}
	choice, err := s.launchChoice(r, sp.ProviderID, courses)
	if err != nil {
		return nil, err
	}
	course := ""
	if choice != nil {
		course, *chosen = choice.CourseID, choice
	}
	session, _, err := s.samlSession(r, p, course, courses)
	return session, err
}

// residentCourses uses the same rule My Learning lists by.
func (s *server) residentCourses(r *http.Request, provider uint) ([]string, error) {
	c := callerClaims(r)
	courses := []string{}
	err := s.DB.WithContext(r.Context()).Table("lms_course_assignments a").Joins(currentAccessJoins).
		Joins("JOIN users u ON u.id=a.user_id AND u.deleted_at IS NULL AND u.deactivated_at IS NULL").
		Where("a.provider_id=? AND a.facility_id=? AND a.user_id=? AND "+currentAccessWhere, provider, c.FacilityID, c.UserID).
		Order("a.course_id").Pluck("a.course_id", &courses).Error
	return courses, err
}

// launchFresh is how long a course chosen in UnlockEd is remembered for the
// sign-in the platform then asks for.
const launchFresh = 5 * time.Minute

type samlLaunchChoice struct {
	ProviderID uint `gorm:"primaryKey"`
	UserID     uint `gorm:"primaryKey"`
	CourseID   string
	CreatedAt  time.Time
}

func (samlLaunchChoice) TableName() string { return "lms_saml_launches" }

// platformStartedLaunch returns false for platforms that don't start their
// own sign-ins.
func (s *server) platformStartedLaunch(w http.ResponseWriter, r *http.Request, p platform, sp samlServiceProvider, course string) (bool, error) {
	conn, err := s.connector(p, providers.OpListCourses)
	if err != nil {
		return true, err
	}
	started, ok := conn.(providers.SAMLPlatformStarted)
	if !ok {
		return false, nil
	}
	launchURL, err := started.SAMLLaunchURL(sp.EntityID)
	if err != nil {
		return true, providerFailed(providers.OpLaunchStudent, err, "This platform's sign-in is not configured")
	}
	choice := samlLaunchChoice{ProviderID: p.ID, UserID: callerClaims(r).UserID, CourseID: course, CreatedAt: time.Now()}
	if err := s.DB.WithContext(r.Context()).Save(&choice).Error; err != nil {
		return true, err
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, launchURL, http.StatusSeeOther)
	return true, nil
}

// launchChoice is the course the caller chose on the platform within
// launchFresh, if it's still one of their courses. Nil, the platform started
// the sign-in on its own.
func (s *server) launchChoice(r *http.Request, provider uint, courses []string) (*samlLaunchChoice, error) {
	var choice samlLaunchChoice
	res := s.DB.WithContext(r.Context()).Where("provider_id=? AND user_id=?", provider, callerClaims(r).UserID).Limit(1).Find(&choice)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 || time.Since(choice.CreatedAt) > launchFresh || !slices.Contains(courses, choice.CourseID) {
		return nil, nil
	}
	return &choice, nil
}

// samlReady reports why residents at facility f can't yet open courses on p
// through sp, or nil when they can.
func (s *server) samlReady(ctx context.Context, p platform, sp samlServiceProvider, f uint) error {
	if _, err := s.identityProvider(); err != nil {
		return err
	}
	conn, err := s.connector(p, providers.OpListCourses)
	if err != nil {
		return err
	}
	if _, ok := conn.(providers.SAMLIdentifier); !ok {
		return fail("This platform's connector doesn't support SAML sign-in")
	}
	if _, err := s.facilityOptions(ctx, p, conn, f); err != nil {
		return err
	}
	if started, ok := conn.(providers.SAMLPlatformStarted); ok {
		if _, err := started.SAMLLaunchURL(sp.EntityID); err != nil {
			return fail("This platform's sign-in is not configured")
		}
		if sp.SigningCertificates == "" {
			return fail("This platform's sign-in is not configured")
		}
	}
	return nil
}
