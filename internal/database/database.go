// Package database opens the service's Postgres connection and migrates the
// provider schema. Migration 00001 is Provider Platforms' own, carried over
// with its ledger, so a database it migrated continues from there.
package database

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

const Schema = "provider"

// versionTable is the goose ledger Provider Platforms used. It's qualified
// because migrations 00003 and 00004 narrow search_path to provider.
const versionTable = "public.goose_db_version_providerplatforms"

//go:embed migrations/*.sql
var migrations embed.FS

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

// migrationPollInterval is how often WaitForMigrations checks the ledger.
var migrationPollInterval = 2 * time.Second

// WaitForMigrations returns once every embedded migration has been applied,
// so serve and worker start only after migrate has run.
func WaitForMigrations(ctx context.Context, db *sql.DB) error {
	p, err := migrationProvider(db)
	if err != nil {
		return err
	}
	sources := p.ListSources()
	if len(sources) == 0 {
		return nil
	}
	latest := sources[len(sources)-1].Version
	for {
		var applied int64
		err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM `+versionTable+` WHERE is_applied`).Scan(&applied)
		switch {
		case err != nil:
			slog.Warn("waiting for migrations", "error", err)
		case applied < latest:
			slog.Info("waiting for migrations", "applied", applied, "latest", latest)
		default:
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(migrationPollInterval):
		}
	}
}

func Version(ctx context.Context, db *sql.DB) (int64, error) {
	provider, err := migrationProvider(db)
	if err != nil {
		return 0, err
	}
	return provider.GetDBVersion(ctx)
}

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

type Store struct{ DB *sql.DB }

func (s Store) SchemaVersion(ctx context.Context) (int64, error) {
	if err := s.DB.PingContext(ctx); err != nil {
		return 0, err
	}
	return Version(ctx, s.DB)
}
