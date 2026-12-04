package canvas

import (
	"net/url"
	"testing"
)

func TestCanvasLaunchUsesOIDCAndCourseReturn(t *testing.T) {
	raw, e := LaunchURL("https://canvas.example.org", "3", "5")
	if e != nil {
		t.Fatal(e)
	}
	u, _ := url.Parse(raw)
	if u.Path != "/login/openid_connect/3" || u.Query().Get("target_link_uri") != "/courses/5" {
		t.Fatal(raw)
	}
	for _, origin := range []string{"http://example.org", "https://user:pass@example.org", "https://example.org/path", "https://example.org?to=elsewhere", "javascript:alert(1)"} {
		if _, e := LaunchURL(origin, "3", "5"); e == nil {
			t.Fatal("unsafe launch origin", origin)
		}
	}
	if _, e := LaunchURL("http://127.0.0.1:8087", "3", "5"); e != nil {
		t.Fatal("local demonstration rejected", e)
	}
	if _, e := LaunchURL("https://example.org", "3", "../admin"); e == nil {
		t.Fatal("invalid course accepted")
	}
}
