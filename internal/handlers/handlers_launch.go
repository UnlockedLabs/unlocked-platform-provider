package handlers

import (
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
)

// validBrowserOrigin accepts an HTTPS origin with no path, query or
// credentials; plain HTTP only for a loopback demonstration.
func validBrowserOrigin(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	local := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		local = ip.IsLoopback()
	}
	return u.Scheme == "https" || u.Scheme == "http" && local
}

func (s *server) handleLaunchConfigs(w http.ResponseWriter, r *http.Request) error {
	rows := []models.LaunchConfig{}
	if e := s.DB.WithContext(r.Context()).Find(&rows).Error; e != nil {
		return e
	}
	writeData(w, http.StatusOK, rows)
	return nil
}

func (s *server) handleLaunchConfigSave(w http.ResponseWriter, r *http.Request) error {
	var in models.LaunchConfig
	if !decode(w, r, 4096, &in) || in.ProviderID == 0 || !validBrowserOrigin(in.PublicOrigin) {
		return fail("Enter the public HTTPS LMS origin, without a path; HTTP is accepted only for a local loopback demonstration")
	}
	p, found, err := s.anyPlatform(r.Context(), in.ProviderID)
	if err != nil {
		return err
	} else if !found {
		return fail("Platform not found")
	}
	in.ActorID = callerClaims(r).UserID
	in.UpdatedAt = time.Now()
	if e := s.DB.WithContext(r.Context()).Save(&in).Error; e != nil {
		return e
	}
	if e := s.syncRedirectURIs(r.Context(), p); e != nil {
		slog.Warn("sign-on redirect update failed", "platform", p.ID, "error", e)
		return fail("Browser address saved, but UnlockEd's sign-in server could not be updated with it. Save again, and contact support if it continues.")
	}
	writeData(w, http.StatusOK, in)
	return nil
}

// residentHasCourse reports whether the caller has current, approved,
// seated access to the course: the same rule My Learning lists by.
func (s *server) residentHasCourse(r *http.Request, provider uint, course string) (bool, error) {
	c := callerClaims(r)
	var count int64
	e := s.DB.WithContext(r.Context()).Table("lms_course_assignments a").Joins(currentAccessJoins).
		Joins("JOIN users u ON u.id=a.user_id AND u.deleted_at IS NULL AND u.deactivated_at IS NULL").
		Where("a.provider_id=? AND a.facility_id=? AND a.user_id=? AND a.course_id=? AND "+currentAccessWhere, provider, c.FacilityID, c.UserID, course).
		Count(&count).Error
	return count > 0, e
}

// handleLaunch redirects the resident to the course in the LMS. Only the
// resident's own current assignment may be launched, and only to the saved
// resident-facing origin.
func (s *server) handleLaunch(w http.ResponseWriter, r *http.Request) error {
	c := callerClaims(r)
	if c.Role != users.Student {
		return fail("Resident launch only")
	}
	id, ok := pathID(r, "id")
	if !ok {
		return fail("Invalid platform")
	}
	course := r.PathValue("course")
	ctx := r.Context()
	db := s.DB.WithContext(ctx)
	if _, e := residentPolicyRole(db, id, c.FacilityID); e != nil {
		return e
	}
	allowed, e := s.residentHasCourse(r, id, course)
	if e != nil {
		return e
	}
	if !allowed {
		return fail("This course has not been approved and assigned to you")
	}
	// Platforms whose students sign in with SAML are sent a signed
	// assertion instead of a redirect.
	if sp, found, e := s.samlServiceProviderFor(ctx, id); e != nil {
		return e
	} else if found {
		p, e := s.enabledPlatform(ctx, id)
		if e != nil {
			return fail("Platform sign-in is not configured")
		}
		return s.samlLaunch(w, r, p, sp, course)
	}
	var config models.LaunchConfig
	if db.Where("provider_id=?", id).First(&config).Error != nil {
		return fail("Staff must finish configuring platform launch")
	}
	p, e := s.enabledPlatform(ctx, id)
	if e != nil {
		return fail("Platform sign-in is not configured")
	}
	account, found, e := accountFor(db, id, c.UserID)
	if e != nil {
		return e
	}
	if !found {
		return fail("Your LMS account link is not ready")
	}
	conn, e := s.connector(p, providers.OpLaunchStudent)
	if e != nil {
		return e
	}
	options := platformOptions(p)
	options[canvas.OptionBrowserOrigin] = config.PublicOrigin
	target, e := conn.LaunchStudent(ctx, providers.LaunchRequest{StudentID: account.ExternalUserID, CourseID: course, Options: options})
	if e != nil {
		return providerFailed(providers.OpLaunchStudent, e, "Platform launch could not be prepared")
	}
	expected, _ := url.Parse(config.PublicOrigin)
	actual, e := url.Parse(target.URL)
	if e != nil || actual.Scheme != expected.Scheme || actual.Host != expected.Host || actual.User != nil {
		return fail("Invalid platform launch destination")
	}
	if target.SignIn != nil {
		return s.writeSignInLaunch(w, r, p, account.ExternalUserID, config.PublicOrigin, target)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, actual.String(), http.StatusSeeOther)
	return nil
}

type courseProgress struct {
	Available bool `json:"available"`
	Completed int  `json:"completed"`
	Total     int  `json:"total"`
}

// handleCourseProgress reads only the caller's own progress in a course they
// currently have access to; anything inconsistent reads as unavailable.
func (s *server) handleCourseProgress(w http.ResponseWriter, r *http.Request) error {
	c := callerClaims(r)
	if c.Role != users.Student {
		return fail("Resident access only")
	}
	id, ok := pathID(r, "id")
	course := r.PathValue("course")
	if !ok || course == "" || len(course) > 128 {
		return fail("Invalid course")
	}
	allowed, e := s.residentHasCourse(r, id, course)
	if e != nil {
		return e
	}
	if !allowed {
		return fail("This course has not been approved and assigned to you")
	}
	ctx := r.Context()
	p, e := s.enabledPlatform(ctx, id)
	if e != nil {
		return fail("Platform unavailable")
	}
	unavailable := courseProgress{}
	account, found, e := accountFor(s.DB.WithContext(ctx), id, c.UserID)
	if e != nil || !found {
		writeData(w, http.StatusOK, unavailable)
		return nil
	}
	conn, e := s.connector(p, providers.OpReadProgress)
	if e != nil {
		writeData(w, http.StatusOK, unavailable)
		return nil
	}
	got, e := conn.ReadProgress(ctx, providers.LearningRecordQuery{StudentID: account.ExternalUserID, CourseID: course})
	if e != nil || !got.Available || got.Completed == nil || got.Total == nil {
		writeData(w, http.StatusOK, unavailable)
		return nil
	}
	out := courseProgress{Available: true, Completed: *got.Completed, Total: *got.Total}
	if out.Completed < 0 || out.Total <= 0 || out.Completed > out.Total {
		writeData(w, http.StatusOK, unavailable)
		return nil
	}
	writeData(w, http.StatusOK, out)
	return nil
}
