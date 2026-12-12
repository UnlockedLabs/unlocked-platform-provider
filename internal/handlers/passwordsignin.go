package handlers

import (
	"html/template"
	"net/http"
	"net/url"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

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
// that opened the window then sends it to the course. The password works until
// the resident's next launch sets another, or their last class is removed:
// changing it sooner would end the session the form started, since Kolibri
// signs a user out when their password changes. The form and the course must
// both be on origin.
func (s *server) writeSignInLaunch(w http.ResponseWriter, r *http.Request, p models.Platform, student, origin string, target providers.LaunchResult) error {
	expected, err := url.Parse(origin)
	if err != nil {
		return fail("Invalid platform launch destination")
	}
	action, err := url.Parse(target.SignIn.Action)
	if err != nil || action.Scheme != expected.Scheme || action.Host != expected.Host || action.User != nil {
		return fail("Invalid platform launch destination")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	return signInPage.Execute(w, map[string]any{"Action": target.SignIn.Action, "Fields": target.SignIn.Fields, "Message": launchMessage, "Next": target.URL})
}
