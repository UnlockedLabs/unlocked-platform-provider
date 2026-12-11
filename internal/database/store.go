package database

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

// DB runs the service's queries, as the provider role. The handlers and the
// worker call its methods; a method that writes more than one row runs them
// in one transaction of its own.
type DB struct{ *gorm.DB }

func NewDB(db *gorm.DB) *DB {
	return &DB{db}
}

// WithResidentLock runs fn holding a lock on one resident's account at one
// platform, so two requests can't make the same platform change for them at
// once (create their account twice). It holds no transaction, so fn can call
// the platform, and it doesn't block other residents at the facility.
func (db *DB) WithResidentLock(ctx context.Context, provider, user uint, fn func() error) error {
	sqlDB, err := db.DB.DB()
	if err != nil {
		return err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	key := fmt.Sprintf("lms-resident/%d/%d", provider, user)
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock(hashtextextended($1,0))", key); err != nil {
		return err
	}
	// The unlock runs even when ctx was canceled during fn; closing the
	// connection would return it to the pool still holding the lock.
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock(hashtextextended($1,0))", key)
	}()
	return fn()
}
