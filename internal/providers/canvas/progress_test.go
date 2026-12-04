package canvas

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProgressIsReadOnlyAndValidatesRequirements(t *testing.T) {
	for _, tc := range []struct {
		name, body         string
		code               int
		available, wantErr bool
		completed, total   int
	}{
		{"partial", `{"requirement_count":10,"requirement_completed_count":3}`, 200, true, false, 3, 10},
		{"complete", `{"requirement_count":2,"requirement_completed_count":2}`, 200, true, false, 2, 2},
		{"not started", `{"requirement_count":2,"requirement_completed_count":0}`, 200, true, false, 0, 2},
		{"no requirements", `{"requirement_count":0,"requirement_completed_count":0}`, 200, false, false, 0, 0},
		{"missing", `{}`, 200, false, true, 0, 0},
		{"null", `{"requirement_count":null,"requirement_completed_count":0}`, 200, false, true, 0, 0},
		{"inconsistent", `{"requirement_count":2,"requirement_completed_count":3}`, 200, false, true, 0, 0},
		{"negative", `{"requirement_count":2,"requirement_completed_count":-1}`, 200, false, true, 0, 0},
		{"denied", `{}`, 403, false, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" || r.URL.RequestURI() != "/api/v1/courses/5/users/22/progress" || r.Header.Get("Authorization") != "Bearer fixture-key" {
					t.Error("wrong progress request")
				}
				w.WriteHeader(tc.code)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer up.Close()
			c, _ := NewClient(up.URL, "fixture-key", "1", up.Client().Transport)
			p, e := c.Progress(context.Background(), "5", "22")
			if (e != nil) != tc.wantErr || p.Available != tc.available || p.Completed != tc.completed || p.Total != tc.total {
				t.Fatalf("unexpected result %+v, %v", p, e)
			}
			if calls != 1 {
				t.Fatal("unexpected request count")
			}
			if _, e = c.Progress(context.Background(), "../5", "22"); e == nil || calls != 1 {
				t.Fatal("invalid identity reached upstream")
			}
		})
	}
}
