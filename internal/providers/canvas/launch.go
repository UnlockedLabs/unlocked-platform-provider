package canvas

import (
	"errors"
	"net"
	"net/url"
)

// LaunchURL is Canvas's sign-in through the OpenID Connect provider
// authProvider, which then returns the resident to course.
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
	// A full URL can be dropped by Canvas's host/port return-to validation;
	// a path on its own origin is always accepted.
	q := url.Values{"target_link_uri": {"/courses/" + course}}
	u.RawQuery = q.Encode()
	return u.String(), nil
}
