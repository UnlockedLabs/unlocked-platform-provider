package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Role can write only the provider schema and read only core's users and
// facilities.
const Role = Schema

// OpenAs opens a pool whose sessions switch to role and search its schema
// before public, as unlocked-programs' database.OpenAs does. Migration 00001
// makes the connecting user a member of role.
func OpenAs(ctx context.Context, dsn, role string) (*gorm.DB, error) {
	sqlDB, err := openPool(ctx, dsn, role)
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		// Queries are parameterized, so values never reach the logs.
		Logger: logger.New(slogWriter{}, logger.Config{
			LogLevel:                  logger.Warn,
			SlowThreshold:             200 * time.Millisecond,
			IgnoreRecordNotFoundError: true,
			ParameterizedQueries:      true,
		}),
	})
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("open gorm: %w", err)
	}
	return db, nil
}

// OpenLocks opens the pool DB takes its session-level locks from, separate
// from OpenAs's so lock holders and waiters can't use up the connections
// their own queries need.
func OpenLocks(ctx context.Context, dsn, role string) (*sql.DB, error) {
	return openPool(ctx, dsn, role)
}

func openPool(ctx context.Context, dsn, role string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("read database connection string: %w", err)
	}
	cfg.RuntimeParams["search_path"] = role + ", public"
	setRole := stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
		return err
	})
	sqlDB := stdlib.OpenDB(*cfg, setRole)
	sqlDB.SetMaxOpenConns(10)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("connect to database as %s: %w", role, err)
	}
	return sqlDB, nil
}

type slogWriter struct{}

func (slogWriter) Printf(format string, args ...any) {
	slog.Warn(fmt.Sprintf(format, args...))
}
