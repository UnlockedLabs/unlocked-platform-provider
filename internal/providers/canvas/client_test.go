package canvas

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCoursesUseProviderCredentialAndFilterPublished(t *testing.T) {
	calls := 0
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer private-test-key" {
			t.Error("missing provider credential")
		}
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"id":3,"name":"Third","workflow_state":"available"}]`))
			return
		}
		w.Header().Set("Link", `</api/v1/accounts/1/courses?page=2>; rel="next"`)
		_, _ = w.Write([]byte(`[{"id":1,"name":"First","workflow_state":"available"},{"id":2,"name":"Draft","workflow_state":"unpublished"}]`))
	}))
	defer s.Close()
	c, e := NewClient(s.URL, "private-test-key", "1", s.Client().Transport)
	if e != nil {
		t.Fatal(e)
	}
	rows, e := c.PublishedCourses(context.Background())
	if e != nil || len(rows) != 2 || calls != 2 {
		t.Fatal(rows, e, calls)
	}
}
func TestUnsafePagingAndPartialFailureNeverReturnPartialResults(t *testing.T) {
	for _, mode := range []string{"cross-origin", "failure", "redirect", "cycle"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					w.WriteHeader(503)
					return
				}
				switch mode {
				case "cross-origin":
					w.Header().Set("Link", `<https://untrusted.invalid/courses>; rel="next"`)
				case "failure":
					w.Header().Set("Link", `<?page=2>; rel="next"`)
				case "redirect":
					http.Redirect(w, r, "https://untrusted.invalid/courses", http.StatusFound)
					return
				case "cycle":
					w.Header().Set("Link", `</api/v1/accounts/1/courses?per_page=100>; rel="next"`)
				}
				_, _ = w.Write([]byte(`[{"id":1,"name":"First","workflow_state":"available"}]`))
			}))
			defer s.Close()
			c, e := NewClient(s.URL, "private-test-key", "1", s.Client().Transport)
			if e != nil {
				t.Fatal(e)
			}
			if rows, e := c.PublishedCourses(context.Background()); e == nil || rows != nil {
				t.Fatal(rows, e)
			}
		})
	}
}
