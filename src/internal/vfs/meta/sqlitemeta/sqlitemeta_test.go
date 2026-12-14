package sqlitemeta_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb/watchtest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta/metatest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta/sqlitemeta"
)

var ctx = context.Background()

func TestConformance(t *testing.T) {
	metatest.Run(t, func(t *testing.T, opts meta.Options) meta.Store {
		s, err := sqlitemeta.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), opts)
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

// TestConformanceWatched runs the suite with every change watched and cut
// all the while, as a pool's journal does (ADR-0066): the changes must
// rebuild the namespace row for row.
func TestConformanceWatched(t *testing.T) {
	metatest.Run(t, func(t *testing.T, opts meta.Options) meta.Store {
		path := filepath.Join(t.TempDir(), "meta.db")
		start := watchtest.Check(t, path)
		s, err := sqlitemeta.Open(ctx, path, opts)
		if err != nil {
			t.Fatal(err)
		}
		start()
		return s
	})
}

func TestOpen(t *testing.T) {
	opts := meta.Options{BlocksOf: metatest.Decode}
	if _, err := sqlitemeta.Open(ctx, filepath.Join(t.TempDir(), "x.db"), meta.Options{}); err == nil {
		t.Fatal("opened without a decoder")
	}
	if _, err := sqlitemeta.Open(ctx, filepath.Join(t.TempDir(), "missing", "dir", "x.db"), opts); err == nil {
		t.Fatal("opened in a missing directory")
	}
	path := filepath.Join(t.TempDir(), "meta.db")
	s, err := sqlitemeta.Open(ctx, path, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVolume(ctx, "a", "p", 0, ""); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = sqlitemeta.Open(ctx, path, opts) // reopen: migrations already applied
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if vs, _ := s.Volumes(ctx); len(vs) != 1 {
		t.Fatalf("reopened volumes = %v", vs)
	}
}

// TestInodeIDsSurviveMigration opens a namespace made with the first schema,
// whose inode ids SQLite could reuse: the tree stays as it was, and after
// the upgrade a deleted newest inode's id is not handed out again, even
// across a reopen.
func TestInodeIDsSurviveMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	schemaOne(t, path)
	opts := meta.Options{BlocksOf: metatest.Decode}
	s, err := sqlitemeta.Open(ctx, path, opts)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.Lookup(ctx, 2, "a.txt"); err != nil || n.ID != 7 || n.Mode != 0o644 {
		t.Fatalf("after migration a.txt = %+v, %v", n, err)
	}
	n, err := s.Create(ctx, v.ID, v.Root, "new", meta.File, 0o644)
	if err != nil || n.ID != 8 {
		t.Fatalf("first new inode = %+v, %v", n, err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{n.ID}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = sqlitemeta.Open(ctx, path, opts); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := s.Create(ctx, v.ID, v.Root, "newer", meta.File, 0o644); err != nil || n.ID != 9 {
		t.Fatalf("after deleting inode 8 and reopening, the next inode = %+v, %v", n, err)
	}
}

// TestSnapshotsOfAnUpgradedNamespace upgrades a namespace from before
// snapshots: its volumes get the default schedule, and a snapshot keeps the
// entries that were there before the upgrade.
func TestSnapshotsOfAnUpgradedNamespace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	schemaOne(t, path)
	s, err := sqlitemeta.Open(ctx, path, meta.Options{BlocksOf: metatest.Decode})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.Volume(ctx, "v")
	if err != nil || v.Policy != meta.DefaultPolicy {
		t.Fatalf("upgraded volume = %+v, %v", v, err)
	}
	sn, err := s.TakeSnapshot(ctx, v.ID, "", false, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{2}}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.LookupAt(ctx, sn.View(), 2, "a.txt"); err != nil || n.ID != 7 {
		t.Fatalf("a.txt in the snapshot = %+v, %v", n, err)
	}
	if _, err := s.Lookup(ctx, 1, "docs"); err == nil {
		t.Fatal("delete did not happen")
	}
}

// TestLinksAndAttributesInAnUpgradedNamespace upgrades a namespace from
// before links and extended attributes: old records have neither, gain
// attributes, and a snapshot taken before keeps them without.
func TestLinksAndAttributesInAnUpgradedNamespace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	schemaOne(t, path)
	s, err := sqlitemeta.Open(ctx, path, meta.Options{BlocksOf: metatest.Decode})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.Get(ctx, 7); err != nil || n.Target != "" || n.Xattrs != nil {
		t.Fatalf("upgraded a.txt = %+v, %v", n, err)
	}
	sn, err := s.TakeSnapshot(ctx, v.ID, "", false, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetXattr(ctx, 7, "user.k", []byte("v"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	if n, err := s.GetAt(ctx, sn.View(), 7); err != nil || n.Xattrs != nil {
		t.Fatalf("a.txt in the snapshot = %+v, %v", n, err)
	}
	if n, err := s.Get(ctx, 7); err != nil || string(n.Xattrs["user.k"]) != "v" {
		t.Fatalf("a.txt now = %+v, %v", n, err)
	}
	if l, err := s.Symlink(ctx, v.ID, 2, "link", "a.txt"); err != nil || l.ID != 8 {
		t.Fatalf("link = %+v, %v", l, err)
	}
}

// schemaOne writes a namespace with the first schema at path: volume v with
// /docs/a.txt (inode 7).
func schemaOne(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE volumes (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, profile TEXT NOT NULL,
			quota INTEGER NOT NULL, used INTEGER NOT NULL DEFAULT 0, root INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL);
		CREATE TABLE inodes (id INTEGER PRIMARY KEY, volume INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
			parent INTEGER NOT NULL, name TEXT NOT NULL, kind INTEGER NOT NULL, mode INTEGER NOT NULL,
			size INTEGER NOT NULL DEFAULT 0, mtime INTEGER NOT NULL, ctime INTEGER NOT NULL, content BLOB);
		CREATE UNIQUE INDEX inodes_by_name ON inodes (parent, name) WHERE parent <> 0;
		CREATE INDEX inodes_by_volume ON inodes (volume);
		CREATE TABLE blocks   (id BLOB PRIMARY KEY, refs    INTEGER NOT NULL) WITHOUT ROWID;
		CREATE TABLE pins     (id BLOB PRIMARY KEY, expires INTEGER NOT NULL) WITHOUT ROWID;
		CREATE TABLE released (id BLOB PRIMARY KEY, at      INTEGER NOT NULL) WITHOUT ROWID;
		INSERT INTO volumes VALUES (1, 'v', 'mirror', 0, 0, 1, 1);
		INSERT INTO inodes (id, volume, parent, name, kind, mode, mtime, ctime) VALUES
			(1, 1, 0, '', 1, 493, 1, 1), (2, 1, 1, 'docs', 1, 493, 1, 1), (7, 1, 2, 'a.txt', 2, 420, 1, 1);
		PRAGMA user_version = 1;`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
}

// TestDriver checks the registered driver: opening by name, and the file
// lifecycle the server uses to create, import and set aside namespaces.
func TestDriver(t *testing.T) {
	if _, err := meta.Open(ctx, "nosuch", "x", meta.Options{BlocksOf: metatest.Decode}); err == nil {
		t.Fatal("opened an unknown driver")
	}
	d, err := meta.DriverNamed("")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "metadata.db")
	if ok, err := d.Exists(ctx, path); err != nil || ok {
		t.Fatalf("Exists before = %v, %v", ok, err)
	}
	s, err := meta.Open(ctx, "sqlite", path, meta.Options{BlocksOf: metatest.Decode})
	if err != nil {
		t.Fatal(err)
	}
	s.CreateVolume(ctx, "v", "p", 0, "")
	snap := filepath.Join(dir, "snap.db")
	if err := s.SnapshotTo(ctx, snap); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if ok, _ := d.Exists(ctx, path); !ok {
		t.Fatal("Exists after create = false")
	}
	if err := d.Install(ctx, path, snap); err == nil {
		t.Fatal("installed over an existing namespace")
	}
	if err := d.Retire(ctx, path, "old-1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.Exists(ctx, path); ok {
		t.Fatal("retired namespace still there")
	}
	if _, err := os.Stat(path + ".old-1"); err != nil {
		t.Fatalf("retired copy missing: %v", err)
	}
	if err := d.Retire(ctx, path, "old-2"); err != nil {
		t.Fatalf("retiring nothing: %v", err)
	}
	if err := d.Install(ctx, path, snap); err != nil {
		t.Fatal(err)
	}
	s, err = meta.Open(ctx, "sqlite", path, meta.Options{BlocksOf: metatest.Decode})
	if err != nil {
		t.Fatal(err)
	}
	if vs, _ := s.Volumes(ctx); len(vs) != 1 || vs[0].Name != "v" {
		t.Fatalf("installed snapshot volumes = %+v", vs)
	}
	s.Close()
	if err := d.Remove(ctx, path); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.Exists(ctx, path); ok {
		t.Fatal("removed namespace still there")
	}
}
