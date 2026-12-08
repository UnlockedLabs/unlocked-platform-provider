// Command app is the platform provider's one binary: "app serve" runs the
// /api/platform-provider API core forwards to (and the optional signed /v1
// API), "app worker" applies queued platform changes and runs the sweeps, and
// "app migrate" migrates the database ("app migrate-reset" rolls it back, for
// development resets). serve and worker wait for the
// migrations and stop cleanly on SIGINT or SIGTERM.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/httpapi"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/platpro"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const usage = "usage: app serve | app worker | app migrate | app migrate-reset"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:])
	// A stop while it waits for the migrations is a clean stop.
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		slog.Info("stopped before it started")
		return
	}
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "serve":
		return serve(ctx)
	case "worker":
		return work(ctx)
	case "migrate":
		return migrate(ctx)
	case "migrate-reset":
		return migrateReset(ctx)
	default:
		return fmt.Errorf("unknown command %q: %s", args[0], usage)
	}
}

// migrate applies the migrations. 00001 moves tables core created out of
// public, so core's migrations have to run first.
func migrate(ctx context.Context) error {
	db, err := database.Open(ctx, os.Getenv("PLATFORM_PROVIDER_DSN"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := database.Migrate(ctx, db); err != nil {
		return err
	}
	slog.Info("migrations completed")
	return nil
}

// migrateReset rolls back every migration, for core's `make migrate-fresh`.
// It drops every agreement, seat and enrollment record, so it runs only with
// APP_ENV=dev, as Provider Platforms' does.
func migrateReset(ctx context.Context) error {
	if os.Getenv("APP_ENV") != "dev" {
		return errors.New("migrate-reset drops the Learning Platforms tables, so it runs only with APP_ENV=dev")
	}
	db, err := database.Open(ctx, os.Getenv("PLATFORM_PROVIDER_DSN"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := database.Reset(ctx, db); err != nil {
		return err
	}
	slog.Info("migrations rolled back")
	return nil
}

// serve runs /api/platform-provider when PLATFORM_PROVIDER_TOKEN and
// PLATFORM_PROVIDER_DSN are set, and the signed /v1 API when
// UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY
// are. Like UnlockEd's other services, /api/platform-provider is plain HTTP on
// the private network and accepts only core's service token.
func serve(ctx context.Context) error {
	registry := httpapi.DefaultRegistry()
	origins := allowedOrigins()
	errs := make(chan error, 2)
	var servers []*http.Server
	token, dsn := os.Getenv("PLATFORM_PROVIDER_TOKEN"), os.Getenv("PLATFORM_PROVIDER_DSN")
	if token != "" || dsn != "" {
		if token == "" || dsn == "" {
			return errors.New("PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN must be set together")
		}
		cfg, closeDB, err := platformConfig(ctx, token, dsn, origins, registry)
		if err != nil {
			return err
		}
		defer closeDB()
		go platpro.ReconcileSignOn(ctx, cfg)
		s := &http.Server{Addr: envOr("PLATFORM_PROVIDER_LISTEN", ":8080"), Handler: apiMux(cfg), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 * 1024}
		servers = append(servers, s)
		go func() {
			slog.Info("/api/platform-provider listening", "addr", s.Addr)
			errs <- s.ListenAndServe()
		}()
	} else {
		slog.Info("PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN not set; /api/platform-provider is disabled")
	}
	signed, err := signedAPI(registry, origins, errs)
	if err != nil {
		return err
	}
	if signed != nil {
		servers = append(servers, signed)
	}
	if len(servers) == 0 {
		return errors.New("nothing to serve: set PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN for /api/platform-provider, or UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY for the signed /v1 API")
	}
	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdown)
	}
	return nil
}

// work runs the worker: queued suspensions and resumes, the sweeps and
// sign-in password rotation.
func work(ctx context.Context) error {
	dsn := os.Getenv("PLATFORM_PROVIDER_DSN")
	if dsn == "" {
		return errors.New("PLATFORM_PROVIDER_DSN must be set")
	}
	cfg, closeDB, err := platformConfig(ctx, "", dsn, allowedOrigins(), httpapi.DefaultRegistry())
	if err != nil {
		return err
	}
	defer closeDB()
	slog.Info("worker started")
	platpro.NewWorker(cfg).Run(ctx)
	return nil
}

// platformConfig waits for the migrations and opens the database. APP_KEY is
// required; APP_URL, HYDRA_ADMIN_URL, HYDRA_PUBLIC_URL and ORY_TOKEN enable
// Canvas sign-on registration.
func platformConfig(ctx context.Context, token, dsn string, origins []string, registry *providers.Registry) (platpro.Config, func(), error) {
	appKey := os.Getenv("APP_KEY")
	if appKey == "" {
		return platpro.Config{}, nil, errors.New("APP_KEY is required with PLATFORM_PROVIDER_DSN")
	}
	db, err := database.Open(ctx, dsn)
	if err != nil {
		return platpro.Config{}, nil, err
	}
	if err := database.WaitForMigrations(ctx, db); err != nil {
		_ = db.Close()
		return platpro.Config{}, nil, err
	}
	gdb, err := database.OpenAs(ctx, dsn, database.Role)
	if err != nil {
		_ = db.Close()
		return platpro.Config{}, nil, err
	}
	closeDB := func() {
		_ = db.Close()
		if sqlDB, err := gdb.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
	// The SAML signing key is this deployment's own, generated on first start
	// and kept in the database.
	if os.Getenv("SAML_IDP_KEY_FILE") != "" || os.Getenv("SAML_IDP_CERT_FILE") != "" {
		slog.Warn("SAML_IDP_KEY_FILE and SAML_IDP_CERT_FILE are ignored; the SAML signing key is generated and stored in the database")
	}
	samlKeys, err := platpro.LoadOrCreateSAMLKey(ctx, gdb, appKey)
	if err != nil {
		slog.Warn("SAML sign-in is disabled", "error", err)
	}
	// SAML_IDP_ENTITY_ID gives the identity provider a permanent name when
	// APP_URL isn't one, such as a local test setup.
	if raw := os.Getenv("SAML_IDP_ENTITY_ID"); raw != "" {
		if samlKeys.EntityID, err = platpro.ParseSAMLEntityID(raw); err != nil {
			closeDB()
			return platpro.Config{}, nil, fmt.Errorf("SAML_IDP_ENTITY_ID: %w", err)
		}
	}
	return platpro.Config{
		Token: token, Store: database.Store{DB: db}, Registry: registry, DB: gdb, AppKey: appKey,
		OIDC: platpro.OIDCConfig{
			AppURL: os.Getenv("APP_URL"), HydraAdminURL: os.Getenv("HYDRA_ADMIN_URL"),
			HydraPublicURL: os.Getenv("HYDRA_PUBLIC_URL"), OryToken: os.Getenv("ORY_TOKEN"),
			CanvasDevURL: os.Getenv("CANVAS_DEV_URL"),
		},
		SAML:           samlKeys,
		AllowedOrigins: origins,
	}, closeDB, nil
}

// apiMux serves /api/platform-provider with the template's health and
// version routes.
func apiMux(cfg platpro.Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /api/healthcheck", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("OK"))
	})
	version := map[string]string{"version": envOr("APP_VERSION", "unknown"), "commit": envOr("GIT_COMMIT", "unknown"), "branch": envOr("GIT_BRANCH", "unknown")}
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(version)
	})
	mux.Handle("/api/platform-provider/", platpro.Handler(cfg))
	return mux
}

// signedAPI starts the signed /v1 connector API when
// UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY
// are set. Core doesn't use it; it calls /api/platform-provider.
func signedAPI(registry *providers.Registry, origins []string, errs chan<- error) (*http.Server, error) {
	rawKey, issuer := os.Getenv("UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY"), os.Getenv("UNLOCKED_PLATFORM_PROVIDER_ISSUER")
	if rawKey == "" && issuer == "" {
		slog.Info("UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY not set; the signed /v1 API is disabled")
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(rawKey)
	if err != nil || len(key) != ed25519.PublicKeySize || issuer == "" {
		return nil, errors.New("UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY (a base64 Ed25519 public key) must be set together")
	}
	cert, keyFile := os.Getenv("UNLOCKED_PLATFORM_PROVIDER_TLS_CERT"), os.Getenv("UNLOCKED_PLATFORM_PROVIDER_TLS_KEY")
	if (cert == "") != (keyFile == "") {
		return nil, errors.New("both TLS certificate and key are required")
	}
	s := &http.Server{Addr: envOr("UNLOCKED_PLATFORM_PROVIDER_LISTEN", "127.0.0.1:4320"), Handler: httpapi.NewWithOptions(ed25519.PublicKey(key), issuer, httpapi.Options{AllowedOrigins: origins, Registry: registry}), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
	go func() {
		slog.Info("signed /v1 API listening; credential requests require the TLS certificate and key", "addr", s.Addr)
		if cert != "" {
			errs <- s.ListenAndServeTLS(cert, keyFile)
			return
		}
		errs <- s.ListenAndServe()
	}()
	return s, nil
}

func allowedOrigins() []string {
	return strings.FieldsFunc(os.Getenv("UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS"), func(r rune) bool { return r == ',' })
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
