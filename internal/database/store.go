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

// facilityToday is the day it is now at the facility, in its timezone, by
// the service's clock. Agreement and seat terms are read against it.
func facilityToday(tx *gorm.DB, facility uint) (models.Date, error) {
	var tz string
	if err := tx.Model(&models.Facility{}).Unscoped().Where("id=?", facility).Select("timezone").Scan(&tz).Error; err != nil {
		return models.Date{}, newGetRecordsDBError(err, "facility timezone")
	}
	return models.TodayIn(models.Location(tz), time.Now()), nil
}

// FacilityToday is facilityToday outside a transaction.
func (db *DB) FacilityToday(ctx context.Context, facility uint) (models.Date, error) {
	return facilityToday(db.WithContext(ctx), facility)
}

// TodayAcross is the earliest and the latest day it is now across the
// facilities, for an agreement that covers them all: it has started
// somewhere once it starts by the latest, and ended everywhere once it ends
// by the earliest. With no facilities both are today in UTC.
func (db *DB) TodayAcross(ctx context.Context, facilities []uint) (earliest, latest models.Date, err error) {
	now := time.Now()
	earliest = models.TodayIn(time.UTC, now)
	latest = earliest
	if len(facilities) == 0 {
		return earliest, latest, nil
	}
	var zones []string
	if err := db.WithContext(ctx).Model(&models.Facility{}).Unscoped().Where("id IN ?", facilities).Distinct().Pluck("timezone", &zones).Error; err != nil {
		return earliest, latest, newGetRecordsDBError(err, "facility timezones")
	}
	for i, tz := range zones {
		day := models.TodayIn(models.Location(tz), now)
		if i == 0 || day.Before(earliest.Time) {
			earliest = day
		}
		if i == 0 || day.After(latest.Time) {
			latest = day
		}
	}
	return earliest, latest, nil
}

// WithResidentLock runs fn holding a lock on one resident's account at one
// platform, so two requests can't make the same platform change for them at
// once (create their account twice). It holds no transaction, so fn can call
// the platform, and it doesn't block other residents at the facility.
func (db *DB) WithResidentLock(ctx context.Context, provider, user uint, fn func() error) error {
	return db.withSessionLock(ctx, fmt.Sprintf("lms-resident/%d/%d", provider, user), fn)
}

// TryWithSignOnLock runs fn holding a lock on the platform's sign-on
// setup, so two requests can't both add an authentication provider to the
// platform. It refuses with ErrSignOnBusy while another holds the lock, and
// like WithResidentLock it holds no transaction.
func (db *DB) TryWithSignOnLock(ctx context.Context, provider uint, fn func() error) error {
	return db.trySessionLock(ctx, fmt.Sprintf("lms-sign-on/%d", provider), ErrSignOnBusy, fn)
}

// withSessionLock holds a session-level advisory lock on key, on a
// connection from the lock pool, while fn runs. A holder or a waiter takes
// a lock connection only, so the queries fn runs always get theirs.
func (db *DB) withSessionLock(ctx context.Context, key string, fn func() error) error {
	if db.locks == nil {
		return errors.New("session locks need the lock pool")
	}
	conn, err := db.locks.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// A connection that may still hold the lock is discarded rather than
	// returned to the pool.
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock(hashtextextended($1,0))", key); err != nil {
		discard()
		return err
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
