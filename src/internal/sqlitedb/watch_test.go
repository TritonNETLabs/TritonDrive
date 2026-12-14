package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// watchSchema has a table of each kind a Watch must handle: a rowid alias
// with AUTOINCREMENT and a unique column, WITHOUT ROWID, a text primary key
// on a rowid table, a unique key but no primary key, no key at all, a
// foreign key that cascades, triggers writing another table, and columns
// whose declared type the driver would turn into a time or a bool.
const watchSchema = `
CREATE TABLE a (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT UNIQUE, v BLOB, r REAL);
CREATE TABLE b (k TEXT NOT NULL, n INTEGER NOT NULL, val TEXT, PRIMARY KEY (k, n)) WITHOUT ROWID;
CREATE TABLE c (id INTEGER NOT NULL, born INTEGER NOT NULL, x TEXT, UNIQUE (id, born));
CREATE TABLE d (p INTEGER NOT NULL, q TEXT);
CREATE TABLE e (id INTEGER PRIMARY KEY, a_id INTEGER NOT NULL REFERENCES a (id) ON DELETE CASCADE, t TEXT);
CREATE TABLE f (id INTEGER PRIMARY KEY AUTOINCREMENT, msg TEXT NOT NULL);
CREATE TABLE g (k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE ts (k INTEGER PRIMARY KEY, at DATETIME, flag BOOLEAN);
CREATE TABLE skip (k INTEGER PRIMARY KEY, v TEXT);
CREATE TRIGGER a_ins AFTER INSERT ON a BEGIN INSERT INTO f (msg) VALUES ('ins ' || NEW.name); END;
CREATE TRIGGER a_del AFTER DELETE ON a BEGIN INSERT INTO f (msg) VALUES ('del ' || OLD.name); END;
`

// openWatched makes a database with watchSchema, watched (all tables, or
// only those named), and starts the watch.
func openWatched(t *testing.T, tables ...string) (*DB, *Watch) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "w.db")
	w := Watched(path, tables...)
	t.Cleanup(func() { Unwatch(path) })
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, watchSchema); err != nil {
		t.Fatal(err)
	}
	if err := w.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	return db, w
}

// dump is every row of every table, and the schema, as text: equal dumps
// are equal databases.
func dump(t *testing.T, path string) map[string][]string {
	t.Helper()
	ctx := context.Background()
	db, err := Open(path, Options{Readers: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return dumpDB(t, ctx, db)
}

func dumpDB(t *testing.T, ctx context.Context, db *DB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	rows, err := db.QueryContext(ctx, `SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var typ, name, tbl string
		var sql *string
		if err := rows.Scan(&typ, &name, &tbl, &sql); err != nil {
			t.Fatal(err)
		}
		s := ""
		if sql != nil {
			s = *sql
		}
		out["(schema)"] = append(out["(schema)"], typ+" "+name+" "+tbl+" "+s)
		if typ == "table" {
			tables = append(tables, name)
		}
	}
	rows.Close()
	for _, tb := range tables {
		var cols []string
		crows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, tb)
		if err != nil {
			t.Fatal(err)
		}
		for crows.Next() {
			var c string
			crows.Scan(&c)
			cols = append(cols, "quote("+quote(c)+")")
		}
		crows.Close()
		r, err := db.QueryContext(ctx, `SELECT `+strings.Join(cols, ` || ',' || `)+` FROM `+quote(tb))
		if err != nil {
			t.Fatal(err)
		}
		list := []string{}
		for r.Next() {
			var s string
			if err := r.Scan(&s); err != nil {
				t.Fatal(err)
			}
			list = append(list, s)
		}
		r.Close()
		slices.Sort(list)
		out[tb] = list
	}
	return out
}

func copyOf(t *testing.T, db *DB) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "copy.db")
	if err := db.SnapshotTo(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return p
}

func cut(t *testing.T, w *Watch) *Changes {
	t.Helper()
	ch, err := w.Cut(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Every Changes goes through the encoding, as a journal's do.
	raw, err := ch.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var back Changes
	if err := back.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	return &back
}

func sameDump(t *testing.T, what string, got, want map[string][]string) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	for k := range want {
		if !reflect.DeepEqual(got[k], want[k]) {
			t.Errorf("%s: table %s:\n got %q\nwant %q", what, k, got[k], want[k])
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: extra table %s", what, k)
		}
	}
}

func exec(t *testing.T, db *DB, q string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func TestWatchReplaysEveryKindOfChange(t *testing.T) {
	ctx := context.Background()
	db, w := openWatched(t)
	base := copyOf(t, db)

	exec(t, db, `INSERT INTO a (name, v, r) VALUES ('one', x'00ff', 1.5), ('two', NULL, -2), ('three', x'', 0.1)`)
	exec(t, db, `INSERT INTO b VALUES ('k', 1, 'x'), ('k', 2, 'y'), ('j', 1, NULL)`)
	exec(t, db, `INSERT INTO c VALUES (1, 10, 'a'), (1, 11, 'b'), (2, 10, 'c')`)
	exec(t, db, `INSERT INTO d VALUES (1, 'dup'), (1, 'dup'), (2, NULL), (3, 'x')`)
	exec(t, db, `INSERT INTO e (a_id, t) VALUES (1, 'child of one'), (1, 'another'), (2, 'child of two')`)
	exec(t, db, `INSERT INTO g VALUES ('alpha', '1'), ('beta', '2')`)
	exec(t, db, `INSERT INTO ts VALUES (1, '2026-12-14 10:00:00', 1), (2, 'not a time', 0)`)
	exec(t, db, `INSERT INTO skip VALUES (1, 'not watched? watched: all tables are')`)
	at1 := dumpDB(t, ctx, db)
	ch1 := cut(t, w)

	// After the first cut: updates, a key that moves, deletes that cascade
	// and fire triggers, REPLACE over a unique column, a copy of a row
	// removed from a table without keys, and writes rolled back.
	exec(t, db, `UPDATE a SET r = r * 10 WHERE name = 'two'`)
	exec(t, db, `UPDATE a SET id = 50 WHERE name = 'three'`)
	exec(t, db, `DELETE FROM a WHERE name = 'one'`) // cascades to e, trigger writes f
	exec(t, db, `INSERT OR REPLACE INTO a (name, v, r) VALUES ('two', x'01', 7)`)
	exec(t, db, `UPDATE b SET n = 3 WHERE k = 'k' AND n = 2`)
	exec(t, db, `DELETE FROM b WHERE k = 'j'`)
	exec(t, db, `UPDATE c SET born = 12 WHERE id = 1 AND born = 10`)
	exec(t, db, `DELETE FROM d WHERE rowid = (SELECT min(rowid) FROM d WHERE p = 1)`)
	exec(t, db, `UPDATE d SET q = 'changed' WHERE p = 3`)
	exec(t, db, `UPDATE g SET k = 'gamma' WHERE k = 'beta'`)
	exec(t, db, `UPDATE ts SET flag = 2, at = 'later' WHERE k = 1`)
	// A statement that fails halfway: its first row was written, then
	// undone.
	if _, err := db.ExecContext(ctx, `INSERT INTO g VALUES ('delta', 'x'), ('alpha', 'clash')`); err == nil {
		t.Fatal("a clashing insert worked")
	}
	// A transaction rolled back.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.ExecContext(ctx, `INSERT INTO a (name) VALUES ('ghost')`)
	tx.ExecContext(ctx, `DELETE FROM c`)
	tx.Rollback()
	mid := copyOf(t, db) // a copy taken between two cuts
	exec(t, db, `INSERT INTO a (name) VALUES ('four')`)
	exec(t, db, `DELETE FROM a WHERE name = 'four'`) // inserted and gone before the cut
	exec(t, db, `INSERT INTO e (a_id, t) SELECT id, 'late' FROM a WHERE name = 'two'`)
	at2 := dumpDB(t, ctx, db)
	ch2 := cut(t, w)

	if ch := cut(t, w); !ch.Empty() {
		t.Errorf("a cut with nothing touched read %+v", ch)
	}

	replayed := func(from string, batches ...*Changes) map[string][]string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "replay.db")
		if err := copyFile(from, p); err != nil {
			t.Fatal(err)
		}
		if err := Apply(ctx, p, batches...); err != nil {
			t.Fatal(err)
		}
		return dump(t, p)
	}
	sameDump(t, "base + first cut", replayed(base, ch1), at1)
	sameDump(t, "base + both cuts", replayed(base, ch1, ch2), at2)
	sameDump(t, "copy between cuts + second cut", replayed(mid, ch2), at2)
	// Changes say what rows hold, not what was done: applying one again
	// changes nothing.
	sameDump(t, "both cuts twice", replayed(base, ch1, ch2, ch1, ch2), at2)
}

func copyFile(src, dst string) error {
	db, err := Open(src, Options{Readers: 1})
	if err != nil {
		return err
	}
	defer db.Close()
	return db.SnapshotTo(context.Background(), dst)
}

// TestWatchReplaysRandomWork replays random writes, cut at random points,
// onto copies taken at random points.
func TestWatchReplaysRandomWork(t *testing.T) {
	ctx := context.Background()
	for seed := range uint64(4) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 1))
			db, w := openWatched(t)
			type point struct {
				copy  string
				after int // cuts taken before the copy
			}
			points := []point{{copy: copyOf(t, db)}}
			var cuts []*Changes
			var states []map[string][]string
			for step := range 400 {
				randomWrite(t, db, rng)
				switch rng.IntN(25) {
				case 0:
					points = append(points, point{copy: copyOf(t, db), after: len(cuts)})
				case 1, 2:
					states = append(states, dumpDB(t, ctx, db))
					cuts = append(cuts, cut(t, w))
				}
				_ = step
			}
			states = append(states, dumpDB(t, ctx, db))
			cuts = append(cuts, cut(t, w))
			for i, p := range points {
				for _, upto := range []int{p.after, (p.after + len(cuts) - 1) / 2, len(cuts) - 1} {
					dst := filepath.Join(t.TempDir(), "replay.db")
					if err := copyFile(p.copy, dst); err != nil {
						t.Fatal(err)
					}
					if err := Apply(ctx, dst, cuts[p.after:upto+1]...); err != nil {
						t.Fatal(err)
					}
					sameDump(t, fmt.Sprintf("copy %d + cuts %d..%d", i, p.after, upto), dump(t, dst), states[upto])
				}
			}
		})
	}
}

func randomWrite(t *testing.T, db *DB, rng *rand.Rand) {
	t.Helper()
	ctx := context.Background()
	n := func(k int) int { return rng.IntN(k) }
	var q string
	var args []any
	switch n(14) {
	case 0:
		q, args = `INSERT OR IGNORE INTO a (name, v, r) VALUES (?, ?, ?)`, []any{fmt.Sprint("n", n(30)), []byte{byte(n(256))}, rng.Float64()}
	case 1:
		q, args = `DELETE FROM a WHERE id = ?`, []any{n(40)}
	case 2:
		q, args = `UPDATE OR IGNORE a SET id = ? WHERE id = ? AND id NOT IN (SELECT a_id FROM e)`, []any{n(60), n(40)}
	case 3:
		q, args = `INSERT OR REPLACE INTO b VALUES (?, ?, ?)`, []any{fmt.Sprint("k", n(5)), n(5), fmt.Sprint(n(100))}
	case 4:
		q, args = `DELETE FROM b WHERE k = ?`, []any{fmt.Sprint("k", n(5))}
	case 5:
		q, args = `INSERT OR REPLACE INTO c VALUES (?, ?, ?)`, []any{n(5), n(5), fmt.Sprint(n(100))}
	case 6:
		q, args = `UPDATE OR REPLACE c SET born = born + 1 WHERE id = ?`, []any{n(5)}
	case 7:
		q, args = `INSERT INTO d VALUES (?, ?)`, []any{n(4), []any{nil, "x", "y"}[n(3)]}
	case 8:
		q, args = `DELETE FROM d WHERE rowid IN (SELECT rowid FROM d WHERE p = ? LIMIT 1)`, []any{n(4)}
	case 9:
		q, args = `INSERT INTO e (a_id, t) SELECT id, ? FROM a ORDER BY random() LIMIT 1`, []any{fmt.Sprint(n(100))}
	case 10:
		q, args = `DELETE FROM e WHERE id = ?`, []any{n(30)}
	case 11:
		q, args = `INSERT OR REPLACE INTO g VALUES (?, ?)`, []any{fmt.Sprint("g", n(8)), fmt.Sprint(n(100))}
	case 12:
		q, args = `UPDATE OR IGNORE g SET k = ? WHERE k = ?`, []any{fmt.Sprint("g", n(8)), fmt.Sprint("g", n(8))}
	case 13:
		// A transaction that may roll back.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		tx.ExecContext(ctx, `INSERT OR IGNORE INTO a (name) VALUES (?)`, fmt.Sprint("t", n(30)))
		tx.ExecContext(ctx, `DELETE FROM d WHERE p = ?`, n(4))
		if n(2) == 0 {
			tx.Rollback()
		} else if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := db.ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("%s %v: %v", q, args, err)
	}
}

func TestWatchOnlyNamedTables(t *testing.T) {
	ctx := context.Background()
	db, w := openWatched(t, "a", "g")
	exec(t, db, `INSERT INTO a (name) VALUES ('x')`)
	exec(t, db, `INSERT INTO g VALUES ('k', 'v')`)
	exec(t, db, `INSERT INTO skip VALUES (1, 'ignored')`)
	ch := cut(t, w)
	var names []string
	for _, tc := range ch.Tables {
		names = append(names, tc.Name)
	}
	if !slices.Equal(names, []string{"a", "g"}) {
		t.Errorf("tables %v, want [a g]: f is written by a trigger but not watched", names)
	}
	_ = ctx
}

func TestWatchBreaksOnAnotherWriter(t *testing.T) {
	ctx := context.Background()
	db, w := openWatched(t)
	exec(t, db, `INSERT INTO g VALUES ('k', 'v')`)
	cut(t, w)

	// Another connection -- another process, for SQLite -- writes.
	other, err := sql.Open("sqlite", "file:"+db.Path())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, `INSERT INTO g VALUES ('elsewhere', 'v')`); err != nil {
		t.Fatal(err)
	}
	other.Close()
	exec(t, db, `INSERT INTO g VALUES ('here', 'v')`)
	if _, err := w.Cut(ctx); !errors.Is(err, ErrBroken) {
		t.Fatalf("cut after another writer: %v, want ErrBroken", err)
	}
	if w.Watching() {
		t.Error("a broken watch says it is watching")
	}
	if err := w.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO g VALUES ('after', 'v')`)
	if ch := cut(t, w); ch.Rows() != 1 {
		t.Errorf("after Reset a cut read %d rows, want 1", ch.Rows())
	}
}

// A second Open of a watched file in this process -- a tool, a test --
// shares the watch; closing it leaves the first watched.
func TestWatchSecondOpen(t *testing.T) {
	ctx := context.Background()
	db, w := openWatched(t)
	again, err := Open(db.Path())
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	exec(t, db, `INSERT INTO g VALUES ('k', 'v')`)
	ch, err := w.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Rows() != 1 {
		t.Errorf("cut read %d rows, want 1", ch.Rows())
	}
}

func TestWatchBreaksOnSchemaChange(t *testing.T) {
	ctx := context.Background()
	db, w := openWatched(t)
	exec(t, db, `ALTER TABLE g ADD COLUMN extra TEXT`)
	if _, err := w.Cut(ctx); !errors.Is(err, ErrBroken) {
		t.Fatalf("cut after a schema change: %v, want ErrBroken", err)
	}
}

func TestWatchRetouch(t *testing.T) {
	ctx := context.Background()
	db, w := openWatched(t)
	base := copyOf(t, db)
	exec(t, db, `INSERT INTO a (name) VALUES ('kept')`)
	exec(t, db, `INSERT INTO d VALUES (1, 'x')`)
	lost := cut(t, w)
	w.Retouch(lost) // the changes could not be kept
	exec(t, db, `INSERT INTO g VALUES ('k', 'v')`)
	ch := cut(t, w)
	p := filepath.Join(t.TempDir(), "r.db")
	if err := copyFile(base, p); err != nil {
		t.Fatal(err)
	}
	if err := Apply(ctx, p, ch); err != nil {
		t.Fatal(err)
	}
	sameDump(t, "base + the cut after a retouch", dump(t, p), dumpDB(t, ctx, db))
}

func TestChangesEncoding(t *testing.T) {
	c := &Changes{
		Tables: []TableChanges{
			{Name: "t", Columns: []string{"a", "b"}, Key: []int{0},
				Rows: [][]any{{int64(-5), "x"}, {int64(1 << 40), []byte{}}, {int64(0), 1.25}},
				Gone: [][]any{{int64(9)}, {nil}}},
			{Name: "u", Columns: []string{"x"}, Rows: [][]any{{"dup"}, {nil}}, Counts: []int64{2, 0}},
		},
		Sequences: []Sequence{{"t", 42}},
	}
	raw, err := c.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var back Changes
	if err := back.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(&back, c) {
		t.Errorf("round trip:\n got %#v\nwant %#v", back, *c)
	}
	// Every cut-short or changed encoding fails or decodes; none panics.
	for i := range raw {
		var x Changes
		if err := x.UnmarshalBinary(raw[:i]); err == nil {
			t.Errorf("%d of %d bytes decoded", i, len(raw))
		}
		bad := slices.Clone(raw)
		bad[i] ^= 0xff
		x.UnmarshalBinary(bad)
	}
	if _, err := (&Changes{Tables: []TableChanges{{Name: "t", Columns: []string{"a"}, Key: []int{0}, Rows: [][]any{{true}}}}}).MarshalBinary(); err == nil {
		t.Error("a bool encoded")
	}
}
