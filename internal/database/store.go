package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
)

// DB runs the service's queries, as the provider role. The handlers and the
// worker call its methods. A method that writes more than one row runs them
// in one transaction of its own. locks is a pool of its own for the
// session-level locks, so a lock held across a platform call never takes a
// connection its queries need.
type DB struct {
	*gorm.DB
	locks *sql.DB
}

func NewDB(db *gorm.DB, locks *sql.DB) *DB {
	return &DB{DB: db, locks: locks}
}

// facilityTimezones are the timezones of the facilities, deleted ones too,
// once each.
func facilityTimezones(tx *gorm.DB, facilities []uint) ([]string, error) {
	var zones []string
	if err := tx.Model(&models.Facility{}).Unscoped().Where("id IN ?", facilities).Distinct().Pluck("timezone", &zones).Error; err != nil {
		return nil, newGetRecordsDBError(err, "facility timezones")
	}
	return zones, nil
}

// FacilityTimezones is facilityTimezones outside a transaction.
func (db *DB) FacilityTimezones(ctx context.Context, facilities []uint) ([]string, error) {
	return facilityTimezones(db.WithContext(ctx), facilities)
}

// WithResidentLock runs fn holding a lock on one resident's account at one
// platform, so two requests can't make the same platform change for them at
// once (create their account twice). It holds no transaction, so fn can call
// the platform, and it doesn't block other residents at the facility.
func (db *DB) WithResidentLock(ctx context.Context, provider, user uint, fn func() error) error {
	return db.withSessionLock(ctx, fmt.Sprintf("platform-resident/%d/%d", provider, user), fn)
}

// TryWithSignOnLock runs fn holding a lock on the platform's sign-on
// setup, so two requests can't both add an authentication provider to the
// platform. It refuses with ErrSignOnBusy while another holds the lock, and
// like WithResidentLock it holds no transaction.
func (db *DB) TryWithSignOnLock(ctx context.Context, provider uint, fn func() error) error {
	return db.trySessionLock(ctx, fmt.Sprintf("platform-sign-on/%d", provider), ErrSignOnBusy, fn)
}

// lockWait is how long withSessionLock waits for a lock connection and
// the lock together before refusing with ErrLockBusy.
var lockWait = 15 * time.Second

// withSessionLock holds a session-level advisory lock on key, on a
// connection from the lock pool, while fn runs. A holder or a waiter takes
// a lock connection only, so the queries fn runs always get theirs.
func (db *DB) withSessionLock(ctx context.Context, key string, fn func() error) error {
	if db.locks == nil {
		return errors.New("session locks need the lock pool")
	}
	wait, cancel := context.WithTimeout(ctx, lockWait)
	defer cancel()
	busy := func(err error) error {
		if ctx.Err() == nil && errors.Is(wait.Err(), context.DeadlineExceeded) {
			return newBadRequestDBError(ErrLockBusy, ErrLockBusy.Error())
		}
		return err
	}
	conn, err := db.locks.Conn(wait)
	if err != nil {
		return busy(err)
	}
	defer func() { _ = conn.Close() }()
	// A connection that may still hold the lock is discarded rather than
	// returned to the pool.
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	if _, err := conn.ExecContext(wait, "SELECT pg_advisory_lock(hashtextextended($1,0))", key); err != nil {
		discard()
		return busy(err)
	}
	// The unlock runs even when ctx was canceled during fn.
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock(hashtextextended($1,0))", key); err != nil {
			discard()
		}
	}()
	return fn()
}

// trySessionLock is withSessionLock without waiting: it refuses with busy
// when the lock is held.
func (db *DB) trySessionLock(ctx context.Context, key string, busy error, fn func() error) error {
	if db.locks == nil {
		return errors.New("session locks need the lock pool")
	}
	conn, err := db.locks.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1,0))", key).Scan(&locked); err != nil {
		discard()
		return err
	}
	if !locked {
		return newBadRequestDBError(busy, busy.Error())
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock(hashtextextended($1,0))", key); err != nil {
			discard()
		}
	}()
	return fn()
}
