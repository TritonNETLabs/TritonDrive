package meta

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
)

var ctx = context.Background()

// Test content is a list of 32-byte block ids; "bad" fails to decode.
func decode(content []byte) ([]blockstore.BlockID, error) {
	if string(content) == "bad" || len(content)%32 != 0 {
		return nil, errors.New("undecodable")
	}
	var ids []blockstore.BlockID
	for i := 0; i < len(content); i += 32 {
		var id blockstore.BlockID
		copy(id[:], content[i:])
		ids = append(ids, id)
	}
	return ids, nil
}

func content(ids ...blockstore.BlockID) []byte {
	var b []byte
	for _, id := range ids {
		b = append(b, id[:]...)
	}
	return b
}

func bid(n byte) blockstore.BlockID { return blockstore.Sum([]byte{n}) }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func open(t *testing.T) (*Store, *clock) {
	t.Helper()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "meta.db"), decode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	c := &clock{t: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)}
	s.SetClock(c.now)
	return s, c
}

func mustVolume(t *testing.T, s *Store, name string, quota int64) Volume {
	t.Helper()
	v, err := s.CreateVolume(ctx, name, "standard", quota)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustCreate(t *testing.T, s *Store, v Volume, parent int64, name string, kind Kind) Inode {
	t.Helper()
	n, err := s.Create(ctx, v.ID, parent, name, kind, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// publish gives file n the content ids, as a commit would.
func publish(t *testing.T, s *Store, v Volume, n Inode, size int64, ids ...blockstore.BlockID) {
	t.Helper()
	cur, err := s.Get(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := decode(cur.Content)
	err = s.Apply(ctx, Change{Volume: v.ID,
		Content: &ContentUpdate{Inode: n.ID, Old: cur.Content, Size: size, Content: content(ids...), MTime: time.Now()},
		Added:   ids, Removed: old})
	if err != nil {
		t.Fatal(err)
	}
}

func refs(t *testing.T, s *Store, id blockstore.BlockID) int64 {
	t.Helper()
	n, err := s.Refs(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func used(t *testing.T, s *Store, v Volume) int64 {
	t.Helper()
	got, err := s.VolumeByID(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got.Used
}

func TestOpen(t *testing.T) {
	if _, err := Open(ctx, filepath.Join(t.TempDir(), "x.db"), nil); err == nil {
		t.Fatal("opened without a decoder")
	}
	if _, err := Open(ctx, filepath.Join(t.TempDir(), "missing", "dir", "x.db"), decode); err == nil {
		t.Fatal("opened in a missing directory")
	}
	path := filepath.Join(t.TempDir(), "meta.db")
	s, err := Open(ctx, path, decode)
	if err != nil {
		t.Fatal(err)
	}
	mustVolume(t, s, "a", 0)
	s.Close()
	s, err = Open(ctx, path, decode) // reopen: migrations already applied
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if vs, _ := s.Volumes(ctx); len(vs) != 1 {
		t.Fatalf("reopened volumes = %v", vs)
	}
}

func TestVolumes(t *testing.T) {
	s, c := open(t)
	v, err := s.CreateVolume(ctx, "media", "standard", 1000)
	if err != nil || v.Root == 0 || v.Quota != 1000 || !v.Created.Equal(c.t) {
		t.Fatalf("CreateVolume = %+v, %v", v, err)
	}
	if _, err := s.CreateVolume(ctx, "media", "mirror", 0); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("duplicate volume: %v", err)
	}
	mustVolume(t, s, "backup", 0)
	vs, err := s.Volumes(ctx)
	if err != nil || len(vs) != 2 || vs[0].Name != "backup" || vs[1].Name != "media" {
		t.Fatalf("Volumes = %+v, %v", vs, err)
	}
	got, err := s.Volume(ctx, "media")
	if err != nil || got != v {
		t.Fatalf("Volume = %+v, %v; want %+v", got, err, v)
	}
	if _, err := s.Volume(ctx, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing volume: %v", err)
	}
	if _, err := s.VolumeByID(ctx, 99); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing volume id: %v", err)
	}
	root, err := s.Get(ctx, v.Root)
	if err != nil || root.Kind != Dir || root.Parent != 0 || root.Volume != v.ID {
		t.Fatalf("root = %+v, %v", root, err)
	}
	if err := s.SetQuota(ctx, v.ID, 5); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VolumeByID(ctx, v.ID); got.Quota != 5 {
		t.Fatalf("quota = %d", got.Quota)
	}
	if err := s.SetQuota(ctx, 99, 5); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetQuota on missing volume: %v", err)
	}
}

func TestInodes(t *testing.T) {
	s, c := open(t)
	v := mustVolume(t, s, "v", 0)
	c.t = c.t.Add(time.Minute)
	dir := mustCreate(t, s, v, v.Root, "docs", Dir)
	if root, _ := s.Get(ctx, v.Root); !root.MTime.Equal(c.t) {
		t.Fatal("creating an entry did not touch the parent's mtime")
	}
	f := mustCreate(t, s, v, dir.ID, "a.txt", File)
	mustCreate(t, s, v, dir.ID, "B.txt", File)
	if _, err := s.Create(ctx, v.ID, dir.ID, "a.txt", File, 0o644); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.Create(ctx, v.ID, f.ID, "x", File, 0o644); !errors.Is(err, ErrNotDir) {
		t.Fatalf("create under a file: %v", err)
	}
	if _, err := s.Create(ctx, v.ID, 999, "x", File, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("create under a missing parent: %v", err)
	}
	other := mustVolume(t, s, "other", 0)
	if _, err := s.Create(ctx, other.ID, dir.ID, "x", File, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("create under another volume's directory: %v", err)
	}

	got, err := s.Lookup(ctx, dir.ID, "a.txt")
	if err != nil || got.ID != f.ID || got.Kind != File || got.Mode != 0o644 {
		t.Fatalf("Lookup = %+v, %v", got, err)
	}
	if _, err := s.Lookup(ctx, dir.ID, "zzz"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Lookup missing: %v", err)
	}
	if _, err := s.Get(ctx, 999); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Get missing: %v", err)
	}
	kids, err := s.Children(ctx, dir.ID)
	if err != nil || len(kids) != 2 || kids[0].Name != "B.txt" || kids[1].Name != "a.txt" {
		t.Fatalf("Children = %+v, %v", kids, err)
	}
	mt := time.Date(2020, 1, 2, 3, 4, 5, 6, time.UTC)
	if err := s.SetAttr(ctx, f.ID, 0o600, mt); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, f.ID); got.Mode != 0o600 || !got.MTime.Equal(mt) {
		t.Fatalf("after SetAttr: %+v", got)
	}
	if err := s.SetAttr(ctx, 999, 0, mt); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetAttr missing: %v", err)
	}
}

func TestContentAndQuota(t *testing.T) {
	s, _ := open(t)
	v := mustVolume(t, s, "v", 100)
	f := mustCreate(t, s, v, v.Root, "f", File)
	publish(t, s, v, f, 60, bid(1), bid(2))
	if used(t, s, v) != 60 || refs(t, s, bid(1)) != 1 {
		t.Fatal("first version not accounted")
	}
	// Growing past the quota fails and changes nothing.
	cur, _ := s.Get(ctx, f.ID)
	err := s.Apply(ctx, Change{Volume: v.ID,
		Content: &ContentUpdate{Inode: f.ID, Old: cur.Content, Size: 101, Content: content(bid(3)), MTime: time.Now()},
		Added:   []blockstore.BlockID{bid(3)}, Removed: []blockstore.BlockID{bid(1), bid(2)}})
	if !errors.Is(err, ErrQuota) {
		t.Fatalf("over quota: %v", err)
	}
	if after, _ := s.Get(ctx, f.ID); after.Size != 60 || refs(t, s, bid(3)) != 0 || refs(t, s, bid(1)) != 1 {
		t.Fatal("failed change was partly applied")
	}
	// Shrinking is always allowed, even over quota.
	s.SetQuota(ctx, v.ID, 10)
	publish(t, s, v, f, 50, bid(3))
	if used(t, s, v) != 50 || refs(t, s, bid(1)) != 0 || refs(t, s, bid(3)) != 1 {
		t.Fatal("second version not accounted")
	}
	// A stale base is a conflict.
	err = s.Apply(ctx, Change{Volume: v.ID, Content: &ContentUpdate{Inode: f.ID, Old: cur.Content, Size: 1, Content: content(bid(4)), MTime: time.Now()}})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	for name, u := range map[string]*ContentUpdate{
		"missing inode": {Inode: 999},
		"directory":     {Inode: v.Root},
	} {
		if err := s.Apply(ctx, Change{Volume: v.ID, Content: u}); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Usage of a missing volume.
	if err := s.Apply(ctx, Change{Volume: 999, Content: &ContentUpdate{Inode: f.ID, Old: content(bid(3)), Size: 1}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("content update in the wrong volume: %v", err)
	}
}

func TestBlockReferences(t *testing.T) {
	s, c := open(t)
	v := mustVolume(t, s, "v", 0)
	a := mustCreate(t, s, v, v.Root, "a", File)
	b := mustCreate(t, s, v, v.Root, "b", File)
	if err := s.Pin(ctx, bid(1), c.t.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.Pin(ctx, bid(1), c.t.Add(time.Minute)) // never shortens a pin
	if counts, _ := s.Counts(ctx); counts != (Counts{Pinned: 1}) {
		t.Fatalf("counts = %+v", counts)
	}
	publish(t, s, v, a, 1, bid(1))
	publish(t, s, v, b, 1, bid(1)) // two files share a block id
	if refs(t, s, bid(1)) != 2 {
		t.Fatal("shared block not counted twice")
	}
	if counts, _ := s.Counts(ctx); counts != (Counts{Referenced: 1}) {
		t.Fatalf("publishing did not replace the pin: %+v", counts)
	}
	publish(t, s, v, a, 1, bid(2))
	if refs(t, s, bid(1)) != 1 {
		t.Fatal("reference not dropped")
	}
	publish(t, s, v, b, 1, bid(3))
	known, _ := s.Known(ctx, bid(1))
	if refs(t, s, bid(1)) != 0 || !known {
		t.Fatal("released block should be unreferenced but known")
	}
	// Removing a block nobody counted is a no-op.
	if err := s.Apply(ctx, Change{Volume: v.ID, Removed: []blockstore.BlockID{bid(99)}}); err != nil {
		t.Fatal(err)
	}

	c.t = c.t.Add(time.Minute)
	ids, err := s.Released(ctx, c.t, 10)
	if err != nil || len(ids) != 1 || ids[0] != bid(1) {
		t.Fatalf("Released = %v, %v", ids, err)
	}
	if ids, _ := s.Released(ctx, c.t.Add(-time.Hour), 10); len(ids) != 0 {
		t.Fatal("released list ignores the cutoff")
	}
	if err := s.Forget(ctx, bid(1)); err != nil {
		t.Fatal(err)
	}
	if known, _ := s.Known(ctx, bid(1)); known {
		t.Fatal("forgotten block still known")
	}
}

func TestPinsAndDiscard(t *testing.T) {
	s, c := open(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", File)
	s.Pin(ctx, bid(1), c.t.Add(time.Minute))
	s.Pin(ctx, bid(2), c.t.Add(time.Hour))
	s.Pin(ctx, bid(3), c.t.Add(time.Hour))
	publish(t, s, v, f, 1, bid(3))
	s.Pin(ctx, bid(3), c.t.Add(time.Hour)) // a referenced block pinned again
	if err := s.Discard(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Discard(ctx, []blockstore.BlockID{bid(2), bid(3)}); err != nil {
		t.Fatal(err)
	}
	if refs(t, s, bid(3)) != 1 {
		t.Fatal("discard touched a referenced block")
	}
	if ids, _ := s.Released(ctx, c.t.Add(time.Second), 10); len(ids) != 1 || ids[0] != bid(2) {
		t.Fatalf("discarded block not released: %v", ids)
	}
	n, err := s.ExpirePins(ctx, c.t.Add(2*time.Minute))
	if err != nil || n != 1 {
		t.Fatalf("ExpirePins = %d, %v", n, err)
	}
	for id, want := range map[blockstore.BlockID]bool{bid(1): false, bid(2): true, bid(3): true, bid(4): false} {
		if got, err := s.Known(ctx, id); err != nil || got != want {
			t.Errorf("Known(%v) = %v, %v; want %v", id, got, err, want)
		}
	}
}

func TestDelete(t *testing.T) {
	s, _ := open(t)
	v := mustVolume(t, s, "v", 0)
	dir := mustCreate(t, s, v, v.Root, "d", Dir)
	sub := mustCreate(t, s, v, dir.ID, "sub", Dir)
	f1 := mustCreate(t, s, v, dir.ID, "f1", File)
	f2 := mustCreate(t, s, v, sub.ID, "f2", File)
	mustCreate(t, s, v, sub.ID, "empty", File)
	publish(t, s, v, f1, 10, bid(1), bid(2))
	publish(t, s, v, f2, 20, bid(2), bid(3))
	if used(t, s, v) != 30 || refs(t, s, bid(2)) != 2 {
		t.Fatal("setup")
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Delete: []int64{dir.ID}, RequireEmpty: true}); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("non-empty delete: %v", err)
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Delete: []int64{999}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("delete missing: %v", err)
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Delete: []int64{f1.ID}, RequireEmpty: true}); err != nil {
		t.Fatalf("a file is never non-empty: %v", err)
	}
	if used(t, s, v) != 20 || refs(t, s, bid(1)) != 0 || refs(t, s, bid(2)) != 1 {
		t.Fatal("file delete not accounted")
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Delete: []int64{dir.ID}}); err != nil {
		t.Fatal(err)
	}
	if used(t, s, v) != 0 || refs(t, s, bid(2)) != 0 || refs(t, s, bid(3)) != 0 {
		t.Fatal("tree delete not accounted")
	}
	if kids, _ := s.Children(ctx, v.Root); len(kids) != 0 {
		t.Fatalf("left behind: %+v", kids)
	}
	if ids, _ := s.Released(ctx, time.Now().Add(time.Hour*24*365*10), 10); len(ids) != 3 {
		t.Fatalf("released %d blocks, want 3", len(ids))
	}
}

func TestDeleteUndecodableContent(t *testing.T) {
	s, _ := open(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", File)
	if err := s.Apply(ctx, Change{Volume: v.ID, Content: &ContentUpdate{Inode: f.ID, Size: 1, Content: []byte("bad")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Delete: []int64{f.ID}}); err == nil {
		t.Fatal("deleted a file whose blocks cannot be determined")
	}
	if _, err := s.Get(ctx, f.ID); err != nil {
		t.Fatal("failed delete removed the file")
	}
}

func TestRename(t *testing.T) {
	s, c := open(t)
	v := mustVolume(t, s, "v", 0)
	a := mustCreate(t, s, v, v.Root, "a", Dir)
	ab := mustCreate(t, s, v, a.ID, "b", Dir)
	f := mustCreate(t, s, v, v.Root, "f", File)
	g := mustCreate(t, s, v, v.Root, "g", File)
	publish(t, s, v, g, 5, bid(7))

	c.t = c.t.Add(time.Minute)
	// Move f into a/b as "x".
	if err := s.Apply(ctx, Change{Volume: v.ID, Rename: &RenameUpdate{Inode: f.ID, NewParent: ab.ID, NewName: "x"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lookup(ctx, ab.ID, "x"); err != nil || got.ID != f.ID {
		t.Fatalf("after rename: %+v, %v", got, err)
	}
	if root, _ := s.Get(ctx, v.Root); !root.MTime.Equal(c.t) {
		t.Fatal("rename did not touch the old parent")
	}
	// A directory cannot move below itself.
	for _, target := range []int64{a.ID, ab.ID} {
		err := s.Apply(ctx, Change{Volume: v.ID, Rename: &RenameUpdate{Inode: a.ID, NewParent: target, NewName: "loop"}})
		if !errors.Is(err, ErrCycle) {
			t.Fatalf("cycle into %d: %v", target, err)
		}
	}
	// Name clash without replacing, bad targets, missing source.
	if err := s.Apply(ctx, Change{Volume: v.ID, Rename: &RenameUpdate{Inode: g.ID, NewParent: v.Root, NewName: "a"}}); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("clash: %v", err)
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Rename: &RenameUpdate{Inode: g.ID, NewParent: g.ID, NewName: "z"}}); !errors.Is(err, ErrNotDir) {
		t.Fatalf("into a file: %v", err)
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Rename: &RenameUpdate{Inode: g.ID, NewParent: 999, NewName: "z"}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("into a missing directory: %v", err)
	}
	if err := s.Apply(ctx, Change{Volume: v.ID, Rename: &RenameUpdate{Inode: 999, NewParent: v.Root, NewName: "z"}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}
	// Replace x (f) with g: the delete runs first, and g's blocks survive.
	err := s.Apply(ctx, Change{Volume: v.ID, Delete: []int64{f.ID}, RequireEmpty: true,
		Rename: &RenameUpdate{Inode: g.ID, NewParent: ab.ID, NewName: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Lookup(ctx, ab.ID, "x"); got.ID != g.ID || refs(t, s, bid(7)) != 1 || used(t, s, v) != 5 {
		t.Fatalf("replace: %+v", got)
	}
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("replaced file still exists")
	}
}

func TestDropVolume(t *testing.T) {
	s, _ := open(t)
	v := mustVolume(t, s, "v", 0)
	keep := mustVolume(t, s, "keep", 0)
	d := mustCreate(t, s, v, v.Root, "d", Dir)
	f := mustCreate(t, s, v, d.ID, "f", File)
	k := mustCreate(t, s, keep, keep.Root, "k", File)
	publish(t, s, v, f, 3, bid(1), bid(2))
	publish(t, s, keep, k, 3, bid(2))
	if err := s.Apply(ctx, Change{Volume: v.ID, DropVolume: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Volume(ctx, "v"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("volume survived")
	}
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("inodes survived")
	}
	if refs(t, s, bid(1)) != 0 || refs(t, s, bid(2)) != 1 || used(t, s, keep) != 3 {
		t.Fatal("drop released the wrong blocks")
	}
}

func TestSnapshotTo(t *testing.T) {
	s, _ := open(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", File)
	publish(t, s, v, f, 9, bid(1))
	dst := filepath.Join(t.TempDir(), "snap.db")
	if err := s.SnapshotTo(ctx, dst); err != nil {
		t.Fatal(err)
	}
	if err := s.SnapshotTo(ctx, dst); err == nil {
		t.Fatal("overwrote an existing snapshot")
	}
	if err := s.SnapshotTo(ctx, filepath.Join(t.TempDir(), "no", "dir", "x.db")); err == nil {
		t.Fatal("snapshot into a missing directory succeeded")
	}
	c, err := Open(ctx, dst, decode)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	got, err := c.Lookup(ctx, v.Root, "f")
	if err != nil || got.Size != 9 || !bytes.Equal(got.Content, content(bid(1))) {
		t.Fatalf("snapshot content: %+v, %v", got, err)
	}
	if refs(t, c, bid(1)) != 1 {
		t.Fatal("snapshot lost references")
	}
}

func TestClosedStore(t *testing.T) {
	s, _ := open(t)
	v := mustVolume(t, s, "v", 0)
	s.Close()
	checks := map[string]error{}
	_, checks["CreateVolume"] = s.CreateVolume(ctx, "x", "p", 0)
	_, checks["Volumes"] = s.Volumes(ctx)
	_, checks["Children"] = s.Children(ctx, v.Root)
	_, checks["Create"] = s.Create(ctx, v.ID, v.Root, "x", File, 0)
	checks["Apply"] = s.Apply(ctx, Change{Volume: v.ID})
	checks["Discard"] = s.Discard(ctx, []blockstore.BlockID{bid(1)})
	_, checks["ExpirePins"] = s.ExpirePins(ctx, time.Now())
	_, checks["Released"] = s.Released(ctx, time.Now(), 1)
	checks["SetQuota"] = s.SetQuota(ctx, v.ID, 1)
	checks["SetAttr"] = s.SetAttr(ctx, v.Root, 0, time.Now())
	_, checks["Refs"] = s.Refs(ctx, bid(1))
	for name, err := range checks {
		if err == nil {
			t.Errorf("%s on a closed store succeeded", name)
		}
	}
}
