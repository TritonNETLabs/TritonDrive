// Package sqlitedb opens the SQLite databases TritonDrive keeps for its own
// bookkeeping: Layer 1's placement records and cache index, Layer 3's
// namespace and the control plane's system database.
//
// It uses modernc.org/sqlite, a pure-Go build of SQLite, so the daemon stays a
// static binary with no cgo and the tests run anywhere Go does.
package sqlitedb

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Open opens or creates the database at path in WAL mode with full fsync.
//
// The pool is limited to one connection. Layer 1's writes are small and
// infrequent relative to the multi-megabyte block transfers around them, and
// a single connection removes SQLITE_BUSY handling entirely. Callers must
// therefore never hold a *sql.Rows open while issuing another query.
func Open(path string) (*sql.DB, error) {
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(10000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(FULL)" +
		"&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlitedb: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlitedb: open %s: %w", path, err)
	}
	return db, nil
}

// Migrate brings the schema up to date. migrations[i] moves the schema from
// version i to i+1; the current version is kept in PRAGMA user_version.
// Migrations are append-only: never edit one that has shipped.
func Migrate(ctx context.Context, db *sql.DB, migrations []string) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("sqlitedb: read schema version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("sqlitedb: database schema version %d is newer than this build understands (%d)", version, len(migrations))
	}
	for v := version; v < len(migrations); v++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("sqlitedb: migration %d: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("sqlitedb: migration %d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("sqlitedb: migration %d: %w", v+1, err)
		}
	}
	return nil
}
