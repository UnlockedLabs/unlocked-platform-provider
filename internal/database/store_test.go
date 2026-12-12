package database

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// TestWithResidentLock checks a second holder of one resident's lock waits
// for the first, and another resident's doesn't.
func TestWithResidentLock(t *testing.T) {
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
	db := NewDB(g, locks)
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
