package stack

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

// The journal (ADR-0066) through the whole of Layer 1. A stand-in for
// Layer 3 keeps files, each naming the block that holds its data; the
// node is lost at every step of a batch, and a new one imports the pool:
// every file it gets back reads, and it gets back every change in a batch
// that reached an account.

// l3 stands in for Layer 3's namespace: files naming their blocks.
type l3 struct {
	t     *testing.T
	path  string
	db    *sqlitedb.DB
	watch *sqlitedb.Watch
}

func newL3(t *testing.T, dir string) *l3 {
	t.Helper()
	path := filepath.Join(dir, "namespace.db")
	w := sqlitedb.Watched(path)
	t.Cleanup(func() { sqlitedb.Unwatch(path) })
	db, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE files (name TEXT PRIMARY KEY, block BLOB NOT NULL, size INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	return &l3{t: t, path: path, db: db, watch: w}
}

// save stores data as a block, then names it in a file: blocks first, as
// Layer 3 does.
func (l *l3) save(s *Stack, name string, seed uint64, size int) {
	l.t.Helper()
	id, data := blockstoretest.NewBlock(seed, size)
	if err := s.Put(ctx, id, data); err != nil {
		l.t.Fatal(err)
	}
	if _, err := l.db.ExecContext(ctx, `INSERT OR REPLACE INTO files VALUES (?, ?, ?)`, name, id[:], size); err != nil {
		l.t.Fatal(err)
	}
}

func (l *l3) remove(name string) {
	l.t.Helper()
	if _, err := l.db.ExecContext(ctx, `DELETE FROM files WHERE name = ?`, name); err != nil {
		l.t.Fatal(err)
	}
}

type file struct {
	block blockstore.BlockID
	size  int
}

func readFiles(t *testing.T, db *sqlitedb.DB) map[string]file {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT name, block, size FROM files`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]file{}
	for rows.Next() {
		var name string
		var id []byte
		var f file
		if err := rows.Scan(&name, &id, &f.size); err != nil {
			t.Fatal(err)
		}
		copy(f.block[:], id)
		out[name] = f
	}
	return out
}

func (l *l3) files() map[string]file { return readFiles(l.t, l.db) }

// attach copies the namespace for a snapshot.
func (l *l3) attach(context.Context) (map[string]string, func(), error) {
	p := filepath.Join(l.t.TempDir(), "namespace.db")
	if err := l.db.SnapshotTo(ctx, p); err != nil {
		return nil, nil, err
	}
	return map[string]string{"metadata": p}, nil, nil
}

func seal(_ context.Context, b []byte) ([]byte, error) { return append([]byte("sealed:"), b...), nil }

func unseal(_ context.Context, b []byte) ([]byte, error) {
	rest, ok := bytes.CutPrefix(b, []byte("sealed:"))
	if !ok {
		return nil, errors.New("not sealed here")
	}
	return rest, nil
}

// journalled starts a journal over e and l by hand -- the test runs its
// cycles and uploads -- with records on two accounts, and takes its first
// snapshot.
func journalled(t *testing.T, e *env, l *l3) *journal {
	t.Helper()
	j, err := e.stack.startJournal(ctx, JournalOptions{
		Sources:  []JournalSource{{Part: "metadata", Watch: l.watch}},
		Seal:     seal,
		Profiles: func(context.Context) ([]string, error) { return []string{"standard"}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.stop)
	select {
	case <-e.stack.snapWanted: // the epoch's ask, answered here
	default:
		t.Fatal("a new journal did not ask for a snapshot")
	}
	if st := e.stack.JournalStatus(); st.Active || st.Since.IsZero() {
		t.Fatalf("before the first snapshot: %+v", st)
	}
	snapshotNow(t, e, l)
	if st := e.stack.JournalStatus(); !st.Active || st.Copies != 2 || !st.Since.IsZero() {
		t.Fatalf("after the first snapshot: %+v", st)
	}
	return j
}

func snapshotNow(t *testing.T, e *env, l *l3) {
	t.Helper()
	if _, err := e.stack.SnapshotWith(ctx, l.attach); err != nil {
		t.Fatal(err)
	}
}

func cycleNow(t *testing.T, j *journal) {
	t.Helper()
	if err := j.cycle(ctx); err != nil {
		t.Fatal(err)
	}
}

func uploadNow(t *testing.T, j *journal) {
	t.Helper()
	for {
		sent, err := j.uploadHead(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !sent {
			return
		}
	}
}

// lose stops the node and deletes everything it had locally: placements,
// cache, namespace.
func lose(t *testing.T, e *env, l *l3) {
	t.Helper()
	e.stop()
	l.db.Close()
	os.RemoveAll(e.dir)
}

// importAgain imports the pool on a new node and brings back its
// namespace, with the journal's changes applied.
func importAgain(t *testing.T, e *env) (*Stack, ImportReport, map[string]file) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Backends:    e.cfg.Backends,
		PlacementDB: filepath.Join(dir, "placements.db"),
		Cache:       &cache.Options{Dir: filepath.Join(dir, "cache"), MaxBytes: 16 << 20},
		OpenRecords: unseal,
	}
	s, rep, err := Import(ctx, cfg, e.backends(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ns := filepath.Join(dir, "namespace.db")
	if err := s.RestoreAttachment(ctx, "metadata", ns); err != nil {
		t.Fatal(err)
	}
	if err := rep.ApplyJournal(ctx, "metadata", ns); err != nil {
		t.Fatal(err)
	}
	db, err := sqlitedb.Open(ns)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return s, rep, readFiles(t, db)
}

// readable checks that every file's block reads back whole.
func readable(t *testing.T, s *Stack, files map[string]file) {
	t.Helper()
	for name, f := range files {
		got, err := s.Get(ctx, f.block, 0, -1)
		if err != nil || len(got) != f.size || blockstore.Sum(got) != f.block {
			t.Errorf("file %s after import: %d bytes, %v", name, len(got), err)
		}
	}
}

func sameFiles(t *testing.T, got, want map[string]file) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("files after import: %d, want %d", len(got), len(want))
		for name, f := range want {
			if g, ok := got[name]; !ok || g != f {
				t.Errorf("  %s: got %v (present %v), want %v", name, g, ok, f)
			}
		}
		for name := range got {
			if _, ok := want[name]; !ok {
				t.Errorf("  %s: should not be there", name)
			}
		}
	}
}

// TestJournalKeepsChangesPastTheSnapshot: files saved after the last
// snapshot -- small ones in packs, whose pieces only the placements know,
// and big ones -- an overwrite and a delete, all come back on a new node.
func TestJournalKeepsChangesPastTheSnapshot(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	l.save(e.stack, "before", 1, 5000)
	j := journalled(t, e, l)
	for i := range 30 {
		l.save(e.stack, fmt.Sprint("small", i), uint64(100+i), 2000)
	}
	for i := range 3 {
		l.save(e.stack, fmt.Sprint("big", i), uint64(200+i), 150_000)
	}
	cycleNow(t, j)
	uploadNow(t, j)
	l.save(e.stack, "small3", 300, 2500)
	l.remove("small4")
	l.remove("before")
	cycleNow(t, j)
	uploadNow(t, j)
	if st := e.stack.JournalStatus(); st.Waiting != 0 || !st.Since.IsZero() || st.LastSaved.IsZero() {
		t.Fatalf("with every change uploaded: %+v", st)
	}
	want := l.files()
	lose(t, e, l)

	s, rep, got := importAgain(t, e)
	if rep.Journal == nil || rep.Journal.Batches != 2 || rep.Journal.Stopped != "" || len(rep.Journal.Failed) != 0 {
		t.Fatalf("journal on import: %+v", rep.Journal)
	}
	if rep.Recovered.Rebuilt != 0 {
		t.Errorf("import rebuilt %d placements by scanning: the journal had them all", rep.Recovered.Rebuilt)
	}
	sameFiles(t, got, want)
	readable(t, s, got)
}

var errStopped = errors.New("the node stopped here")

// TestJournalLosesTheNodeAtEachStep: whichever step of a batch the node
// is lost at, the new node gets back exactly the changes of the batches
// that reached an account, and every file it gets back reads.
func TestJournalLosesTheNodeAtEachStep(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stopAt string // the cycle's step the node is lost after
		oneAcc bool   // the batch reaches one account of its two
		second bool   // the second batch's changes come back
	}{
		{name: "lost after the records were read", stopAt: "records cut"},
		{name: "lost after the blocks went up", stopAt: "blocks uploaded"},
		{name: "lost after the placements were read", stopAt: "placements cut"},
		{name: "lost before the batch went up", stopAt: "batch queued"},
		{name: "lost with the batch on one account", oneAcc: true, second: true},
		{name: "lost after the batch went up", second: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, 4, packingCache())
			l := newL3(t, t.TempDir())
			j := journalled(t, e, l)
			for i := range 10 {
				l.save(e.stack, fmt.Sprint("first", i), uint64(i), []int{1500, 90_000}[i%2])
			}
			cycleNow(t, j)
			uploadNow(t, j)
			first := l.files()

			for i := range 10 {
				l.save(e.stack, fmt.Sprint("second", i), uint64(100+i), []int{1500, 90_000}[i%2])
			}
			l.save(e.stack, "first0", 500, 3000)
			l.remove("first1")
			second := l.files()
			journalStep = func(step string) error {
				if step == tc.stopAt {
					return errStopped
				}
				return nil
			}
			defer func() { journalStep = nil }()
			if err := j.cycle(ctx); tc.stopAt != "" && !errors.Is(err, errStopped) || tc.stopAt == "" && err != nil {
				t.Fatalf("cycle: %v", err)
			}
			journalStep = nil
			switch {
			case tc.oneAcc:
				for _, p := range e.providers[1:] {
					p.FailNext(memory.OpPut, 1, fmt.Errorf("%w: gone", backend.ErrUnavailable))
				}
				if _, err := j.uploadHead(ctx); err == nil {
					t.Fatal("the batch reached two accounts")
				}
			case tc.stopAt == "":
				uploadNow(t, j)
			}
			lose(t, e, l)

			s, rep, got := importAgain(t, e)
			want, batches := first, 1
			if tc.second {
				want, batches = second, 2
			}
			if rep.Journal == nil || rep.Journal.Batches != batches || rep.Journal.Stopped != "" {
				t.Fatalf("journal on import: %+v; want %d batches", rep.Journal, batches)
			}
			sameFiles(t, got, want)
			readable(t, s, got)
		})
	}
}

// TestJournalAcrossSnapshots: a snapshot taken while the journal runs
// names the batches after it; those before it are deleted from the
// accounts, and import applies only the later ones.
func TestJournalAcrossSnapshots(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	j := journalled(t, e, l)
	l.save(e.stack, "a", 1, 2000)
	cycleNow(t, j)
	uploadNow(t, j)
	l.save(e.stack, "b", 2, 2000)
	cycleNow(t, j)
	uploadNow(t, j)
	// Changed while the snapshot copies: in the copy or in a batch after.
	l.save(e.stack, "c", 3, 2000)
	snapshotNow(t, e, l)
	if n := journalObjects(e); n != 0 {
		t.Errorf("%d batches before the snapshot left on the accounts", n)
	}
	l.save(e.stack, "d", 4, 90_000)
	l.remove("a")
	cycleNow(t, j)
	uploadNow(t, j)
	if n := journalObjects(e); n != 2 {
		t.Errorf("%d copies of the batch after the snapshot, want 2", n)
	}
	want := l.files()
	lose(t, e, l)

	s, rep, got := importAgain(t, e)
	if rep.Journal == nil || rep.Journal.Batches != 1 || rep.Journal.Stopped != "" {
		t.Fatalf("journal on import: %+v", rep.Journal)
	}
	sameFiles(t, got, want)
	readable(t, s, got)
}

// journalObjects counts the journal's objects on every account.
func journalObjects(e *env) int {
	n := 0
	for _, p := range e.providers {
		for _, id := range p.Objects() {
			if strings.Contains(string(id), "/j/") {
				n++
			}
		}
	}
	return n
}

// TestJournalWaitsForItsSnapshot: a journal started again -- the node
// restarted -- begins a new epoch, whose batches go up only after a
// snapshot of it. Until then the last epoch's batches stand: a node lost
// meanwhile comes back as that journal left it.
func TestJournalWaitsForItsSnapshot(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	j := journalled(t, e, l)
	l.save(e.stack, "a", 1, 2000)
	cycleNow(t, j)
	uploadNow(t, j)
	want := l.files()

	j.stop()
	j2, err := e.stack.startJournal(ctx, JournalOptions{Sources: []JournalSource{{Part: "metadata", Watch: l.watch}}, Seal: seal})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j2.stop)
	select {
	case <-e.stack.snapWanted:
	default:
		t.Error("a new epoch did not ask for a snapshot")
	}
	l.save(e.stack, "b", 2, 2000)
	cycleNow(t, j2)
	if st := e.stack.JournalStatus(); st.Active || st.Waiting != 0 || st.Since.IsZero() {
		t.Fatalf("before the new epoch's snapshot: %+v", st)
	}
	// A snapshot that fails changes nothing: the changes still wait.
	for _, p := range e.providers {
		p.SetOffline(true)
	}
	if _, err := e.stack.SnapshotWith(ctx, l.attach); err == nil {
		t.Fatal("a snapshot with every account offline")
	}
	for _, p := range e.providers {
		p.SetOffline(false)
	}
	if st := e.stack.JournalStatus(); st.Active || st.Since.IsZero() {
		t.Fatalf("after a snapshot that failed: %+v", st)
	}
	lose(t, e, l)

	s, rep, got := importAgain(t, e)
	if rep.Journal == nil || rep.Journal.Batches != 1 {
		t.Fatalf("journal on import: %+v", rep.Journal)
	}
	sameFiles(t, got, want)
	readable(t, s, got)
}

// TestJournalStartsAgainAfterAnotherWriter: a change the journal cannot
// see -- another process wrote the database -- begins a new epoch, which
// asks for a snapshot; the batches carry on after it.
func TestJournalStartsAgainAfterAnotherWriter(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	j := journalled(t, e, l)

	other, err := sql.Open("sqlite", "file:"+l.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, `DELETE FROM files`); err != nil {
		t.Fatal(err)
	}
	other.Close()
	l.save(e.stack, "a", 1, 2000)
	if err := j.cycle(ctx); !errors.Is(err, sqlitedb.ErrBroken) {
		t.Fatalf("cycle after another writer: %v", err)
	}
	if st := e.stack.JournalStatus(); st.Active {
		t.Fatal("still active after another writer")
	}
	select {
	case <-e.stack.snapWanted:
	default:
		t.Fatal("no snapshot asked for")
	}
	snapshotNow(t, e, l)
	l.save(e.stack, "b", 2, 2000)
	cycleNow(t, j)
	uploadNow(t, j)
	want := l.files()
	lose(t, e, l)

	s, rep, got := importAgain(t, e)
	if rep.Journal == nil || rep.Journal.Batches != 1 {
		t.Fatalf("journal on import: %+v", rep.Journal)
	}
	sameFiles(t, got, want)
	readable(t, s, got)
}

// TestImportWithoutTheJournal: a node that cannot open the batches -- or
// an older build -- imports the snapshot alone.
func TestImportWithoutTheJournal(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	l.save(e.stack, "a", 1, 2000)
	j := journalled(t, e, l)
	want := l.files()
	l.save(e.stack, "b", 2, 2000)
	cycleNow(t, j)
	uploadNow(t, j)
	lose(t, e, l)

	dir := t.TempDir()
	cfg := Config{Backends: e.cfg.Backends, PlacementDB: filepath.Join(dir, "placements.db")}
	s, rep, err := Import(ctx, cfg, e.backends(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.Journal != nil || len(rep.Attachments) != 1 || rep.Attachments[0] != "metadata" {
		t.Fatalf("import without OpenRecords: journal %+v, attachments %v", rep.Journal, rep.Attachments)
	}
	ns := filepath.Join(dir, "namespace.db")
	if err := s.RestoreAttachment(ctx, "metadata", ns); err != nil {
		t.Fatal(err)
	}
	db, err := sqlitedb.Open(ns)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sameFiles(t, readFiles(t, db), want)
}
