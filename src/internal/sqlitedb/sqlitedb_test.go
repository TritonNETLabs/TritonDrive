package sqlitedb

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

func TestMigrateAppliesInOrderAndIsIdempotent(t *testing.T) {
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
	if _, err := db.ExecContext(ctx, `INSERT INTO a (x, y) VALUES (1, 2)`); err != nil {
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
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 3 {
		t.Fatalf("user_version = %d, want 3", v)
	}
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
}

func TestMigrateRejectsNewerSchema(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db, []string{`CREATE TABLE a (x INTEGER)`}); err == nil {
		t.Fatal("Migrate accepted a schema newer than it knows")
	}
}

func newDB(t *testing.T, opts ...Options) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "t.db"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Migrate(ctx, db, []string{`CREATE TABLE kv (k TEXT PRIMARY KEY, v INTEGER NOT NULL)`}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestReadsRunDuringAWrite(t *testing.T) {
	db := newDB(t, Options{Readers: 4})
	db.ExecContext(ctx, `INSERT INTO kv VALUES ('a', 1)`)

	// Hold a write transaction open with an uncommitted change...
	inWrite, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- db.Write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE kv SET v = 2 WHERE k = 'a'`); err != nil {
				return err
			}
			close(inWrite)
			<-release
			return nil
		})
	}()
	<-inWrite

	// ...while several readers read at once, all seeing the committed value.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var v int
			if err := db.QueryRowContext(rctx, `SELECT v FROM kv WHERE k = 'a'`).Scan(&v); err != nil {
				errs <- err
			} else if v != 1 {
				errs <- errTest("a reader saw an uncommitted write")
			}
		}()
	}
	wg.Wait()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	// After the commit, a new read sees it at once.
	var v int
	if err := db.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'a'`).Scan(&v); err != nil || v != 2 {
		t.Fatalf("after commit: %d, %v", v, err)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }

func TestReadersCannotWrite(t *testing.T) {
	db := newDB(t)
	if _, err := db.Reader().ExecContext(ctx, `INSERT INTO kv VALUES ('x', 1)`); err == nil {
		t.Fatal("a reader wrote")
	}
	err := db.Read(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO kv VALUES ('x', 1)`)
		return err
	})
	if err == nil {
		t.Fatal("a read transaction wrote")
	}
}

func TestReadTransactionIsASnapshot(t *testing.T) {
	db := newDB(t)
	db.ExecContext(ctx, `INSERT INTO kv VALUES ('a', 1)`)
	err := db.Read(ctx, func(tx *sql.Tx) error {
		var before, after int
		if err := tx.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'a'`).Scan(&before); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `UPDATE kv SET v = 9 WHERE k = 'a'`); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'a'`).Scan(&after); err != nil {
			return err
		}
		if before != 1 || after != 1 {
			return errTest("the snapshot moved during the read transaction")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWriteRollsBackOnError(t *testing.T) {
	db := newDB(t)
	err := db.Write(ctx, func(tx *sql.Tx) error {
		tx.ExecContext(ctx, `INSERT INTO kv VALUES ('gone', 1)`)
		return errTest("no")
	})
	if err == nil {
		t.Fatal("Write hid the error")
	}
	var n int
	db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kv`).Scan(&n)
	if n != 0 {
		t.Fatal("a failed write was committed")
	}
}

func TestParallelWritersSerialise(t *testing.T) {
	db := newDB(t)
	db.ExecContext(ctx, `INSERT INTO kv VALUES ('n', 0)`)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				err := db.Write(ctx, func(tx *sql.Tx) error {
					var v int
					if err := tx.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'n'`).Scan(&v); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `UPDATE kv SET v = ? WHERE k = 'n'`, v+1)
					return err
				})
				if err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	var v int
	db.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'n'`).Scan(&v)
	if v != 200 {
		t.Fatalf("counter = %d, want 200: a write was lost", v)
	}
}

func TestPreparedStatements(t *testing.T) {
	db := newDB(t, Options{Readers: 2})
	const get = `SELECT v FROM kv WHERE k = ?`
	db.ExecContext(ctx, `INSERT INTO kv VALUES ('a', 1)`)
	db.ExecContext(ctx, `INSERT INTO kv VALUES ('b', 2)`)
	for i := range 3 { // prepared on first use, reused after
		var v int
		if err := db.QueryRowContext(ctx, get, "b").Scan(&v); err != nil || v != 2 {
			t.Fatalf("query %d = %d, %v", i, v, err)
		}
	}
	if db.rs.m[get] == nil || db.ws.m[`INSERT INTO kv VALUES ('a', 1)`] == nil {
		t.Fatal("statements were not cached")
	}
	// Several statements in one string run unprepared.
	if _, err := db.ExecContext(ctx, `UPDATE kv SET v = 5 WHERE k = 'a'; UPDATE kv SET v = 6 WHERE k = 'b'`); err != nil {
		t.Fatal(err)
	}
	// A bad query reports its error through the unprepared path.
	if _, err := db.QueryContext(ctx, `SELECT nope FROM kv`); err == nil {
		t.Fatal("a bad query succeeded")
	}

	// In a transaction only statements prepared ahead are used, and asking
	// for others never waits for a connection: every reader is held here.
	const keys = `SELECT k FROM kv ORDER BY k`
	if err := db.Prepare(ctx, true, keys); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	hold := make(chan struct{})
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := db.Read(ctx, func(tx *sql.Tx) error {
				<-hold
				if st := db.Stmt(ctx, tx, true, `SELECT k FROM kv WHERE v > ?`); st != nil {
					return errTest("Stmt prepared a statement inside a transaction")
				}
				st := db.Stmt(ctx, tx, true, keys)
				if st == nil {
					return errTest("a statement prepared ahead was not found")
				}
				rows, err := st.QueryContext(ctx)
				if err != nil {
					return err
				}
				defer rows.Close()
				n := 0
				for rows.Next() {
					n++
				}
				if n != 2 {
					return errTest("wrong rows")
				}
				return rows.Err()
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	done := make(chan struct{})
	go func() { close(hold); wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("transactions waiting on statements deadlocked")
	}
	if err := db.Prepare(ctx, true, `SELECT nope FROM kv`); err == nil {
		t.Fatal("prepared a bad query")
	}
	db.Close()
	if _, err := db.QueryContext(ctx, get, "a"); err == nil {
		t.Fatal("a cached statement ran after Close")
	}
}

// Preparing a statement waits for a free connection. A transaction holding
// the last one must still get the statements prepared ahead meanwhile, or
// neither ever goes on: the block store's maintenance stopped this way on a
// machine with four readers.
func TestPreparingNeverHoldsUpATransaction(t *testing.T) {
	db := newDB(t, Options{Readers: 1})
	db.ExecContext(ctx, `INSERT INTO kv VALUES ('a', 1)`)
	const keys = `SELECT k FROM kv ORDER BY k`
	if err := db.Prepare(ctx, true, keys); err != nil {
		t.Fatal(err)
	}
	waits := db.r.Stats().WaitCount
	read := make(chan error, 1)
	err := db.Read(ctx, func(tx *sql.Tx) error {
		// The only reader is held here, so a query not prepared yet waits.
		go func() {
			var v int
			read <- db.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = ?`, "a").Scan(&v)
		}()
		for start := time.Now(); db.r.Stats().WaitCount == waits; time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				return errTest("the query did not wait for the reader")
			}
		}
		got := make(chan *sql.Stmt, 1)
		go func() { got <- db.Stmt(ctx, tx, true, keys) }()
		select {
		case st := <-got:
			if st == nil {
				return errTest("a statement prepared ahead was not found")
			}
			return nil
		case <-time.After(10 * time.Second):
			return errTest("the transaction waited for a statement being prepared")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-read; err != nil {
		t.Fatalf("the query that waited: %v", err)
	}
}

func TestSnapshotAndOptions(t *testing.T) {
	db := newDB(t, Options{Sync: "NORMAL"})
	db.ExecContext(ctx, `INSERT INTO kv VALUES ('a', 1)`)
	var sync int
	db.Writer().QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&sync)
	if sync != 1 {
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", sync)
	}
	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := db.SnapshotTo(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := db.SnapshotTo(ctx, snap); err == nil {
		t.Fatal("snapshot over an existing file")
	}
	copyDB, err := Open(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	var v int
	if err := copyDB.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'a'`).Scan(&v); err != nil || v != 1 {
		t.Fatalf("snapshot = %d, %v", v, err)
	}
	if _, err := Open(filepath.Join(t.TempDir(), "x.db"), Options{Sync: "OFF"}); err == nil {
		t.Fatal("accepted sync OFF")
	}
}
