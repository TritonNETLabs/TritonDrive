package metatest

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Volume snapshots (ADR-0021): views of earlier generations, the history
// that keeps them, block references, deletion, locks and restores.

// checkRefs verifies the invariant snapshots rest on: every block's
// reference count is the number of records -- live or kept for a snapshot,
// in any volume -- whose content names it, and nothing else is referenced.
func checkRefs(t *testing.T, s meta.Store) {
	t.Helper()
	vs, err := s.Volumes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[blockstore.BlockID]int64{}
	for _, v := range vs {
		live, err := s.VolumeFiles(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		hist, err := s.HistoryFiles(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range append(live, hist...) {
			ids, err := Decode(n.Content)
			if err != nil {
				t.Fatalf("inode %d: %v", n.ID, err)
			}
			for _, id := range ids {
				want[id]++
			}
		}
	}
	for id, n := range want {
		if got := refs(t, s, id); got != n {
			t.Errorf("block %x: %d references, %d records name it", id[:4], got, n)
		}
	}
	if c, _ := s.Counts(ctx); c.Referenced != int64(len(want)) {
		t.Errorf("%d blocks referenced, records name %d", c.Referenced, len(want))
	}
	for _, v := range vs {
		checkLinks(t, s, v.Root, map[int64]bool{})
	}
}

// checkLinks verifies, below a directory, that every inode's link count is
// its number of names, whichever name reaches it (ADR-0025).
func checkLinks(t *testing.T, s meta.Store, dir int64, seen map[int64]bool) {
	t.Helper()
	kids, err := s.Children(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range kids {
		ns, err := s.Names(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		if k.Links != len(ns) {
			t.Errorf("inode %d (%q): %d links, %d names", k.ID, k.Name, k.Links, len(ns))
		}
		if k.Kind == meta.Dir && !seen[k.ID] {
			seen[k.ID] = true
			checkLinks(t, s, k.ID, seen)
		}
	}
}

func names(ns []meta.Inode) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.Name
	}
	return out
}

func take(t *testing.T, s meta.Store, v meta.Volume) meta.Snapshot {
	t.Helper()
	sn, err := s.TakeSnapshot(ctx, v.ID, "", false, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return sn
}

func mustApply(t *testing.T, s meta.Store, c meta.Change) {
	t.Helper()
	if err := s.Apply(ctx, c); err != nil {
		t.Fatal(err)
	}
}

func contentAt(t *testing.T, s meta.Store, at meta.View, parent int64, name string) []byte {
	t.Helper()
	n, err := s.LookupAt(ctx, at, parent, name)
	if err != nil {
		t.Fatalf("%s in generation %d: %v", name, at.Gen, err)
	}
	return n.Content
}

func (x *suite) snapshotViews(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	f := mustCreate(t, s, v, d.ID, "f", meta.File)
	g := mustCreate(t, s, v, v.Root, "g", meta.File)
	e := mustCreate(t, s, v, v.Root, "e", meta.File)
	k := mustCreate(t, s, v, d.ID, "k", meta.File) // never changes
	publish(t, s, v, f, 10, bid(1), bid(2))
	publish(t, s, v, e, 5, bid(9))
	publish(t, s, v, k, 3, bid(7))
	rootThen, _ := s.Get(ctx, v.Root)
	dThen, _ := s.Get(ctx, d.ID)
	c.advance(time.Minute)
	s1, err := s.TakeSnapshot(ctx, v.ID, "first", false, time.Time{})
	if err != nil || s1.Volume != v.ID || s1.Name != "first" || s1.Auto || !s1.Created.Equal(c.now()) || !s1.LockedUntil.IsZero() {
		t.Fatalf("TakeSnapshot = %+v, %v", s1, err)
	}
	if got, err := s.SnapshotByID(ctx, s1.ID); err != nil || got != s1 {
		t.Fatalf("SnapshotByID = %+v, %v", got, err)
	}
	if _, err := s.SnapshotByID(ctx, 999); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing snapshot: %v", err)
	}

	// After the snapshot, everything changes.
	c.advance(time.Minute)
	publish(t, s, v, f, 12, bid(1), bid(3))
	mt := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := s.SetAttr(ctx, g.ID, 0o600, mt); err != nil {
		t.Fatal(err)
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: g.ID, NewParent: d.ID, NewName: "g2"}})
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{e.ID}})
	h := mustCreate(t, s, v, v.Root, "h", meta.File)

	// The snapshot still sees the volume as it was.
	at := s1.View()
	if kids, err := s.ChildrenAt(ctx, at, v.Root); err != nil || !slices.Equal(names(kids), []string{"d", "e", "g"}) {
		t.Fatalf("root then = %v, %v", names(kids), err)
	}
	if kids, err := s.ChildrenAt(ctx, at, d.ID); err != nil || !slices.Equal(names(kids), []string{"f", "k"}) {
		t.Fatalf("d then = %v, %v", names(kids), err)
	}
	// An entry unchanged since is read from the live record.
	if got, err := s.LookupAt(ctx, at, d.ID, "k"); err != nil || got.ID != k.ID || !bytes.Equal(got.Content, content(bid(7))) {
		t.Fatalf("k then = %+v, %v", got, err)
	}
	if got, err := s.GetAt(ctx, at, k.ID); err != nil || got.Name != "k" {
		t.Fatalf("k by id then = %+v, %v", got, err)
	}
	// Directories keep their times as they were.
	for _, then := range []meta.Inode{rootThen, dThen} {
		if got, err := s.GetAt(ctx, at, then.ID); err != nil || !got.MTime.Equal(then.MTime) {
			t.Fatalf("directory %d then = %+v, %v; want mtime %v", then.ID, got, err, then.MTime)
		}
	}
	if got, err := s.LookupAt(ctx, at, d.ID, "f"); err != nil || got.ID != f.ID || got.Size != 10 || !bytes.Equal(got.Content, content(bid(1), bid(2))) {
		t.Fatalf("f then = %+v, %v", got, err)
	}
	if got, err := s.GetAt(ctx, at, g.ID); err != nil || got.Parent != v.Root || got.Name != "g" || got.Mode != 0o644 {
		t.Fatalf("g then = %+v, %v", got, err)
	}
	if !bytes.Equal(contentAt(t, s, at, v.Root, "e"), content(bid(9))) {
		t.Fatal("deleted file's content lost")
	}
	for _, miss := range []error{
		func() error { _, err := s.LookupAt(ctx, at, d.ID, "g2"); return err }(),
		func() error { _, err := s.LookupAt(ctx, at, v.Root, "h"); return err }(),
		func() error { _, err := s.GetAt(ctx, at, h.ID); return err }(),
		func() error { _, err := s.GetAt(ctx, meta.View{Volume: v.ID + 1, Gen: at.Gen}, f.ID); return err }(),
	} {
		if !errors.Is(miss, fs.ErrNotExist) {
			t.Fatalf("an entry the snapshot cannot see: %v", miss)
		}
	}

	// The live volume has moved on, and counts only what it holds.
	if kids, _ := s.Children(ctx, v.Root); !slices.Equal(names(kids), []string{"d", "h"}) {
		t.Fatalf("root now = %v", names(kids))
	}
	if got, _ := s.Lookup(ctx, d.ID, "g2"); got.ID != g.ID || got.Mode != 0o600 || !got.MTime.Equal(mt) {
		t.Fatalf("g now = %+v", got)
	}
	if used(t, s, v) != 15 {
		t.Fatalf("used = %d, want 15", used(t, s, v))
	}
	for id, want := range map[blockstore.BlockID]int64{bid(1): 2, bid(2): 1, bid(3): 1, bid(9): 1, bid(7): 1} {
		if got := refs(t, s, id); got != want {
			t.Errorf("block %x: %d references, want %d", id[:4], got, want)
		}
	}
	checkRefs(t, s)

	// Further changes before the next snapshot keep nothing more.
	publish(t, s, v, f, 12, bid(1), bid(4))
	if refs(t, s, bid(3)) != 0 || refs(t, s, bid(2)) != 1 {
		t.Fatal("a version no snapshot saw was kept, or one it saw was lost")
	}
	if hist, _ := s.HistoryFiles(ctx, v.ID); len(hist) != 2 {
		t.Fatalf("%d files kept, want 2 (f's first version and e)", len(hist))
	}

	// A second snapshot sees the newer state; the first is unchanged.
	s2, err := s.TakeSnapshot(ctx, v.ID, "", true, time.Time{})
	if err != nil || s2.Gen <= s1.Gen || !s2.Auto {
		t.Fatalf("second snapshot = %+v, %v", s2, err)
	}
	publish(t, s, v, f, 1, bid(5))
	if !bytes.Equal(contentAt(t, s, s1.View(), d.ID, "f"), content(bid(1), bid(2))) ||
		!bytes.Equal(contentAt(t, s, s2.View(), d.ID, "f"), content(bid(1), bid(4))) {
		t.Fatal("snapshots see the wrong versions")
	}
	if got, _ := s.Lookup(ctx, d.ID, "f"); !bytes.Equal(got.Content, content(bid(5))) {
		t.Fatal("live version wrong")
	}
	if list, err := s.Snapshots(ctx, v.ID); err != nil || len(list) != 2 || list[0] != s1 || list[1] != s2 {
		t.Fatalf("Snapshots = %+v, %v", list, err)
	}
	checkRefs(t, s)

	w := mustVolume(t, s, "w", 0)
	if list, _ := s.Snapshots(ctx, w.ID); len(list) != 0 {
		t.Fatal("another volume's snapshots listed")
	}
	if _, err := s.TakeSnapshot(ctx, 999, "", false, time.Time{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("snapshot of a missing volume: %v", err)
	}
}

func (x *suite) snapshotDeletion(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	gone := mustCreate(t, s, v, v.Root, "x", meta.File)
	publish(t, s, v, f, 1, bid(1))
	publish(t, s, v, gone, 1, bid(10))
	s1 := take(t, s, v)
	publish(t, s, v, f, 1, bid(2))
	s2 := take(t, s, v)
	publish(t, s, v, f, 1, bid(3))
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{gone.ID}})
	s3 := take(t, s, v)
	publish(t, s, v, f, 1, bid(4))
	checkRefs(t, s)

	// Deleting the middle snapshot drops only what it alone kept.
	if err := s.DeleteSnapshot(ctx, s2.ID); err != nil {
		t.Fatal(err)
	}
	if refs(t, s, bid(2)) != 0 || refs(t, s, bid(1)) != 1 || refs(t, s, bid(3)) != 1 || refs(t, s, bid(10)) != 1 {
		t.Fatal("deleting the middle snapshot released the wrong blocks")
	}
	if !bytes.Equal(contentAt(t, s, s1.View(), v.Root, "f"), content(bid(1))) ||
		!bytes.Equal(contentAt(t, s, s3.View(), v.Root, "f"), content(bid(3))) {
		t.Fatal("the other snapshots changed")
	}
	checkRefs(t, s)

	// The oldest kept the first version and the file deleted later.
	if err := s.DeleteSnapshot(ctx, s1.ID); err != nil {
		t.Fatal(err)
	}
	if refs(t, s, bid(1)) != 0 || refs(t, s, bid(10)) != 0 {
		t.Fatal("deleting the oldest snapshot kept its blocks")
	}
	if _, err := s.LookupAt(ctx, s3.View(), v.Root, "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file deleted before the snapshot: %v", err)
	}
	if err := s.DeleteSnapshot(ctx, s3.ID); err != nil {
		t.Fatal(err)
	}
	if hist, _ := s.HistoryFiles(ctx, v.ID); len(hist) != 0 {
		t.Fatalf("history left with no snapshots: %+v", hist)
	}
	if list, _ := s.Snapshots(ctx, v.ID); len(list) != 0 {
		t.Fatal("snapshots left")
	}
	if refs(t, s, bid(4)) != 1 || used(t, s, v) != 1 {
		t.Fatal("live file affected")
	}
	c.advance(time.Minute)
	if ids, _ := s.Released(ctx, c.now(), 10); len(ids) != 4 {
		t.Fatalf("released %d blocks, want 4", len(ids))
	}
	if err := s.DeleteSnapshot(ctx, s1.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleting a deleted snapshot: %v", err)
	}
	checkRefs(t, s)
}

func (x *suite) snapshotLocks(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	publish(t, s, v, f, 1, bid(1))
	until := c.now().Add(time.Hour)
	locked, err := s.TakeSnapshot(ctx, v.ID, "", true, until)
	if err != nil || !locked.LockedUntil.Equal(until) {
		t.Fatalf("locked snapshot = %+v, %v", locked, err)
	}
	if err := s.DeleteSnapshot(ctx, locked.ID); !errors.Is(err, meta.ErrLocked) {
		t.Fatalf("deleted a locked snapshot: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, DropVolume: true}); !errors.Is(err, meta.ErrLocked) {
		t.Fatalf("dropped a volume with a locked snapshot: %v", err)
	}
	if _, err := s.Volume(ctx, "v"); err != nil {
		t.Fatal("refused drop removed the volume")
	}
	c.advance(time.Hour)
	if err := s.DeleteSnapshot(ctx, locked.ID); err != nil {
		t.Fatalf("lock ran out: %v", err)
	}
	if _, err := s.TakeSnapshot(ctx, v.ID, "", false, c.now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	c.advance(2 * time.Minute)
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, DropVolume: true}); err != nil {
		t.Fatalf("drop after the lock ran out: %v", err)
	}
}

func (x *suite) snapshotRestore(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 100)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	sub := mustCreate(t, s, v, d.ID, "sub", meta.Dir)
	f := mustCreate(t, s, v, d.ID, "f", meta.File)
	g := mustCreate(t, s, v, sub.ID, "g", meta.File)
	publish(t, s, v, f, 10, bid(1))
	publish(t, s, v, g, 20, bid(2))
	mt := time.Date(2021, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := s.SetAttr(ctx, f.ID, 0o600, mt); err != nil {
		t.Fatal(err)
	}
	sn := take(t, s, v)
	at := sn.View()
	// Then everything is overwritten, and a file deleted.
	publish(t, s, v, f, 10, bid(3))
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{g.ID}})
	c.advance(time.Minute)

	// One file, as a copy beside the live one: same blocks, new id.
	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: d.ID, Name: "f"}}, Into: d.ID, Name: "f (restored)"}})
	cp, err := s.Lookup(ctx, d.ID, "f (restored)")
	if err != nil || cp.ID == f.ID || cp.Size != 10 || !bytes.Equal(cp.Content, content(bid(1))) || cp.Mode != 0o600 || !cp.MTime.Equal(mt) || !cp.CTime.Equal(c.now()) {
		t.Fatalf("restored copy = %+v, %v", cp, err)
	}
	if refs(t, s, bid(1)) != 2 || used(t, s, v) != 20 {
		t.Fatalf("copy: %d references, %d used", refs(t, s, bid(1)), used(t, s, v))
	}

	// A directory in place: the live one deleted, the old one copied back.
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{d.ID}, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: v.Root}})
	nd, err := s.Lookup(ctx, v.Root, "d")
	if err != nil || nd.ID == d.ID {
		t.Fatalf("restored directory = %+v, %v", nd, err)
	}
	if kids, _ := s.Children(ctx, nd.ID); !slices.Equal(names(kids), []string{"f", "sub"}) {
		t.Fatalf("restored directory holds %v", names(kids))
	}
	nsub, _ := s.Lookup(ctx, nd.ID, "sub")
	if got, err := s.Lookup(ctx, nsub.ID, "g"); err != nil || got.Size != 20 || !bytes.Equal(got.Content, content(bid(2))) {
		t.Fatalf("restored g = %+v, %v", got, err)
	}
	if used(t, s, v) != 30 {
		t.Fatalf("used = %d, want 30", used(t, s, v))
	}
	if _, err := s.GetAt(ctx, at, d.ID); err != nil {
		t.Fatal("the snapshot lost the original")
	}
	checkRefs(t, s)

	// Clashes, quota and bad requests change nothing.
	s.SetQuota(ctx, v.ID, 50)
	other := mustVolume(t, s, "w", 0)
	for name, want := range map[string]struct {
		c   meta.Change
		err error
	}{
		"name taken":      {meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: d.ID, Name: "f"}}, Into: nd.ID}}, fs.ErrExist},
		"over quota":      {meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: v.Root, Name: "copy"}}, meta.ErrQuota},
		"other volume":    {meta.Change{Volume: other.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: d.ID, Name: "f"}}, Into: other.Root}}, fs.ErrNotExist},
		"missing source":  {meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: v.Root, Name: "missing"}}, Into: v.Root}}, fs.ErrNotExist},
		"no directory":    {meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: d.ID, Name: "f"}}, Into: cp.ID + 1000}}, fs.ErrNotExist},
		"name, 2 sources": {meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: d.ID, Name: "f"}, {Parent: sub.ID, Name: "g"}}, Into: v.Root, Name: "x"}}, nil},
		"unnamed root":    {meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{}}, Into: v.Root}}, nil},
	} {
		err := s.Apply(ctx, want.c)
		if err == nil || (want.err != nil && !errors.Is(err, want.err)) {
			t.Errorf("%s: %v, want %v", name, err, want.err)
		}
	}
	if used(t, s, v) != 30 {
		t.Fatal("a failed restore changed usage")
	}
	checkRefs(t, s)

	// The whole volume: the root's entries replaced by the snapshot's.
	publish(t, s, v, mustCreate(t, s, v, v.Root, "new", meta.File), 5, bid(5))
	kids, _ := s.Children(ctx, v.Root)
	old, _ := s.ChildrenAt(ctx, at, v.Root)
	var del []int64
	var src []meta.Name
	for _, k := range kids {
		del = append(del, k.ID)
	}
	for _, k := range old {
		src = append(src, meta.Name{Parent: v.Root, Name: k.Name})
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: del, Restore: &meta.RestoreUpdate{From: at, Sources: src, Into: v.Root}})
	if kids, _ := s.Children(ctx, v.Root); !slices.Equal(names(kids), []string{"d"}) || used(t, s, v) != 30 {
		t.Fatalf("after restoring the volume: %v, %d used", names(kids), used(t, s, v))
	}
	// And the root as a folder of its own.
	s.SetQuota(ctx, v.ID, 0)
	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{}}, Into: v.Root, Name: "Restored"}})
	r, err := s.Lookup(ctx, v.Root, "Restored")
	if err != nil || r.Kind != meta.Dir {
		t.Fatalf("restored root = %+v, %v", r, err)
	}
	if kids, _ := s.Children(ctx, r.ID); !slices.Equal(names(kids), []string{"d"}) || used(t, s, v) != 60 {
		t.Fatalf("restored root holds %v, %d used", names(kids), used(t, s, v))
	}
	checkRefs(t, s)
}

func (x *suite) dropWithSnapshots(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	publish(t, s, v, f, 1, bid(1))
	first := take(t, s, v)
	publish(t, s, v, f, 1, bid(2))
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{f.ID}})
	take(t, s, v)
	mustApply(t, s, meta.Change{Volume: v.ID, DropVolume: true})
	if refs(t, s, bid(1)) != 0 || refs(t, s, bid(2)) != 0 {
		t.Fatal("blocks kept for snapshots of a dropped volume")
	}
	if list, _ := s.Snapshots(ctx, v.ID); len(list) != 0 {
		t.Fatal("snapshots survived their volume")
	}
	if _, err := s.SnapshotByID(ctx, first.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("snapshot of a dropped volume: %v", err)
	}
	if hist, _ := s.HistoryFiles(ctx, v.ID); len(hist) != 0 {
		t.Fatal("history survived its volume")
	}
	checkRefs(t, s)
}

// walkAt visits every entry of a snapshot's view.
func walkAt(t *testing.T, s meta.Store, at meta.View, dir int64, fn func(meta.Inode)) {
	t.Helper()
	kids, err := s.ChildrenAt(ctx, at, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range kids {
		fn(k)
		if k.Kind == meta.Dir {
			walkAt(t, s, at, k.ID, fn)
		}
	}
}

// snapshotsWhileWriting takes snapshots while writers update, move, delete
// and recreate files, then checks every snapshot reads whole and the
// references add up -- after each snapshot is deleted too.
func (x *suite) snapshotsWhileWriting(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	a := mustCreate(t, s, v, v.Root, "a", meta.Dir)
	b := mustCreate(t, s, v, v.Root, "b", meta.Dir)
	const writers, updates = 6, 25
	done := make(chan struct{})
	var snaps []meta.Snapshot
	var taker sync.WaitGroup
	taker.Add(1)
	go func() {
		defer taker.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			sn, err := s.TakeSnapshot(ctx, v.ID, "", true, time.Time{})
			if err != nil {
				t.Errorf("TakeSnapshot: %v", err)
				return
			}
			snaps = append(snaps, sn)
			if _, err := s.ChildrenAt(ctx, snaps[len(snaps)/2].View(), a.ID); err != nil {
				t.Errorf("ChildrenAt: %v", err)
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := s.Create(ctx, v.ID, a.ID, fmt.Sprintf("w%d", w), meta.File, 0o644)
			for i := 0; err == nil && i < updates; i++ {
				err = tryPublish(s, v, n, int64(i), named(fmt.Sprintf("w%d-%d", w, i)))
				switch {
				case err != nil:
				case i%7 == 6: // delete and recreate
					if err = s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{n.ID}}); err == nil {
						n, err = s.Create(ctx, v.ID, a.ID, fmt.Sprintf("w%d", w), meta.File, 0o644)
					}
				case i%4 == 3: // move to the other directory and back
					err = s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: n.ID, NewParent: b.ID, NewName: n.Name}})
					if err == nil {
						err = s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: n.ID, NewParent: a.ID, NewName: n.Name}})
					}
				}
			}
			if err != nil {
				t.Errorf("writer %d: %v", w, err)
			}
		}()
	}
	wg.Wait()
	close(done)
	taker.Wait()
	if len(snaps) < 2 {
		t.Fatalf("only %d snapshots taken", len(snaps))
	}
	t.Logf("%d snapshots taken while writing", len(snaps))
	checkRefs(t, s)
	for _, sn := range snaps {
		walkAt(t, s, sn.View(), v.Root, func(n meta.Inode) {
			ids, err := Decode(n.Content)
			if err != nil {
				t.Fatalf("snapshot %d, %s: %v", sn.ID, n.Name, err)
			}
			for _, id := range ids {
				if refs(t, s, id) == 0 {
					t.Fatalf("snapshot %d, %s: block %x not referenced", sn.ID, n.Name, id[:4])
				}
			}
		})
	}
	// Delete them in an order unrelated to age, checking as they go.
	for i := range snaps {
		err := s.DeleteSnapshot(ctx, snaps[(i*7)%len(snaps)].ID)
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // 7 may divide the count
			t.Fatal(err)
		}
		if i%5 == 0 {
			checkRefs(t, s)
		}
	}
	for _, sn := range snaps {
		if err := s.DeleteSnapshot(ctx, sn.ID); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	checkRefs(t, s)
	if hist, _ := s.HistoryFiles(ctx, v.ID); len(hist) != 0 {
		t.Fatalf("%d records kept with no snapshots", len(hist))
	}
	if c, _ := s.Counts(ctx); c.Referenced != writers {
		t.Fatalf("%d blocks referenced, want %d (each writer's last version)", c.Referenced, writers)
	}
}
