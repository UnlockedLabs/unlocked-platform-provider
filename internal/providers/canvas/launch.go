package canvas

import (
	"errors"
	"net"
	"net/url"
)

// LaunchURL is where a resident's browser goes to open course: Canvas's
// sign-in through the account's OpenID Connect provider authProvider, which
// returns to the course. origin is the resident-facing Canvas address, which
// may differ from the API address. Ported from UnlockEdLMSConnector.
func LaunchURL(origin, authProvider, course string) (string, error) {
	u, e := url.Parse(origin)
	if e != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || !numeric.MatchString(authProvider) || !numeric.MatchString(course) {
		return "", errors.New("Invalid Canvas browser launch configuration")
	}
	local := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		local = ip.IsLoopback()
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return "", errors.New("Canvas browser launch requires HTTPS")
	}
	u.Path = "/login/openid_connect/" + authProvider
	// Canvas accepts an absolute path on its current origin. A full URL
	// can be dropped by its host/port return-to validation.
	q := url.Values{"target_link_uri": {"/courses/" + course}}
	u.RawQuery = q.Encode()
	return u.String(), nil
}
