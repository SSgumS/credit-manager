package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestPricingBasisMigrationOnPopulatedDatabase(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v36.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_unix_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 36 {
			continue
		}
		if err := applyMigration(ctx, db, m); err != nil {
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
	}
	insertLedgerRow(t, db, "before-basis", ledgerRow{model: "m", cost: 7, createdMS: time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC).UnixMilli()})

	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("migrate populated database: %v", err)
	}
	var basis sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT pricing_basis FROM usage_ledger WHERE id = 'before-basis'`).Scan(&basis); err != nil {
		t.Fatal(err)
	}
	if basis.Valid {
		t.Fatalf("row written before the migration has basis %q, want NULL", basis.String)
	}
	var name string
	if err := db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 37`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "backend model pricing" {
		t.Fatalf("migration 37 name = %q", name)
	}
}
