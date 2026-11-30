// Package database opens the service's Postgres connection and keeps the
// provider schema migrated. This service replaces Provider Platforms and owns
// that schema: migration 00001 is Provider Platforms' own, carried over with
// its ledger, so a database it already migrated continues from there.
package database

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// Schema is the schema this service writes, and the Postgres role (of the
// same name) its queries run as.
const Schema = "provider"

// versionTable is goose's ledger: the one Provider Platforms, and core's
// migration runner before it, used for this schema. It lives in public, which
// is where their unqualified name resolves; it's qualified here because
// migrations 00003 and 00004 narrow search_path to provider.
const versionTable = "public.goose_db_version_providerplatforms"

//go:embed migrations/*.sql
var migrations embed.FS

// Open connects with dsn as the database user, for the migrations, and checks
// the connection.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	if dsn == "" {
		return nil, errors.New("database DSN is empty")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("reach database: %w", err)
	}
	return db, nil
}

// Migrate applies pending migrations. 00001 moves tables core created out of
// public, so core's migrations have to run first.
func Migrate(ctx context.Context, db *sql.DB) error {
	provider, err := migrationProvider(db)
	if err != nil {
		return err
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("migrate %s: %w", Schema, err)
	}
	return nil
}

// Version reports the applied migration version.
func Version(ctx context.Context, db *sql.DB) (int64, error) {
	provider, err := migrationProvider(db)
	if err != nil {
		return 0, err
	}
	return provider.GetDBVersion(ctx)
}

// migrationProvider follows UnlockEd's services: an embedded folder, a private
// ledger table and no global goose registry.
func migrationProvider(db *sql.DB) (*goose.Provider, error) {
	dir, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, fmt.Errorf("migrations folder: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, dir,
		goose.WithTableName(versionTable),
		goose.WithDisableGlobalRegistry(true),
	)
	if err != nil {
		return nil, fmt.Errorf("migrations: %w", err)
	}
	return p, nil
}

// Store is the service's database handle.
type Store struct{ DB *sql.DB }

// SchemaVersion pings the database and returns the applied migration version.
func (s Store) SchemaVersion(ctx context.Context) (int64, error) {
	if err := s.DB.PingContext(ctx); err != nil {
		return 0, err
	}
	return Version(ctx, s.DB)
}
