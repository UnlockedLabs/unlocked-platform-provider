// Command app is the platform provider's one binary: "app serve" runs the
// /api/platform-provider API core forwards to, "app worker" applies queued platform changes and runs the sweeps, and
// "app migrate" migrates the database ("app migrate-reset" rolls it back, for
// development resets). serve and worker wait for the
// migrations and stop cleanly on SIGINT or SIGTERM.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // facility timezones, built in so the image needs none

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/handlers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/registry"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/server"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/tasks"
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

// serve runs /api/platform-provider, which needs PLATFORM_PROVIDER_TOKEN
// and PLATFORM_PROVIDER_DSN. Like UnlockEd's other services, /api/platform-provider is plain HTTP on
// the private network and accepts only core's service token.
func serve(ctx context.Context) error {
	token, dsn := os.Getenv("PLATFORM_PROVIDER_TOKEN"), os.Getenv("PLATFORM_PROVIDER_DSN")
	if token == "" || dsn == "" {
		return errors.New("PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN must be set")
	}
	cfg, closeDB, err := platformConfig(ctx, token, dsn, allowedOrigins(), registry.Default())
	if err != nil {
		return err
	}
	defer closeDB()
	s := &http.Server{Addr: envOr("PLATFORM_PROVIDER_LISTEN", ":8080"), Handler: apiMux(cfg), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 * 1024}
	return server.Serve(ctx, server.Listener{Name: "/api/platform-provider", Server: s})
}

// work runs the worker: queued suspensions and resumes, the sweeps and the
// platforms' connection tests.
func work(ctx context.Context) error {
	dsn := os.Getenv("PLATFORM_PROVIDER_DSN")
	if dsn == "" {
		return errors.New("PLATFORM_PROVIDER_DSN must be set")
	}
	cfg, closeDB, err := platformConfig(ctx, "", dsn, allowedOrigins(), registry.Default())
	if err != nil {
		return err
	}
	defer closeDB()
	slog.Info("worker started")
	tasks.Work(ctx, handlers.NewWorker(cfg))
	return nil
}

// platformConfig waits for the migrations and opens the database. APP_KEY is
// required; APP_URL names the SAML identity provider residents sign in
// through.
func platformConfig(ctx context.Context, token, dsn string, origins []string, reg *providers.Registry) (handlers.Config, func(), error) {
	appKey := os.Getenv("APP_KEY")
	if appKey == "" {
		return handlers.Config{}, nil, errors.New("APP_KEY is required with PLATFORM_PROVIDER_DSN")
	}
	db, err := database.Open(ctx, dsn)
	if err != nil {
		return handlers.Config{}, nil, err
	}
	if err := database.WaitForMigrations(ctx, db); err != nil {
		_ = db.Close()
		return handlers.Config{}, nil, err
	}
	// From here only the status check uses it. With the provider role's
	// pool and the lock pool, 10 each, a process opens up to 21.
	db.SetMaxOpenConns(1)
	gdb, err := database.OpenAs(ctx, dsn, database.Role)
	if err != nil {
		_ = db.Close()
		return handlers.Config{}, nil, err
	}
	locks, err := database.OpenLocks(ctx, dsn, database.Role)
	if err != nil {
		_ = db.Close()
		if sqlDB, err := gdb.DB(); err == nil {
			_ = sqlDB.Close()
		}
		return handlers.Config{}, nil, err
	}
	closeDB := func() {
		_ = db.Close()
		_ = locks.Close()
		if sqlDB, err := gdb.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
	// The SAML signing key is this deployment's own, generated on first start
	// and kept in the database.
	if os.Getenv("SAML_IDP_KEY_FILE") != "" || os.Getenv("SAML_IDP_CERT_FILE") != "" {
		slog.Warn("SAML_IDP_KEY_FILE and SAML_IDP_CERT_FILE are ignored; the SAML signing key is generated and stored in the database")
	}
	// Only a key APP_KEY can't open leaves SAML off and the service up, for
	// staff to see why; any other failure stops startup, so the pod restarts
	// rather than serving without sign-in.
	samlKeys, err := handlers.LoadOrCreateSAMLKey(ctx, database.NewDB(gdb, locks), appKey)
	if err != nil {
		if !handlers.SAMLKeyUnreadable(err) {
			closeDB()
			return handlers.Config{}, nil, fmt.Errorf("SAML signing key: %w", err)
		}
		slog.Warn("SAML sign-in is disabled", "error", err)
	}
	// SAML_IDP_ENTITY_ID gives the identity provider a permanent name when
	// APP_URL isn't one, such as a local test setup.
	if raw := os.Getenv("SAML_IDP_ENTITY_ID"); raw != "" {
		if samlKeys.EntityID, err = handlers.ParseSAMLEntityID(raw); err != nil {
			closeDB()
			return handlers.Config{}, nil, fmt.Errorf("SAML_IDP_ENTITY_ID: %w", err)
		}
	}
	var recheck time.Duration
	if raw := os.Getenv("PLATFORM_PROVIDER_WITHDRAWN_RECHECK"); raw != "" {
		if recheck, err = time.ParseDuration(raw); err != nil || recheck <= 0 {
			closeDB()
			return handlers.Config{}, nil, fmt.Errorf("PLATFORM_PROVIDER_WITHDRAWN_RECHECK: want a duration such as 15m, got %q", raw)
		}
	}
	return handlers.Config{
		Token: token, Store: database.Store{DB: db}, Registry: reg, DB: gdb, Locks: locks, AppKey: appKey,
		AppURL:           os.Getenv("APP_URL"),
		SAML:             samlKeys,
		AllowedOrigins:   origins,
		WithdrawnRecheck: recheck,
	}, closeDB, nil
}

// apiMux serves /api/platform-provider with the health checks and the
// version.
func apiMux(cfg handlers.Config) http.Handler {
	app := http.NewServeMux()
	app.Handle("/api/platform-provider/", handlers.Handler(cfg))
	return server.NewHandler(server.VersionFromEnv(), app)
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
