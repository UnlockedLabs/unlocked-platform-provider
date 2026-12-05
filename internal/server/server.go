// Package server runs the service's HTTP servers: the health check, the
// version and a graceful stop.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"
)

// Version is what GET /api/version reports, the same JSON as core's.
type Version struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Branch  string `json:"branch"`
}

// VersionFromEnv reads the version, commit and branch the Dockerfile bakes
// into the image from its build args. Each is "unknown" when it isn't set.
func VersionFromEnv() Version {
	return Version{
		Version: envOr("APP_VERSION", "unknown"),
		Commit:  envOr("GIT_COMMIT", "unknown"),
		Branch:  envOr("GIT_BRANCH", "unknown"),
	}
}

// NewHandler returns app's routes with the health checks and the version.
func NewHandler(v Version, app http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", app)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	// The platform chart's readiness probe. Same path and body as core's.
	mux.HandleFunc("GET /api/healthcheck", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("OK"))
	})
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	})
	return mux
}

// Listener is one server for Serve to run. With CertFile and KeyFile it
// serves TLS.
type Listener struct {
	Name              string
	Server            *http.Server
	CertFile, KeyFile string
}

// Serve runs the listeners until ctx is canceled or one of them fails, then
// shuts them all down, giving requests in flight up to 10 seconds to finish.
func Serve(ctx context.Context, listeners ...Listener) error {
	if len(listeners) == 0 {
		return errors.New("no servers to run")
	}
	errs := make(chan error, len(listeners))
	for _, l := range listeners {
		go func() {
			slog.Info(l.Name+" listening", "addr", l.Server.Addr)
			if l.CertFile != "" {
				errs <- l.Server.ListenAndServeTLS(l.CertFile, l.KeyFile)
				return
			}
			errs <- l.Server.ListenAndServe()
		}()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, l := range listeners {
		_ = l.Server.Shutdown(shutdown)
	}
	return err
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
