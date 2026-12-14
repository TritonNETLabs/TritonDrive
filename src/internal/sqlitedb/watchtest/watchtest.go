// Package watchtest checks that a database's changes, as a Watch reads
// them (ADR-0066), rebuild it: a store's own test suite runs with every
// change watched and cut all the while, as a pool's journal would, and at
// the end of each test a copy from its start, with every cut applied, must
// equal the database row for row.
package watchtest

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

// Check watches the database file at path -- the tables named, all of them
// if none -- for the rest of the test. It must be called before the file
// is opened; start must be called once it is open and migrated.
func Check(t *testing.T, path string, tables ...string) (start func()) {
	t.Helper()
	w := sqlitedb.Watched(path, tables...)
	t.Cleanup(func() { sqlitedb.Unwatch(path) })
	return func() {
		t.Helper()
		ctx := context.Background()
		if err := w.Reset(ctx); err != nil {
			t.Fatal(err)
		}
		base := filepath.Join(t.TempDir(), "watch-base.db")
		db, err := sqlitedb.Open(path, sqlitedb.Options{Readers: 1})
		if err != nil {
			t.Fatal(err)
		}
		err = db.SnapshotTo(ctx, base)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}

		var (
			mu   sync.Mutex
			cuts []*sqlitedb.Changes
			errs []error
		)
		keep := func(ch *sqlitedb.Changes, err error) {
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			// Through the encoding, as a journal's are.
			raw, err := ch.MarshalBinary()
			if err == nil {
				var back sqlitedb.Changes
				if err = back.UnmarshalBinary(raw); err == nil {
					cuts = append(cuts, &back)
				}
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			tick := time.NewTicker(2 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
				}
				ch, err := w.Cut(ctx)
				if err != nil && !errors.Is(err, sqlitedb.ErrBroken) &&
					(strings.Contains(err.Error(), "not open") || strings.Contains(err.Error(), "database is closed")) {
					continue // the test closed the store; the last cut reopens it
				}
				keep(ch, err)
			}
		}()

		t.Cleanup(func() {
			close(stop)
			<-done
			db, err := sqlitedb.Open(path, sqlitedb.Options{Readers: 1})
			if err != nil {
				t.Errorf("watch: reopening %s: %v", path, err)
				return
			}
			keep(w.Cut(ctx))
			live := Dump(t, db, tables...)
			db.Close()
			if len(errs) > 0 {
				t.Errorf("watch: %v", errors.Join(errs...))
				return
			}
			replay := filepath.Join(t.TempDir(), "watch-replay.db")
			if err := copyFile(base, replay); err != nil {
				t.Fatal(err)
			}
			if err := sqlitedb.Apply(ctx, replay, cuts...); err != nil {
				t.Errorf("watch: applying %d cuts: %v", len(cuts), err)
				return
			}
			rdb, err := sqlitedb.Open(replay, sqlitedb.Options{Readers: 1})
			if err != nil {
				t.Fatal(err)
			}
			got := Dump(t, rdb, tables...)
			rdb.Close()
			Same(t, "the start's copy with every cut applied", got, live)
		})
	}
}

func copyFile(src, dst string) error {
	db, err := sqlitedb.Open(src, sqlitedb.Options{Readers: 1})
	if err != nil {
		return err
	}
	defer db.Close()
	return db.SnapshotTo(context.Background(), dst)
}

// Dump is the rows of the tables named -- all of them, and the schema, if
// none -- as text, each table's sorted; equal dumps are equal databases.
// AUTOINCREMENT counters are under sqlite_sequence.
func Dump(t *testing.T, db *sqlitedb.DB, tables ...string) map[string][]string {
	t.Helper()
	ctx := context.Background()
	out := map[string][]string{}
	only := map[string]bool{}
	for _, tb := range tables {
		only[tb] = true
	}
	rows, err := db.QueryContext(ctx, `SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_master ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var typ, name, tbl, sql string
		if err := rows.Scan(&typ, &name, &tbl, &sql); err != nil {
			t.Fatal(err)
		}
		if len(only) == 0 {
			out["(schema)"] = append(out["(schema)"], typ+" "+name+" "+tbl+" "+sql)
		}
		if typ == "table" && (len(only) == 0 || only[name] || name == "sqlite_sequence") {
			names = append(names, name)
		}
	}
	rows.Close()
	for _, tb := range names {
		var cols []string
		crows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, tb)
		if err != nil {
			t.Fatal(err)
		}
		for crows.Next() {
			var c string
			crows.Scan(&c)
			cols = append(cols, `quote("`+strings.ReplaceAll(c, `"`, `""`)+`")`)
		}
		crows.Close()
		q := `SELECT ` + strings.Join(cols, ` || ',' || `) + ` FROM "` + strings.ReplaceAll(tb, `"`, `""`) + `"`
		if tb == "sqlite_sequence" && len(only) > 0 {
			q += ` WHERE name IN ('` + strings.Join(tables, `', '`) + `')`
		}
		r, err := db.QueryContext(ctx, q)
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

// Same fails the test, table by table, unless the dumps are equal.
func Same(t *testing.T, what string, got, want map[string][]string) {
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
