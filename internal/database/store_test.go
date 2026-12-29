package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func lockTestDB(t *testing.T) (*DB, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("PLATFORM_PROVIDER_TEST_DSN")
	if dsn == "" {
		t.Skip("PLATFORM_PROVIDER_TEST_DSN not set")
	}
	g, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	locks, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = locks.Close() })
	return NewDB(g, locks), locks
}

// TestWithResidentLock checks a second holder of one resident's lock waits
// for the first, and another resident's doesn't.
func TestWithResidentLock(t *testing.T) {
	db, _ := lockTestDB(t)
	ctx := context.Background()
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = db.WithResidentLock(ctx, 1, 7, func() error { close(held); <-release; return nil })
	}()
	<-held
	other := make(chan struct{})
	go func() {
		_ = db.WithResidentLock(ctx, 1, 8, func() error { close(other); return nil })
	}()
	select {
	case <-other:
	case <-time.After(5 * time.Second):
		t.Fatal("another resident's lock waited")
	}
	same := make(chan struct{})
	go func() {
		_ = db.WithResidentLock(ctx, 1, 7, func() error { close(same); return nil })
	}()
	select {
	case <-same:
		t.Fatal("the same resident's lock didn't wait")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case <-same:
	case <-time.After(5 * time.Second):
		t.Fatal("the lock wasn't released")
	}
}

// TestLockWaitIsLimited checks a lock wait refuses with ErrLockBusy once
// lockWait passes, both behind the lock's holder and behind a full lock
// pool, and the lock still works once the holder is done.
func TestLockWaitIsLimited(t *testing.T) {
	db, locks := lockTestDB(t)
	before := lockWait
	lockWait = 300 * time.Millisecond
	t.Cleanup(func() { lockWait = before })
	ctx := context.Background()
	hold := func(user uint) (release func()) {
		held, done, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			_ = db.WithResidentLock(ctx, 1, user, func() error { close(held); <-stop; return nil })
		}()
		<-held
		return func() { close(stop); <-done }
	}
	busy := func(name string, user uint) {
		t.Helper()
		ran := false
		err := db.WithResidentLock(ctx, 1, user, func() error { ran = true; return nil })
		var dbErr DBError
		if !errors.Is(err, ErrLockBusy) || !errors.As(err, &dbErr) || dbErr.Status != 400 || ran {
			t.Fatalf("%s: got %v (ran %v), want a refusal with ErrLockBusy", name, err, ran)
		}
	}

	release := hold(7)
	busy("behind the holder", 7)
	release()
	if err := db.WithResidentLock(ctx, 1, 7, func() error { return nil }); err != nil {
		t.Fatalf("after the holder finished: %v", err)
	}

	locks.SetMaxOpenConns(1)
	release = hold(8)
	busy("behind a full pool", 9)
	release()
	if err := db.WithResidentLock(ctx, 1, 9, func() error { return nil }); err != nil {
		t.Fatalf("after the pool freed: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := db.WithResidentLock(canceled, 1, 9, func() error { return nil }); errors.Is(err, ErrLockBusy) || err == nil {
		t.Fatalf("a canceled request got %v, want its own context error", err)
	}
}

// TestInScopesTakeLocksInOrder checks a caller takes its facilities' locks
// lowest first: waiting for facility 1, it holds none of the others, so a
// caller holding 1 and wanting 2 isn't waiting on it.
func TestInScopesTakeLocksInOrder(t *testing.T) {
	db, locks := lockTestDB(t)
	ctx := context.Background()
	const provider = 9301
	scope := func(f int) string { return fmt.Sprintf("platform-access/%d/%d", provider, f) }
	holder, err := locks.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.Exec("SELECT pg_advisory_xact_lock(hashtextextended($1,0))", scope(1)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- db.InScopes(ctx, provider, []uint{2, 1, 2}, func(*Queries) error { return nil })
	}()
	time.Sleep(300 * time.Millisecond)
	var free bool
	if err := holder.QueryRow("SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))", scope(2)).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Fatal("facility 2 was locked before facility 1")
	}
	select {
	case <-done:
		t.Fatal("the caller didn't wait for facility 1")
	default:
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the caller never finished")
	}
}
