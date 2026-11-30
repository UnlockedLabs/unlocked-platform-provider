package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"unlocked-platform-provider/internal/database"
	"unlocked-platform-provider/internal/httpapi"
	"unlocked-platform-provider/internal/platpro"
	"unlocked-platform-provider/internal/providers"
)

func main() {
	registry := httpapi.DefaultRegistry()
	origins := strings.FieldsFunc(os.Getenv("UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS"), func(r rune) bool { return r == ',' })
	internal := startPlatPro(registry, origins)
	signed := startSignedAPI(registry, origins)
	if internal == nil && !signed {
		log.Fatal("Nothing to serve: set PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN for /api/platform-provider, or UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY for the signed /v1 API")
	}
	select {}
}

// startSignedAPI starts the signed /v1 connector API, which callers holding
// the issuer's Ed25519 key use. UnlockEd core doesn't use it: core reaches
// the service through /api/platform-provider with its service token, as it
// reaches its other services. It runs only when
// UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY
// are both set.
func startSignedAPI(registry *providers.Registry, origins []string) bool {
	rawKey, issuer := os.Getenv("UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY"), os.Getenv("UNLOCKED_PLATFORM_PROVIDER_ISSUER")
	if rawKey == "" && issuer == "" {
		log.Print("UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY not set; the signed /v1 API is disabled")
		return false
	}
	key, err := base64.StdEncoding.DecodeString(rawKey)
	if err != nil || len(key) != ed25519.PublicKeySize || issuer == "" {
		log.Fatal("UNLOCKED_PLATFORM_PROVIDER_ISSUER and UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY (a base64 Ed25519 public key) must be set together")
	}
	addr := os.Getenv("UNLOCKED_PLATFORM_PROVIDER_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:4320"
	}
	cert, keyFile := os.Getenv("UNLOCKED_PLATFORM_PROVIDER_TLS_CERT"), os.Getenv("UNLOCKED_PLATFORM_PROVIDER_TLS_KEY")
	if (cert == "") != (keyFile == "") {
		log.Fatal("Both TLS certificate and key are required")
	}
	s := &http.Server{Addr: addr, Handler: httpapi.NewWithOptions(ed25519.PublicKey(key), issuer, httpapi.Options{AllowedOrigins: origins, Registry: registry}), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
	go func() {
		log.Printf("unlocked-platform-provider signed /v1 API listening on %s; credential requests require configured TLS certificate and key", addr)
		if cert != "" {
			log.Fatal(s.ListenAndServeTLS(cert, keyFile))
		}
		log.Fatal(s.ListenAndServe())
	}()
	return true
}

// openPlatPro migrates the provider schema and opens the database as the
// provider role.
func openPlatPro(ctx context.Context, dsn string) (database.Store, *gorm.DB) {
	db, err := database.Open(ctx, dsn)
	if err != nil {
		log.Fatalf("platpro database: %v", err)
	}
	if err := database.Migrate(ctx, db); err != nil {
		log.Fatalf("platpro database: %v", err)
	}
	gdb, err := database.OpenAs(ctx, dsn, database.Role)
	if err != nil {
		log.Fatalf("platpro database: %v", err)
	}
	return database.Store{DB: db}, gdb
}

// startPlatPro starts the internal /api/platform-provider listener that UnlockEd core
// forwards to, and the course access worker. It runs only when both
// PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN are set; setting one without the other is a
// configuration error. The listener is plain HTTP on the private network,
// like UnlockEd's other services, and accepts only core's service token and
// identity header. APP_KEY, Provider Platforms' key for platform access keys,
// is required with them; APP_URL, HYDRA_ADMIN_URL, HYDRA_PUBLIC_URL and
// ORY_TOKEN enable sign-on registration.
func startPlatPro(registry *providers.Registry, origins []string) *http.Server {
	token, dsn := os.Getenv("PLATFORM_PROVIDER_TOKEN"), os.Getenv("PLATFORM_PROVIDER_DSN")
	if token == "" && dsn == "" {
		log.Print("PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN not set; /api/platform-provider is disabled")
		return nil
	}
	if token == "" || dsn == "" {
		log.Fatal("PLATFORM_PROVIDER_TOKEN and PLATFORM_PROVIDER_DSN must be set together")
	}
	appKey := os.Getenv("APP_KEY")
	if appKey == "" {
		log.Fatal("APP_KEY is required with PLATFORM_PROVIDER_DSN")
	}
	ctx := context.Background()
	store, gdb := openPlatPro(ctx, dsn)
	// The SAML signing key is this deployment's own, generated on first start
	// and kept in the database. Key files are no longer read.
	if os.Getenv("SAML_IDP_KEY_FILE") != "" || os.Getenv("SAML_IDP_CERT_FILE") != "" {
		log.Print("SAML_IDP_KEY_FILE and SAML_IDP_CERT_FILE are ignored; the SAML signing key is generated and stored in the database")
	}
	samlKeys, err := platpro.LoadOrCreateSAMLKey(ctx, gdb, appKey)
	if err != nil {
		log.Printf("SAML identity provider: %v; SAML sign-in is disabled", err)
	}
	// SAML_IDP_ENTITY_ID is optional: it gives the identity provider a
	// permanent name when APP_URL isn't one, such as a local test setup.
	if raw := os.Getenv("SAML_IDP_ENTITY_ID"); raw != "" {
		if samlKeys.EntityID, err = platpro.ParseSAMLEntityID(raw); err != nil {
			log.Fatalf("SAML_IDP_ENTITY_ID: %v", err)
		}
	}
	// The deployment's own Kolibri, which the service adds to Learning
	// Platforms itself. Its address is trusted like the allowed origins.
	kolibriDeployment := platpro.KolibriDeployment{
		BaseURL: os.Getenv("KOLIBRI_BASE_URL"), BrowserURL: os.Getenv("KOLIBRI_BROWSER_URL"),
		Username: os.Getenv("KOLIBRI_ADMIN_USERNAME"), Password: os.Getenv("KOLIBRI_ADMIN_PASSWORD"),
		AcceptFacility: strings.TrimSpace(os.Getenv("KOLIBRI_ACCEPT_NEW_FACILITY")),
	}
	if kolibriDeployment.Configured() {
		if err := kolibriDeployment.Validate(); err != nil {
			log.Fatal(err)
		}
		origins = append(slices.Clone(origins), strings.TrimRight(kolibriDeployment.BaseURL, "/"))
	}
	cfg := platpro.Config{
		Token: token, Store: store, Registry: registry, DB: gdb, AppKey: appKey,
		OIDC: platpro.OIDCConfig{
			AppURL: os.Getenv("APP_URL"), HydraAdminURL: os.Getenv("HYDRA_ADMIN_URL"),
			HydraPublicURL: os.Getenv("HYDRA_PUBLIC_URL"), OryToken: os.Getenv("ORY_TOKEN"),
			CanvasDevURL:        os.Getenv("CANVAS_DEV_URL"),
			KolibriClientID:     os.Getenv("KOLIBRI_SIGNIN_CLIENT_ID"),
			KolibriClientSecret: os.Getenv("KOLIBRI_SIGNIN_CLIENT_SECRET"),
		},
		SAML:           samlKeys,
		AllowedOrigins: origins,
		Kolibri:        kolibriDeployment,
	}
	if (cfg.OIDC.KolibriClientID == "") != (cfg.OIDC.KolibriClientSecret == "") {
		log.Fatal("KOLIBRI_SIGNIN_CLIENT_ID and KOLIBRI_SIGNIN_CLIENT_SECRET must be set together")
	}
	if kolibriDeployment.Configured() && cfg.OIDC.KolibriClientID == "" {
		log.Print("KOLIBRI_SIGNIN_CLIENT_ID and KOLIBRI_SIGNIN_CLIENT_SECRET aren't set, so residents can't sign in to Kolibri")
	}
	addr := os.Getenv("PLATFORM_PROVIDER_LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	// The platform chart's readiness probe and the version every UnlockEd
	// service reports, as unlocked-product-template serves them.
	mux.HandleFunc("GET /api/healthcheck", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("OK"))
	})
	version := map[string]string{"version": envOr("APP_VERSION", "unknown"), "commit": envOr("GIT_COMMIT", "unknown"), "branch": envOr("GIT_BRANCH", "unknown")}
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(version)
	})
	mux.Handle("/api/platform-provider/", platpro.Handler(cfg))
	s := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 * 1024}
	go platpro.NewWorker(cfg).Run(ctx)
	go platpro.ReconcileSignOn(ctx, cfg)
	go platpro.EnsureKolibri(ctx, cfg)
	go func() {
		log.Printf("unlocked-platform-provider /api/platform-provider listening on %s", addr)
		log.Fatal(s.ListenAndServe())
	}()
	return s
}

// envOr is the environment variable's value, or fallback when it's unset.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
