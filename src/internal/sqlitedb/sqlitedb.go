// Package sqlitedb opens the SQLite databases TritonDrive keeps for its own
// bookkeeping: Layer 1's placement records and cache index, Layer 3's
// namespace and the control plane's system database.
//
// It uses modernc.org/sqlite, a pure-Go build of SQLite, so the daemon stays a
// static binary with no cgo and the tests run anywhere Go does.
//
// # Concurrency
//
// A DB has two connection pools over one file in WAL mode (ADR-0016):
//
//   - Readers: several read-only connections. WAL lets them all read at
//     once, each from a consistent snapshot, while a write is in progress.
//   - The writer: one connection, because SQLite allows one writer at a
//     time. Its transactions begin IMMEDIATE, taking the write lock up front,
//     so a transaction never fails half-way trying to upgrade a read lock
//     when another process (such as `tritond login-link`) holds it; the busy
//     timeout waits instead.
//
// ExecContext and BeginTx go to the writer; QueryContext and QueryRowContext
// go to the readers. A statement that writes and returns rows (RETURNING)
// must run on the writer: inside a transaction, or through Writer.
package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Options tune a database.
type Options struct {
	// Readers is the number of read connections. Default: the number of
	// CPUs, between 2 and 8.
	Readers int
	// Sync is "FULL" (the default: every commit survives a power cut) or
	// "NORMAL" (a power cut may lose the last commits but never corrupts;
	// for data that can be rebuilt, such as the cache index).
	Sync string
}

// DB is a SQLite database with parallel readers and one writer. It is safe
// for concurrent use.
type DB struct {
	path   string
	base   string // DSN without the per-pool settings
	w, r   *sql.DB
	ws, rs *stmtCache
	watch  *Watch // nil when not watched
	// cutReader is the watch's own read connection (Watch.Cut).
	cutReader *sql.DB
}

// stmtCache keeps prepared statements for one pool, so SQLite parses each
// query once per connection instead of on every call; parsing was about a
// third of the CPU time of a lookup (ADR-0016). A *sql.Stmt prepares itself
// lazily on each connection of the pool and is safe for concurrent use.
type stmtCache struct {
	db *sql.DB
	mu sync.RWMutex
	m  map[string]*sql.Stmt
}

// maxCachedStmts bounds the cache; queries are constant strings in code, so
// it is never reached in practice.
const maxCachedStmts = 256

func newStmtCache(db *sql.DB) *stmtCache { return &stmtCache{db: db, m: map[string]*sql.Stmt{}} }

// get returns the prepared statement for query, or nil to run it unprepared:
// when it has several statements, or preparing fails (the unprepared call
// then reports the error). Preparing takes a connection of the pool, so
// with prepare false -- the caller holds a transaction, and could wait on
// itself -- only a statement already prepared is returned.
func (c *stmtCache) get(ctx context.Context, query string, prepare bool) *sql.Stmt {
	c.mu.RLock()
	st, full := c.m[query], len(c.m) >= maxCachedStmts
	c.mu.RUnlock()
	if st != nil || !prepare || full || strings.Contains(query, ";") {
		return st
	}
	// Prepared without the lock: preparing waits for a free connection of
	// the pool, and a caller holding one in a transaction may be waiting
	// for the lock (Stmt). Holding it here stopped both for good once every
	// connection was taken. Two callers may prepare a query at once; the
	// later keeps the earlier's statement.
	st, err := c.db.PrepareContext(ctx, query)
	if err != nil {
		return nil
	}
	c.mu.Lock()
	had, full := c.m[query], len(c.m) >= maxCachedStmts
	if had == nil && !full {
		c.m[query] = st
	}
	c.mu.Unlock()
	switch {
	case had != nil:
		st.Close()
		return had
	case full:
		st.Close()
		return nil
	}
	return st
}

func (c *stmtCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for q, st := range c.m {
		st.Close()
		delete(c.m, q)
	}
}

// Open opens or creates the database at path in WAL mode.
func Open(path string, opts ...Options) (*DB, error) {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Readers <= 0 {
		o.Readers = min(max(runtime.NumCPU(), 2), 8)
	}
	switch o.Sync {
	case "":
		o.Sync = "FULL"
	case "FULL", "NORMAL":
	default:
		return nil, fmt.Errorf("sqlitedb: sync %q: want FULL or NORMAL", o.Sync)
	}
	base := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(10000)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=synchronous(" + o.Sync + ")"
	// The writer opens first and switches the file to WAL; readers inherit
	// the journal mode from the file. A watched database's writer
	// connections report every change (Watch).
	wdsn := base + "&_pragma=journal_mode(WAL)&_txlock=immediate"
	watch := watchFor(path, wdsn)
	w, err := sql.Open("sqlite", wdsn)
	if err != nil {
		return nil, fmt.Errorf("sqlitedb: open %s: %w", path, err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxIdleTime(0)
	if err := w.Ping(); err != nil {
		w.Close()
		return nil, fmt.Errorf("sqlitedb: open %s: %w", path, err)
	}
	r, err := sql.Open("sqlite", base+"&_pragma=query_only(true)")
	if err != nil {
		w.Close()
		return nil, fmt.Errorf("sqlitedb: open %s: %w", path, err)
	}
	r.SetMaxOpenConns(o.Readers)
	r.SetMaxIdleConns(o.Readers)
	r.SetConnMaxIdleTime(0)
	if err := r.Ping(); err != nil {
		r.Close()
		w.Close()
		return nil, fmt.Errorf("sqlitedb: open %s: %w", path, err)
	}
	d := &DB{path: path, base: base, w: w, r: r, ws: newStmtCache(w), rs: newStmtCache(r), watch: watch}
	if watch != nil {
		cr, err := sql.Open("sqlite", base+"&_pragma=query_only(true)")
		if err != nil {
			r.Close()
			w.Close()
			return nil, fmt.Errorf("sqlitedb: open %s: %w", path, err)
		}
		cr.SetMaxOpenConns(1)
		cr.SetMaxIdleConns(1)
		cr.SetConnMaxIdleTime(0)
		d.cutReader = cr
		watch.attach(d, wdsn)
	}
	return d, nil
}

// Path returns the database file's path.
func (d *DB) Path() string { return d.path }

// Close closes both pools.
func (d *DB) Close() error {
	var cerr error
	if d.watch != nil {
		d.watch.detach(d)
		cerr = d.cutReader.Close()
	}
	d.rs.close()
	d.ws.close()
	return errors.Join(d.r.Close(), d.w.Close(), cerr)
}

// Writer returns the writer pool, for statements that write and return
// rows, and for per-connection state such as ATTACH.
func (d *DB) Writer() *sql.DB { return d.w }

// Reader returns the read pool.
func (d *DB) Reader() *sql.DB { return d.r }

// ExecContext runs a statement on the writer, prepared once.
func (d *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if st := d.ws.get(ctx, query, true); st != nil {
		return st.ExecContext(ctx, args...)
	}
	return d.w.ExecContext(ctx, query, args...)
}

// QueryContext runs a read-only query on a reader, prepared once.
func (d *DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if st := d.rs.get(ctx, query, true); st != nil {
		return st.QueryContext(ctx, args...)
	}
	return d.r.QueryContext(ctx, query, args...)
}

// QueryRowContext runs a read-only single-row query on a reader, prepared
// once.
func (d *DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if st := d.rs.get(ctx, query, true); st != nil {
		return st.QueryRowContext(ctx, args...)
	}
	return d.r.QueryRowContext(ctx, query, args...)
}

// Prepare prepares queries ahead for use in transactions (see Stmt): read
// queries on the readers, the rest on the writer. Call it when opening,
// before any transaction is held.
func (d *DB) Prepare(ctx context.Context, readOnly bool, queries ...string) error {
	c := d.ws
	if readOnly {
		c = d.rs
	}
	for _, q := range queries {
		if c.get(ctx, q, true) == nil {
			return fmt.Errorf("sqlitedb: cannot prepare %q", q)
		}
	}
	return nil
}

// Stmt returns query, prepared ahead with Prepare, bound to tx, which must
// come from this database's readers (readOnly) or writer. A query that was
// not prepared ahead returns nil: run it on tx directly. Nothing is
// prepared here, because that would need another connection while tx holds
// one.
func (d *DB) Stmt(ctx context.Context, tx *sql.Tx, readOnly bool, query string) *sql.Stmt {
	c := d.ws
	if readOnly {
		c = d.rs
	}
	if st := c.get(ctx, query, false); st != nil {
		return tx.StmtContext(ctx, st)
	}
	return nil
}

// BeginTx begins a write transaction, or a read transaction on a reader
// when opts.ReadOnly is set.
func (d *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if opts != nil && opts.ReadOnly {
		return d.r.BeginTx(ctx, opts)
	}
	return d.w.BeginTx(ctx, opts)
}

// Read runs fn in a read transaction on a reader: every query in it sees the
// same snapshot, and other reads and the writer carry on meanwhile.
func (d *DB) Read(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

// Write runs fn in a write transaction, committing if it returns nil.
// Writes are serialised.
func (d *DB) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SnapshotTo writes a consistent copy of the database to path, which must
// not exist. VACUUM INTO copies inside a read transaction, so writes carry
// on; it runs on a connection of its own because SQLite refuses it on a
// query-only one, even though it only reads the source.
func (d *DB) SnapshotTo(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("sqlitedb: snapshot target %s exists", path)
	}
	c, err := sql.Open("sqlite", d.base)
	if err != nil {
		return fmt.Errorf("sqlitedb: snapshot: %w", err)
	}
	defer c.Close()
	c.SetMaxOpenConns(1)
	if _, err := c.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("sqlitedb: snapshot: %w", err)
	}
	return nil
}

// Migrate brings the schema up to date. migrations[i] moves the schema from
// version i to i+1; the current version is kept in PRAGMA user_version.
// Migrations are append-only: never edit one that has shipped.
func Migrate(ctx context.Context, db *DB, migrations []string) error {
	var version int
	if err := db.w.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("sqlitedb: read schema version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("sqlitedb: database schema version %d is newer than this build understands (%d)", version, len(migrations))
	}
	for v := version; v < len(migrations); v++ {
		err := db.Write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("sqlitedb: migration %d: %w", v+1, err)
		}
	}
	return nil
}
