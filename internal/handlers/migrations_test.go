package handlers

import (
	"context"
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
)

// TestMigrationsResetAndRunAgain checks every migration rolls back, leaving
// the tables 00001 moved back in public, and that they then apply again, as
// core's `make migrate-fresh` does.
func TestMigrationsResetAndRunAgain(t *testing.T) {
	_, _, raw := testDB(t)
	ctx := context.Background()
	if err := database.Reset(ctx, raw); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := raw.QueryRowContext(ctx, `SELECT table_schema FROM information_schema.tables WHERE table_name='provider_platforms'`).Scan(&schema); err != nil || schema != "public" {
		t.Fatal("provider_platforms after reset:", schema, err)
	}
	var left int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name LIKE 'platform\_%'`).Scan(&left); err != nil || left != 0 {
		t.Fatal("remote tables left after reset:", left, err)
	}
	if err := database.Migrate(ctx, raw); err != nil {
		t.Fatal("migrate again:", err)
	}
}

// TestWorkflowRollbackIsRefusedOutsideAReset checks 00002 still refuses to
// roll back on an ordinary connection, so its records can't be dropped by
// accident.
func TestWorkflowRollbackIsRefusedOutsideAReset(t *testing.T) {
	_, _, raw := testDB(t)
	err := database.RollbackTo(context.Background(), raw, 1)
	if err == nil || !strings.Contains(err.Error(), "Export and explicitly migrate platform workflow state") {
		t.Fatal(err)
	}
}
