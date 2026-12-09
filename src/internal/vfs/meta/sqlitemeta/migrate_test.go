package sqlitemeta

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// noBlocks decodes content as no blocks: the fixture has none.
func noBlocks([]byte) ([]blockstore.BlockID, error) { return nil, nil }

// TestNamesFromSchemaFour upgrades a namespace from before names had a table
// of their own (schema 4) that has a snapshot, history records -- a file
// renamed and another deleted since -- and a deleted newest inode. After
// the upgrade the live tree and the snapshot read as before, inodes have no
// names of their own, and no deleted inode's id comes back.
func TestNamesFromSchemaFour(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.Migrate(ctx, db, migrations[:4]); err != nil {
		t.Fatal(err)
	}
	// Volume v in generation 2, generation 1 frozen by a snapshot:
	//   live: / (1), /docs (2), /docs/a.txt (3, renamed from /old-a in 2),
	//         /docs/b.txt (4, unchanged since 1)
	//   history: /old-a (3, born 1, died 2), /gone.txt (5, deleted in 2)
	//   inode 6 was made and deleted in generation 2.
	_, err = db.ExecContext(ctx, `
		INSERT INTO volumes (id, name, profile, quota, used, root, created, gen) VALUES (1, 'v', 'single', 0, 0, 1, 1, 2);
		INSERT INTO inodes (id, volume, parent, name, kind, mode, size, mtime, ctime, born) VALUES
			(1, 1, 0, '', 1, 493, 0, 1, 1, 1),
			(2, 1, 1, 'docs', 1, 493, 0, 1, 1, 1),
			(3, 1, 2, 'a.txt', 2, 420, 0, 1, 2, 2),
			(4, 1, 2, 'b.txt', 2, 420, 0, 1, 1, 1);
		INSERT INTO inodes (id, volume, parent, name, kind, mode, mtime, ctime, born) VALUES (6, 1, 1, 'tmp', 2, 420, 1, 1, 2);
		DELETE FROM inodes WHERE id = 6;
		INSERT INTO snapshots (id, volume, gen, name, auto, created, locked_until) VALUES (1, 1, 1, '', 0, 1, 0);
		INSERT INTO history (id, volume, parent, name, kind, mode, size, mtime, ctime, born, died) VALUES
			(3, 1, 1, 'old-a', 2, 420, 0, 1, 1, 1, 2),
			(5, 1, 1, 'gone.txt', 2, 420, 0, 1, 1, 1, 2);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path, meta.Options{BlocksOf: noBlocks})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, table := range []string{"inodes", "history"} {
		var cols int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name IN ('parent', 'name')`, table).Scan(&cols); err != nil || cols != 0 {
			t.Fatalf("%s still has names: %d, %v", table, cols, err)
		}
	}
	names := func(ns []meta.Inode) []string {
		var out []string
		for _, n := range ns {
			out = append(out, n.Name)
		}
		return out
	}

	// Live.
	if n, err := s.Lookup(ctx, 2, "a.txt"); err != nil || n.ID != 3 || n.Links != 1 {
		t.Fatalf("a.txt = %+v, %v", n, err)
	}
	if _, err := s.Lookup(ctx, 1, "old-a"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the old name is live: %v", err)
	}
	if kids, _ := s.Children(ctx, 1); !slices.Equal(names(kids), []string{"docs"}) {
		t.Fatalf("live root = %v", names(kids))
	}
	if n, err := s.Get(ctx, 1); err != nil || n.Links != 0 {
		t.Fatalf("the root = %+v, %v", n, err)
	}
	if n, err := s.Get(ctx, 4); err != nil || n.Parent != 2 || n.Name != "b.txt" || n.Links != 1 {
		t.Fatalf("b.txt = %+v, %v", n, err)
	}

	// The snapshot, as it was.
	at := meta.View{Volume: 1, Gen: 1}
	if kids, err := s.ChildrenAt(ctx, at, 1); err != nil || !slices.Equal(names(kids), []string{"docs", "gone.txt", "old-a"}) {
		t.Fatalf("snapshot root = %v, %v", names(kids), err)
	}
	if kids, err := s.ChildrenAt(ctx, at, 2); err != nil || !slices.Equal(names(kids), []string{"b.txt"}) {
		t.Fatalf("snapshot docs = %v, %v", names(kids), err)
	}
	if n, err := s.LookupAt(ctx, at, 1, "old-a"); err != nil || n.ID != 3 {
		t.Fatalf("old-a in the snapshot = %+v, %v", n, err)
	}
	if n, err := s.GetAt(ctx, at, 5); err != nil || n.Name != "gone.txt" || n.Links != 1 {
		t.Fatalf("gone.txt in the snapshot = %+v, %v", n, err)
	}

	// Ids go on from the deleted newest one, and the tree works on.
	v, err := s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.Create(ctx, v.ID, 2, "new", meta.File, 0o644)
	if err != nil || n.ID != 7 {
		t.Fatalf("first new inode = %+v, %v", n, err)
	}
	if _, err := s.Link(ctx, v.ID, 4, 1, "b-again"); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{2}}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lookup(ctx, 1, "b-again"); err != nil || got.ID != 4 || got.Links != 1 {
		t.Fatalf("b.txt's other name after docs went = %+v, %v", got, err)
	}
	if kids, err := s.ChildrenAt(ctx, at, 2); err != nil || !slices.Equal(names(kids), []string{"b.txt"}) {
		t.Fatalf("snapshot docs after the delete = %v, %v", names(kids), err)
	}
}

// TestDeletedSnapshotsLeaveNoNames: deleting the last snapshot that saw a
// name removes the name from the history too.
func TestDeletedSnapshotsLeaveNoNames(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "meta.db"), meta.Options{BlocksOf: noBlocks})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, _ := s.CreateVolume(ctx, "v", "p", 0, "")
	f, _ := s.Create(ctx, v.ID, v.Root, "f", meta.File, 0o644)
	s.Link(ctx, v.ID, f.ID, v.Root, "g")
	sn, err := s.TakeSnapshot(ctx, v.ID, "", false, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: v.Root, Name: "f"}, {Parent: v.Root, Name: "g"}}}); err != nil {
		t.Fatal(err)
	}
	count := func() (n int) {
		s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM names_history`).Scan(&n)
		return n
	}
	if count() != 2 {
		t.Fatalf("%d names kept for the snapshot", count())
	}
	if err := s.DeleteSnapshot(ctx, sn.ID); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatalf("%d names left after the snapshot went", count())
	}
}

// TestIDsGoOnAfterUpgradingAnEmptyNamespace: a namespace whose volumes were
// all deleted has no inodes but has handed out ids; after the upgrade, a
// new volume's root does not take one of them.
func TestIDsGoOnAfterUpgradingAnEmptyNamespace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.Migrate(ctx, db, migrations[:4]); err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO volumes (id, name, profile, quota, used, root, created) VALUES (1, 'gone', 'p', 0, 0, 5, 1);
		INSERT INTO inodes (id, volume, parent, name, kind, mode, mtime, ctime) VALUES (5, 1, 0, '', 1, 493, 1, 1);
		DELETE FROM inodes;
		DELETE FROM volumes;`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, meta.Options{BlocksOf: noBlocks})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.CreateVolume(ctx, "v", "p", 0, "")
	if err != nil || v.Root != 6 {
		t.Fatalf("the new root = %d, %v; want 6", v.Root, err)
	}
}

// TestOwnersFromSchemaFive: a namespace from before owners and ACLs (schema
// 5), with a snapshot's history record, upgrades to inodes with no owner,
// group or ACL, live and kept; ACLs set afterwards are counted as ever.
func TestOwnersFromSchemaFive(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.Migrate(ctx, db, migrations[:5]); err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO volumes (id, name, profile, quota, used, root, created, gen) VALUES (1, 'v', 'single', 0, 0, 1, 1, 2);
		INSERT INTO inodes (id, volume, kind, mode, size, mtime, ctime, links, born) VALUES
			(1, 1, 1, 493, 0, 1, 1, 0, 1),
			(2, 1, 2, 420, 0, 1, 2, 1, 2);
		INSERT INTO names (volume, parent, name, inode, born) VALUES (1, 1, 'f', 2, 1);
		INSERT INTO snapshots (id, volume, gen, name, auto, created, locked_until) VALUES (1, 1, 1, '', 0, 1, 0);
		INSERT INTO history (id, volume, kind, mode, size, mtime, ctime, links, born, died) VALUES (2, 1, 2, 384, 0, 1, 1, 1, 1, 2);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, meta.Options{BlocksOf: noBlocks})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f, err := s.Lookup(ctx, 1, "f")
	if err != nil || f.Owner != 0 || f.Group != 0 || f.ACLID != 0 {
		t.Fatalf("upgraded file = %+v, %v", f, err)
	}
	old, err := s.LookupAt(ctx, meta.View{Volume: 1, Gen: 1}, 1, "f")
	if err != nil || old.Mode != 384 || old.Owner != 0 || old.ACLID != 0 {
		t.Fatalf("the snapshot's file = %+v, %v", old, err)
	}
	n, err := s.SetACL(ctx, 2, []byte("acl"))
	if err != nil || n.ACLID == 0 {
		t.Fatalf("SetACL = %+v, %v", n, err)
	}
	if _, err := s.SetACL(ctx, 2, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ACL(ctx, n.ACLID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an unused ACL after the upgrade = %v", err)
	}
}
