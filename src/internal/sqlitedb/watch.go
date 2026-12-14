package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Watching a database's changes (ADR-0066). A Watch notes which rows each
// write touches, through SQLite's pre-update hook on the writer connection;
// Cut then reads what those rows hold now, in one read transaction, as a
// Changes. Applied in order to a copy of the database taken before them,
// Changes bring it to the state of the last Cut: every touched row is
// written as it is, or deleted if it is gone. Because they say what a row
// holds rather than what was done to it, a statement rolled back after
// touching rows, or a change also in the copy, does no harm.
//
// A row is identified by its primary key, else by a unique constraint on
// columns that cannot be NULL, else by all its columns -- a table with
// neither may hold the same row twice, and Changes then say how many there
// are.

// ErrBroken means a Watch can no longer tell every change: another
// connection wrote the database, its schema changed, or a change could not
// be read. Reset starts it again from the database as it is.
var ErrBroken = errors.New("sqlitedb: watch broken")

// errNotWatching means Cut was called before Reset.
var errNotWatching = errors.New("sqlitedb: watch not started")

var watches = struct {
	sync.Mutex
	byPath map[string]*Watch
	byDSN  map[string]*Watch
}{byPath: map[string]*Watch{}, byDSN: map[string]*Watch{}}

func init() {
	// Every connection the writer pool of a watched database opens gets the
	// hook, including one database/sql opens again after an error.
	sqlite.RegisterConnectionHook(func(c sqlite.ExecQuerierContext, dsn string) error {
		watches.Lock()
		w := watches.byDSN[dsn]
		watches.Unlock()
		if w == nil {
			return nil
		}
		hr, ok := c.(sqlite.HookRegisterer)
		if !ok {
			return fmt.Errorf("sqlitedb: watching %s: the driver cannot report changes", w.path)
		}
		hr.RegisterPreUpdateHook(w.preUpdate)
		return nil
	})
}

// canonical is the form of path watches are kept under.
func canonical(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// Watched returns the watch of the database file at path, making it if
// there is none: tables names the tables to watch, all of them if empty.
// It must be called before the database is opened. A watch notes nothing
// until Reset.
func Watched(path string, tables ...string) *Watch {
	key := canonical(path)
	watches.Lock()
	defer watches.Unlock()
	if w := watches.byPath[key]; w != nil {
		return w
	}
	w := &Watch{path: key}
	if len(tables) > 0 {
		w.only = map[string]bool{}
		for _, t := range tables {
			w.only[t] = true
		}
	}
	watches.byPath[key] = w
	return w
}

// Unwatch forgets the watch of path. It changes nothing for a database
// already open.
func Unwatch(path string) {
	watches.Lock()
	defer watches.Unlock()
	delete(watches.byPath, canonical(path))
}

// watchFor registers the writer DSN of a database being opened at path, and
// returns its watch, or nil.
func watchFor(path, dsn string) *Watch {
	watches.Lock()
	defer watches.Unlock()
	w := watches.byPath[canonical(path)]
	if w != nil {
		watches.byDSN[dsn] = w
	}
	return w
}

// Watch notes the rows written to one database. It is safe for concurrent
// use.
type Watch struct {
	path      string
	only      map[string]bool
	recording atomic.Bool

	mu      sync.Mutex
	dbs     []*DB // open on the file, newest last
	dsn     string
	schema  map[string]*tableInfo
	touched map[*tableInfo]map[string][]any
	count   int // keys in touched
	broken  error
	// Baselines, taken by Reset and again when another connection or
	// database instance takes over: the writer's data_version, which moves
	// only when another connection commits, and the schema's version.
	conn          any
	dataVersion   int64
	schemaVersion int64
}

// tableInfo says how a watched table's rows are identified.
type tableInfo struct {
	name  string
	cols  []string
	key   []int // the columns identifying a row; nil when only all of them do
	rowid bool  // key is the rowid's alias, which the hook is given
	read  int   // columns the hook reads to learn the key
}

func (w *Watch) attach(d *DB, dsn string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dbs, w.dsn, w.conn = append(w.dbs, d), dsn, nil
}

func (w *Watch) detach(d *DB) {
	w.mu.Lock()
	w.dbs = slices.DeleteFunc(w.dbs, func(x *DB) bool { return x == d })
	last, dsn := len(w.dbs) == 0, w.dsn
	w.mu.Unlock()
	if !last {
		return
	}
	watches.Lock()
	if watches.byDSN[dsn] == w {
		delete(watches.byDSN, dsn)
	}
	watches.Unlock()
}

// attached is the database the watch reads through: the newest open.
func (w *Watch) attached() *DB {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.dbs) == 0 {
		return nil
	}
	return w.dbs[len(w.dbs)-1]
}

// Path is the watched database's file.
func (w *Watch) Path() string { return w.path }

// Watching reports whether the watch notes changes: Reset was called and
// nothing has broken it since.
func (w *Watch) Watching() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.recording.Load() && w.broken == nil
}

// Reset forgets every change noted so far and watches from the database
// as it is now. A copy of the database taken after Reset returns, with the
// Changes of every Cut after it applied in order, is the database as of the
// last of those Cuts.
func (w *Watch) Reset(ctx context.Context) error {
	d := w.attached()
	if d == nil {
		return fmt.Errorf("sqlitedb: watching %s: the database is not open", w.path)
	}
	c, err := d.w.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	schema, err := loadSchema(ctx, c, w.only)
	if err != nil {
		return fmt.Errorf("sqlitedb: watching %s: %w", w.path, err)
	}
	id, dv, sv, err := versions(ctx, c)
	if err != nil {
		return fmt.Errorf("sqlitedb: watching %s: %w", w.path, err)
	}
	w.mu.Lock()
	w.schema, w.touched, w.count, w.broken = schema, map[*tableInfo]map[string][]any{}, 0, nil
	w.conn, w.dataVersion, w.schemaVersion = id, dv, sv
	w.mu.Unlock()
	w.recording.Store(true)
	return nil
}

// Stop stops noting changes and forgets those noted.
func (w *Watch) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.recording.Store(false)
	w.touched, w.count = nil, 0
}

// Pending reports whether a Cut has something to read: rows were touched
// since the last, or the watch broke.
func (w *Watch) Pending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.recording.Load() && (w.count > 0 || w.broken != nil)
}

// maxTouched bounds the rows noted between two Cuts: past it the watch
// breaks, and a full copy of the database is needed instead.
const maxTouched = 4 << 20

// versions reads, on the writer connection c, what tells another
// connection's writes and schema changes.
func versions(ctx context.Context, c *sql.Conn) (id any, dataVersion, schemaVersion int64, err error) {
	c.Raw(func(dc any) error {
		id = dc
		return nil
	})
	if err = c.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&dataVersion); err != nil {
		return
	}
	err = c.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&schemaVersion)
	return
}

// loadSchema reads how the watched tables' rows are identified.
func loadSchema(ctx context.Context, c *sql.Conn, only map[string]bool) (map[string]*tableInfo, error) {
	rows, err := c.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	if err != nil {
		return nil, err
	}
	type tbl struct{ name, sql string }
	var tables []tbl
	for rows.Next() {
		var t tbl
		if err := rows.Scan(&t.name, &t.sql); err != nil {
			rows.Close()
			return nil, err
		}
		if only == nil || only[t.name] {
			tables = append(tables, t)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]*tableInfo{}
	for _, t := range tables {
		ti, err := tableOf(ctx, c, t.name, strings.Contains(strings.ToUpper(t.sql), "WITHOUT ROWID"))
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", t.name, err)
		}
		out[t.name] = ti
	}
	return out, nil
}

func tableOf(ctx context.Context, c *sql.Conn, name string, withoutRowid bool) (*tableInfo, error) {
	t := &tableInfo{name: name}
	rows, err := c.QueryContext(ctx, `SELECT name, type, "notnull", pk FROM pragma_table_info(?)`, name)
	if err != nil {
		return nil, err
	}
	type col struct {
		name, typ string
		notnull   bool
		pk        int
	}
	var cols []col
	for rows.Next() {
		var cl col
		if err := rows.Scan(&cl.name, &cl.typ, &cl.notnull, &cl.pk); err != nil {
			rows.Close()
			return nil, err
		}
		cols = append(cols, cl)
		t.cols = append(t.cols, cl.name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	index := func(n string) int { return slices.Index(t.cols, n) }
	// The primary key, in its own order.
	var pk []int
	for i, cl := range cols {
		if cl.pk > 0 {
			pk = append(pk, i)
		}
	}
	slices.SortFunc(pk, func(a, b int) int { return cols[a].pk - cols[b].pk })
	switch {
	case len(pk) == 1 && !withoutRowid && strings.EqualFold(cols[pk[0]].typ, "INTEGER"):
		t.key, t.rowid = pk, true
	case len(pk) > 0:
		t.key = pk
	default:
		// A unique constraint over columns that cannot be NULL, the first by
		// name; partial indexes do not count.
		irows, err := c.QueryContext(ctx, `SELECT name FROM pragma_index_list(?) WHERE "unique" AND NOT partial ORDER BY name`, name)
		if err != nil {
			return nil, err
		}
		var names []string
		for irows.Next() {
			var n string
			if err := irows.Scan(&n); err != nil {
				irows.Close()
				return nil, err
			}
			names = append(names, n)
		}
		irows.Close()
		if err := irows.Err(); err != nil {
			return nil, err
		}
		for _, idx := range names {
			crows, err := c.QueryContext(ctx, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, idx)
			if err != nil {
				return nil, err
			}
			var key []int
			ok := true
			for crows.Next() {
				var n sql.NullString
				if err := crows.Scan(&n); err != nil {
					crows.Close()
					return nil, err
				}
				i := index(n.String)
				if !n.Valid || i < 0 || !cols[i].notnull {
					ok = false
				}
				key = append(key, i)
			}
			crows.Close()
			if err := crows.Err(); err != nil {
				return nil, err
			}
			if ok && len(key) > 0 {
				t.key = key
				break
			}
		}
	}
	t.read = len(t.cols)
	if t.key != nil {
		t.read = slices.Max(t.key) + 1
	}
	return t, nil
}

// preUpdate notes the row a change touches: before an update, both the old
// key and the new.
func (w *Watch) preUpdate(d sqlite.SQLitePreUpdateData) {
	if !w.recording.Load() || d.DatabaseName != "main" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.schema[d.TableName]
	if t == nil || w.broken != nil || w.touched == nil {
		return
	}
	note := func(newRow bool) bool {
		var key []any
		if t.rowid {
			id := d.OldRowID
			if newRow {
				id = d.NewRowID
			}
			key = []any{id}
		} else {
			vals := make([]any, t.read)
			var err error
			if newRow {
				err = d.New(vals...)
			} else {
				err = d.Old(vals...)
			}
			if err != nil {
				w.broken = fmt.Errorf("%w: reading a change to %s: %v", ErrBroken, t.name, err)
				return false
			}
			if t.key == nil {
				key = vals
			} else {
				key = make([]any, len(t.key))
				for i, c := range t.key {
					key[i] = vals[c]
				}
			}
		}
		w.touch(t, key)
		return true
	}
	switch d.Op {
	case sqlite3.SQLITE_INSERT:
		note(true)
	case sqlite3.SQLITE_DELETE:
		note(false)
	case sqlite3.SQLITE_UPDATE:
		if note(false) && !(t.rowid && d.OldRowID == d.NewRowID) {
			note(true)
		}
	}
}

// touch notes key of t; w.mu is held.
func (w *Watch) touch(t *tableInfo, key []any) {
	k, err := appendValues(nil, key)
	if err != nil {
		w.broken = fmt.Errorf("%w: a key of %s: %v", ErrBroken, t.name, err)
		return
	}
	m := w.touched[t]
	if m == nil {
		m = map[string][]any{}
		w.touched[t] = m
	}
	if _, ok := m[string(k)]; ok {
		return
	}
	m[string(k)] = key
	if w.count++; w.count > maxTouched {
		w.broken = fmt.Errorf("%w: over %d rows of %s changed between two cuts", ErrBroken, maxTouched, w.path)
		w.touched, w.count = map[*tableInfo]map[string][]any{}, 0
	}
}

// Cut returns what the rows touched since the last Cut hold now, and
// starts noting afresh. It holds the writer for a moment, so no write is
// half done: each is wholly in these Changes or wholly in the next. A Cut
// that fails, or whose Changes cannot be kept, gives its rows back with
// Retouch, so the next Cut takes them.
//
// Cut fails with ErrBroken if another connection wrote the database or
// its schema changed since Reset.
func (w *Watch) Cut(ctx context.Context) (*Changes, error) {
	d := w.attached()
	if d == nil {
		return nil, fmt.Errorf("sqlitedb: watching %s: the database is not open", w.path)
	}
	// The read takes a connection of its own, before the writer: one from
	// the readers could be waited for while the writer is held, by a
	// caller holding the last reader and waiting for the writer.
	rc, err := d.cutReader.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	c, err := d.w.Conn(ctx)
	if err != nil {
		return nil, err
	}
	release := func() {
		if c != nil {
			c.Close()
			c = nil
		}
	}
	defer release()
	id, dv, sv, err := versions(ctx, c)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	if !w.recording.Load() {
		w.mu.Unlock()
		return nil, errNotWatching
	}
	if w.broken == nil {
		switch {
		case sv != w.schemaVersion:
			w.broken = fmt.Errorf("%w: the schema of %s changed", ErrBroken, w.path)
		case id != w.conn:
			// The writer reconnected, or the database was opened again in
			// this process: its data_version starts afresh.
			w.conn, w.dataVersion = id, dv
		case dv != w.dataVersion:
			w.broken = fmt.Errorf("%w: another connection wrote %s", ErrBroken, w.path)
		}
	}
	if w.broken != nil {
		err := w.broken
		w.mu.Unlock()
		return nil, err
	}
	touched, schema := w.touched, w.schema
	w.touched, w.count = map[*tableInfo]map[string][]any{}, 0
	w.mu.Unlock()

	// A read transaction begun before the writer goes on sees every write
	// whose rows were noted, and none noted after.
	tx, err := rc.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err == nil {
		var n int64
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&n); err != nil {
			tx.Rollback()
		}
	}
	release()
	if err != nil {
		w.retouch(touched)
		return nil, err
	}
	defer tx.Rollback()
	ch, err := readChanges(ctx, tx, touched, schema)
	if err != nil {
		w.retouch(touched)
		return nil, fmt.Errorf("sqlitedb: watching %s: %w", w.path, err)
	}
	return ch, nil
}

func (w *Watch) retouch(touched map[*tableInfo]map[string][]any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.touched == nil || w.broken != nil {
		return
	}
	for t, keys := range touched {
		if w.schema[t.name] != t {
			continue // Reset since: the copy it starts from has them
		}
		for _, k := range keys {
			w.touch(t, k)
		}
	}
}

// Retouch gives back the rows of Changes that could not be kept, so the
// next Cut reads them again.
func (w *Watch) Retouch(c *Changes) {
	if c == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.touched == nil || w.broken != nil {
		return
	}
	for _, tc := range c.Tables {
		t := w.schema[tc.Name]
		if t == nil || !slices.Equal(t.cols, tc.Columns) {
			continue
		}
		for _, row := range tc.Rows {
			if t.key == nil {
				w.touch(t, row)
				continue
			}
			key := make([]any, len(t.key))
			for i, c := range t.key {
				key[i] = row[c]
			}
			w.touch(t, key)
		}
		for _, key := range tc.Gone {
			w.touch(t, key)
		}
	}
}

// readChanges reads, in tx, what the touched rows hold, and the watched
// tables' AUTOINCREMENT counters.
func readChanges(ctx context.Context, tx *sql.Tx, touched map[*tableInfo]map[string][]any, schema map[string]*tableInfo) (*Changes, error) {
	ch := &Changes{}
	tables := make([]*tableInfo, 0, len(touched))
	for t := range touched {
		tables = append(tables, t)
	}
	slices.SortFunc(tables, func(a, b *tableInfo) int { return strings.Compare(a.name, b.name) })
	for _, t := range tables {
		keys := touched[t]
		tc := TableChanges{Name: t.name, Columns: t.cols, Key: t.key}
		list := make([]string, 0, len(keys))
		for k := range keys {
			list = append(list, k)
		}
		slices.Sort(list)
		if t.key == nil {
			st, err := tx.PrepareContext(ctx, `SELECT count(*) FROM `+quote(t.name)+` WHERE `+matchAll(t.cols, nil))
			if err != nil {
				return nil, err
			}
			for _, k := range list {
				row := keys[k]
				var n int64
				if err := st.QueryRowContext(ctx, row...).Scan(&n); err != nil {
					st.Close()
					return nil, err
				}
				tc.Rows = append(tc.Rows, row)
				tc.Counts = append(tc.Counts, n)
			}
			st.Close()
		} else {
			st, err := tx.PrepareContext(ctx, `SELECT `+valueList(t.cols)+` FROM `+quote(t.name)+` WHERE `+matchAll(t.cols, t.key))
			if err != nil {
				return nil, err
			}
			for _, k := range list {
				key := keys[k]
				row := make([]any, len(t.cols))
				ptrs := make([]any, len(row))
				for i := range row {
					ptrs[i] = &row[i]
				}
				err := st.QueryRowContext(ctx, key...).Scan(ptrs...)
				switch {
				case errors.Is(err, sql.ErrNoRows):
					tc.Gone = append(tc.Gone, key)
				case err != nil:
					st.Close()
					return nil, err
				default:
					tc.Rows = append(tc.Rows, row)
				}
			}
			st.Close()
		}
		ch.Tables = append(ch.Tables, tc)
	}
	// AUTOINCREMENT's counters: no hook tells their changes, and an insert
	// that does nothing -- OR IGNORE -- may move one, so every Cut takes
	// all of the watched tables'. There are few.
	var hasSeq int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = 'sqlite_sequence'`).Scan(&hasSeq); err != nil {
		return nil, err
	}
	if hasSeq > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT name, seq FROM sqlite_sequence ORDER BY name`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var s Sequence
			if err := rows.Scan(&s.Table, &s.Seq); err != nil {
				rows.Close()
				return nil, err
			}
			if schema[s.Table] != nil {
				ch.Sequences = append(ch.Sequences, s)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return ch, nil
}

func quote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func columnList(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = quote(c)
	}
	return strings.Join(q, ", ")
}

// valueList selects the columns' values as stored: through unary +, which
// changes no value but hides the declared type, so the driver turns none
// into a time or a bool.
func valueList(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = "+" + quote(c)
	}
	return strings.Join(q, ", ")
}

// matchAll is a WHERE clause matching the given columns -- all of them if
// key is nil -- to parameters in that order; IS, so NULL matches NULL.
func matchAll(cols []string, key []int) string {
	var parts []string
	if key == nil {
		for _, c := range cols {
			parts = append(parts, quote(c)+" IS ?")
		}
	} else {
		for _, i := range key {
			parts = append(parts, quote(cols[i])+" IS ?")
		}
	}
	return strings.Join(parts, " AND ")
}

// Apply writes Changes, in order, to the database file at path, which no
// one else may have open: rows gone are deleted, the rest written as they
// were. Triggers are set aside meanwhile, and foreign keys not enforced:
// what triggers and cascades did is in the Changes already. All of it is
// one transaction.
func Apply(ctx context.Context, path string, batches ...*Changes) error {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(10000)&_pragma=foreign_keys(OFF)&_txlock=immediate")
	if err != nil {
		return fmt.Errorf("sqlitedb: apply to %s: %w", path, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlitedb: apply to %s: %w", path, err)
	}
	defer tx.Rollback()
	type trigger struct{ name, sql string }
	var triggers []trigger
	rows, err := tx.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type = 'trigger' ORDER BY name`)
	if err != nil {
		return fmt.Errorf("sqlitedb: apply to %s: %w", path, err)
	}
	for rows.Next() {
		var t trigger
		if err := rows.Scan(&t.name, &t.sql); err != nil {
			rows.Close()
			return fmt.Errorf("sqlitedb: apply to %s: %w", path, err)
		}
		triggers = append(triggers, t)
	}
	rows.Close()
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER `+quote(t.name)); err != nil {
			return fmt.Errorf("sqlitedb: apply to %s: %w", path, err)
		}
	}
	for i, b := range batches {
		if err := applyOne(ctx, tx, b); err != nil {
			return fmt.Errorf("sqlitedb: apply to %s, changes %d of %d: %w", path, i+1, len(batches), err)
		}
	}
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, t.sql); err != nil {
			return fmt.Errorf("sqlitedb: apply to %s: trigger %s: %w", path, t.name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlitedb: apply to %s: %w", path, err)
	}
	return nil
}

func applyOne(ctx context.Context, tx *sql.Tx, b *Changes) error {
	for _, tc := range b.Tables {
		if err := checkColumns(ctx, tx, tc); err != nil {
			return err
		}
	}
	// Deletes first: a row written next may take the unique key of one gone.
	for _, tc := range b.Tables {
		var st *sql.Stmt
		var err error
		if tc.Key == nil {
			st, err = tx.PrepareContext(ctx, `DELETE FROM `+quote(tc.Name)+` WHERE `+matchAll(tc.Columns, nil))
		} else {
			st, err = tx.PrepareContext(ctx, `DELETE FROM `+quote(tc.Name)+` WHERE `+matchAll(tc.Columns, tc.Key))
		}
		if err != nil {
			return err
		}
		gone := tc.Gone
		if tc.Key == nil {
			gone = tc.Rows // every copy goes; as many as there are come back below
		}
		for _, k := range gone {
			if _, err := st.ExecContext(ctx, k...); err != nil {
				st.Close()
				return fmt.Errorf("%s: %w", tc.Name, err)
			}
		}
		st.Close()
	}
	for _, tc := range b.Tables {
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(tc.Columns)), ", ")
		verb := "INSERT OR REPLACE"
		if tc.Key == nil {
			verb = "INSERT"
		}
		st, err := tx.PrepareContext(ctx, verb+` INTO `+quote(tc.Name)+` (`+columnList(tc.Columns)+`) VALUES (`+marks+`)`)
		if err != nil {
			return err
		}
		for i, row := range tc.Rows {
			n := int64(1)
			if tc.Key == nil {
				n = tc.Counts[i]
			}
			for ; n > 0; n-- {
				if _, err := st.ExecContext(ctx, row...); err != nil {
					st.Close()
					return fmt.Errorf("%s: %w", tc.Name, err)
				}
			}
		}
		st.Close()
	}
	for _, s := range b.Sequences {
		res, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq = ? WHERE name = ?`, s.Seq, s.Table)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence (name, seq) VALUES (?, ?)`, s.Table, s.Seq); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkColumns makes sure the table has every column the Changes name.
func checkColumns(ctx context.Context, tx *sql.Tx, tc TableChanges) error {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, tc.Name)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		have[n] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(have) == 0 {
		return fmt.Errorf("no table %s", tc.Name)
	}
	for _, c := range tc.Columns {
		if !have[c] {
			return fmt.Errorf("table %s has no column %s", tc.Name, c)
		}
	}
	for i, row := range tc.Rows {
		if len(row) != len(tc.Columns) {
			return fmt.Errorf("table %s: row %d has %d values for %d columns", tc.Name, i, len(row), len(tc.Columns))
		}
	}
	if tc.Key == nil && len(tc.Counts) != len(tc.Rows) {
		return fmt.Errorf("table %s: %d counts for %d rows", tc.Name, len(tc.Counts), len(tc.Rows))
	}
	for _, k := range tc.Gone {
		if len(k) != len(tc.Key) {
			return fmt.Errorf("table %s: a key of %d values for %d columns", tc.Name, len(k), len(tc.Key))
		}
	}
	return nil
}
