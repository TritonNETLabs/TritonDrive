package sqlitedb

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMigrateAppliesInOrderAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "t.db")
	migrations := []string{
		`CREATE TABLE a (x INTEGER)`,
		`ALTER TABLE a ADD COLUMN y INTEGER`,
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db, migrations); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db, migrations); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO a (x, y) VALUES (1, 2)`); err != nil {
		t.Fatalf("schema not fully applied: %v", err)
	}
	db.Close()

	// Reopen and add a migration: only the new one runs.
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	migrations = append(migrations, `ALTER TABLE a ADD COLUMN z INTEGER`)
	if err := Migrate(ctx, db, migrations); err != nil {
		t.Fatal(err)
	}
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 3 {
		t.Fatalf("user_version = %d, want 3", v)
	}
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
}

func TestMigrateRejectsNewerSchema(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db, []string{`CREATE TABLE a (x INTEGER)`}); err == nil {
		t.Fatal("Migrate accepted a schema newer than it knows")
	}
}
