package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewHandler(t *testing.T) {
	app := http.NewServeMux()
	app.HandleFunc("GET /api/platform-provider/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("app"))
	})
	h := NewHandler(Version{Version: "1.2.3", Commit: "abc", Branch: "main"}, app)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	if w := get("/api/healthcheck"); w.Code != http.StatusOK || w.Body.String() != "OK" {
		t.Fatalf("healthcheck = %d %q", w.Code, w.Body.String())
	}
	if w := get("/healthz"); w.Code != http.StatusOK || w.Body.String() != `{"status":"ok"}` {
		t.Fatalf("healthz = %d %q", w.Code, w.Body.String())
	}
	var v Version
	if w := get("/api/version"); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Version != "1.2.3" || v.Commit != "abc" || v.Branch != "main" {
		t.Fatalf("version = %d %q", w.Code, w.Body.String())
	}
	if w := get("/api/platform-provider/status"); w.Body.String() != "app" {
		t.Fatalf("app route = %d %q", w.Code, w.Body.String())
	}
	if w := get("/elsewhere"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown path = %d, want 404", w.Code)
	}
}

func TestVersionFromEnv(t *testing.T) {
	t.Setenv("APP_VERSION", "")
	t.Setenv("GIT_COMMIT", "abc")
	t.Setenv("GIT_BRANCH", "")
	if v := VersionFromEnv(); v.Version != "unknown" || v.Commit != "abc" || v.Branch != "unknown" {
		t.Fatalf("VersionFromEnv() = %+v", v)
	}
}
