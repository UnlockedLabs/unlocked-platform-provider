package platpro

import (
	"context"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// signInRotationDelay is how long a launch's password works.
const signInRotationDelay = 2 * time.Minute

type signInRotation struct {
	ProviderID uint   `gorm:"primaryKey"`
	StudentID  string `gorm:"primaryKey"`
	DueAt      time.Time
}

func (signInRotation) TableName() string { return "lms_sign_in_rotations" }

// launchMessage is what the launch page tells the My Learning page that
// opened it: the address to send the window to once signed in.
const launchMessage = "unlocked-lms-launch"

var signInPage = template.Must(template.New("signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="referrer" content="no-referrer">
<title>Opening your course</title></head>
<body><p>Opening your course…</p>
<form id="sign-in" method="POST" action="{{.Action}}">{{range $k, $v := .Fields}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}</form>
<script>
(function () {
  if (window.opener) {
    window.opener.postMessage({type: {{.Message}}, next: {{.Next}}}, window.location.origin);
  }
  document.getElementById("sign-in").submit();
})();
</script>
</body></html>`))

// writeSignInLaunch serves a platform with no single sign-on (Kolibri) a page
// that posts the one-time password the connector set; the My Learning page
// that opened the window then sends it to the course. The password is rotated
// after signInRotationDelay. The form and the course must both be on origin.
func (s *server) writeSignInLaunch(w http.ResponseWriter, r *http.Request, p platform, student, origin string, target providers.LaunchResult) error {
	expected, err := url.Parse(origin)
	if err != nil {
		return fail("Invalid platform launch destination")
	}
	action, err := url.Parse(target.SignIn.Action)
	if err != nil || action.Scheme != expected.Scheme || action.Host != expected.Host || action.User != nil {
		return fail("Invalid platform launch destination")
	}
	rotation := signInRotation{ProviderID: p.ID, StudentID: student, DueAt: time.Now().Add(signInRotationDelay)}
	if err := s.DB.WithContext(r.Context()).Clauses(clause.OnConflict{UpdateAll: true}).Create(&rotation).Error; err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	return signInPage.Execute(w, map[string]any{"Action": target.SignIn.Action, "Fields": target.SignIn.Fields, "Message": launchMessage, "Next": target.URL})
}

// rotateSignIns gives each account whose launch password is due a new one
// nobody is told. Failures retry on the next sweep.
func (s *server) rotateSignIns(ctx context.Context) {
	db := s.DB.WithContext(ctx)
	var due []signInRotation
	if err := db.Where("due_at <= ?", time.Now()).Order("due_at").Limit(100).Find(&due).Error; err != nil {
		slog.Warn("sign-in rotation: list", "error", err)
		return
	}
	for _, d := range due {
		p, err := s.platformForRotation(ctx, d.ProviderID)
		if err != nil {
			slog.Warn("sign-in rotation: platform", "provider_id", d.ProviderID, "error", err)
			continue
		}
		if p.ID != 0 {
			c, err := s.connector(p, providers.OpLaunchStudent)
			if err == nil {
				if ps, ok := c.(providers.PasswordSignIn); ok {
					err = ps.EndSignIn(ctx, d.StudentID)
				}
			}
			if err != nil {
				// The launch's password still works until this succeeds, so
				// it's an error; the next try is in 30 seconds.
				slog.Error("a sign-in password couldn't be replaced and still works; will retry", "provider_id", d.ProviderID, "error", err)
				db.Model(&signInRotation{}).Where("provider_id = ? AND student_id = ? AND due_at = ?", d.ProviderID, d.StudentID, d.DueAt).Update("due_at", time.Now().Add(30*time.Second))
				continue
			}
		}
		// A launch since the list was read pushed due_at out with a new
		// password; leave that row for its own rotation.
		if err := db.Where("provider_id = ? AND student_id = ? AND due_at = ?", d.ProviderID, d.StudentID, d.DueAt).Delete(&signInRotation{}).Error; err != nil {
			slog.Warn("sign-in rotation: remove", "provider_id", d.ProviderID, "error", err)
		}
	}
}

// platformForRotation returns platform id even when it has been deleted
// from Platform Setup, since a password set before that still works on the
// platform. A zero platform means its row is gone: nothing can be rotated.
func (s *server) platformForRotation(ctx context.Context, id uint) (platform, error) {
	list, err := s.loadPlatforms(s.DB.WithContext(ctx).Unscoped().Where("id = ?", id))
	if err != nil || len(list) == 0 {
		return platform{}, err
	}
	return list[0], nil
}
