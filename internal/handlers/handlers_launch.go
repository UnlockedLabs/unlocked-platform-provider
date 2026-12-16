package handlers

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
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
	rows, e := s.store.GetLaunchConfigs(r.Context())
	if e != nil {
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
	if e := s.store.SaveLaunchConfig(r.Context(), &in); e != nil {
		return e
	}
	s.requestPlatformCheck(r.Context(), p.ID)
	// Canvas receives sign-ins at its browser address, so a platform whose
	// sign-in is already set up is registered again with the new one. The
	// answer then says how many residents' logins were left to move. The
	// address stays saved when that fails, and Warning says so.
	view := struct {
		models.LaunchConfig
		Logins  *providers.SAMLLoginsBound `json:"logins,omitempty"`
		Warning string                     `json:"warning,omitempty"`
	}{LaunchConfig: in}
	if _, found, e := s.store.GetSAMLServiceProvider(r.Context(), p.ID); e != nil {
		return e
	} else if found {
		if c, e := s.connector(p, providers.OpCheckConfiguration); e == nil {
			if _, registrar := c.(providers.SAMLRegistrar); registrar {
				_, logins, e := s.registerSAML(r.Context(), p, in.ActorID)
				if e != nil {
					slog.Warn("SAML registration after a browser address change failed", "platform", p.ID, "error", e)
					view.Warning = "Browser address saved, but resident sign-in couldn't be updated with it. Set up resident sign-in again."
					var ue userError
					if errors.As(e, &ue) {
						view.Warning = "Browser address saved, but resident sign-in couldn't be updated with it: " + string(ue)
					}
				} else {
					view.Logins = &logins
				}
			}
		}
	}
	writeData(w, http.StatusOK, view)
	return nil
}

// residentHasCourse reports whether the caller has current, approved,
// seated access to the course: the same rule My Learning lists by.
func (s *server) residentHasCourse(r *http.Request, provider uint, course string) (bool, error) {
	c := callerClaims(r)
	today, err := rules.FacilityToday(r.Context(), s.store, c.FacilityID)
	if err != nil {
		return false, err
	}
	return s.store.ResidentHasCourse(r.Context(), provider, c.FacilityID, c.UserID, course, today)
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
	if e := rules.CheckResidentRestrictions(ctx, s.store, id, c.FacilityID, c.UserID); e != nil {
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
	if sp, found, e := s.store.GetSAMLServiceProvider(ctx, id); e != nil {
		return e
	} else if found {
		p, e := s.enabledPlatform(ctx, id)
		if e != nil {
			return pageOr(e, "Platform sign-in is not configured")
		}
		return s.samlLaunch(w, r, p, sp, course)
	}
	config, e := s.store.GetLaunchConfig(ctx, id)
	if e != nil {
		return e
	}
	p, e := s.enabledPlatform(ctx, id)
	if e != nil {
		return pageOr(e, "Platform sign-in is not configured")
	}
	// A platform that signs residents in through SAML launches above once
	// its sign-in is set up.
	if conn, e := s.connector(p, providers.OpCheckConfiguration); e == nil {
		if _, registrar := conn.(providers.SAMLRegistrar); registrar {
			return fail("Staff must finish setting up resident sign-in for this platform")
		}
	}
	conn, e := s.connector(p, providers.OpLaunchStudent)
	if e != nil {
		return e
	}
	var account models.UserMapping
	var target providers.LaunchResult
	prepare := func(adopt func() error) error {
		if e := adopt(); e != nil {
			return e
		}
		var found bool
		var e error
		if account, found, e = s.store.GetSignInAccount(ctx, id, c.UserID); e != nil {
			return e
		}
		if !found {
			return fail("Your LMS account link is not ready")
		}
		options := platformOptions(p)
		options[canvas.OptionBrowserOrigin] = config.PublicOrigin
		if target, e = conn.LaunchStudent(ctx, providers.LaunchRequest{StudentID: account.ExternalUserID, CourseID: course, Options: options}); e != nil {
			return providerFailed(providers.OpLaunchStudent, e, "Platform launch could not be prepared")
		}
		return nil
	}
	if _, password := conn.(providers.PasswordSignIn); password {
		// Ending access replaces the password to sign the resident out, so
		// the new one is set holding the resident's lock, once the course is
		// checked again: access can't end between the check and the password.
		e = s.store.WithResidentLock(ctx, id, c.UserID, func() error {
			if allowed, e := s.residentHasCourse(r, id, course); e != nil || !allowed {
				if e != nil {
					return e
				}
				return fail("This course has not been approved and assigned to you")
			}
			return prepare(func() error { return s.adoptOldAccount(ctx, conn, id, c.UserID) })
		})
	} else {
		e = prepare(func() error { return s.adoptOldAccountLocked(ctx, conn, id, c.UserID) })
	}
	if e != nil {
		return e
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

// courseProgress is completed of total parts, and Percent, when the
// platform reports it, how far through the course the resident is overall,
// which counts parts begun but not finished.
type courseProgress struct {
	Available bool     `json:"available"`
	Completed int      `json:"completed"`
	Total     int      `json:"total"`
	Percent   *float64 `json:"percent,omitempty"`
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
		return pageOr(e, "Platform unavailable")
	}
	unavailable := courseProgress{}
	account, found, e := s.store.GetResidentAccount(ctx, id, c.UserID)
	if e != nil {
		return e
	}
	if !found {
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
	if p := got.Percent; p != nil && *p >= 0 && *p <= 100 {
		out.Percent = p
	}
	writeData(w, http.StatusOK, out)
	return nil
}
