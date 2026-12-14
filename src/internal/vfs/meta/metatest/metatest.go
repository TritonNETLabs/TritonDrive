// Package metatest is the conformance suite every namespace driver (package
// meta) must pass: the semantics of volumes, the directory tree, content
// updates, block references, pins and released blocks, behaviour under
// concurrent use, volume snapshots (views, history, deletion, locks and
// restores), symbolic links and extended attributes, and a portable copy
// that opens with the SQLite driver.
//
// A driver's test calls Run with a function that opens a fresh, empty store.
package metatest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta/sqlitemeta"
)

// Opener opens a fresh, empty store for one test with the given options.
// The suite closes it.
type Opener func(t *testing.T, opts meta.Options) meta.Store

var ctx = context.Background()

// Run runs the suite.
func Run(t *testing.T, open Opener) {
	s := &suite{open: open}
	for name, fn := range map[string]func(*testing.T){
		"Volumes":                       s.volumes,
		"Inodes":                        s.inodes,
		"InodeIDsAreNeverReused":        s.idsNeverReused,
		"ContentAndQuota":               s.contentAndQuota,
		"BlockReferences":               s.blockReferences,
		"PinsAndDiscard":                s.pinsAndDiscard,
		"Delete":                        s.delete,
		"DeleteUndecodableContent":      s.deleteUndecodable,
		"Rename":                        s.rename,
		"DropVolume":                    s.dropVolume,
		"Snapshot":                      s.snapshot,
		"ClosedStore":                   s.closed,
		"ConcurrentTreeChanges":         s.concurrentTree,
		"ConcurrentContentUpdates":      s.concurrentContent,
		"VolumeSnapshotViews":           s.snapshotViews,
		"VolumeSnapshotDeletion":        s.snapshotDeletion,
		"VolumeSnapshotLocks":           s.snapshotLocks,
		"VolumeSnapshotRestore":         s.snapshotRestore,
		"DropVolumeWithSnapshots":       s.dropWithSnapshots,
		"SnapshotsWhileWriting":         s.snapshotsWhileWriting,
		"SymbolicLinks":                 s.symlinks,
		"ExtendedAttributes":            s.extendedAttributes,
		"LinksAndAttributesInSnapshots": s.linksAndAttributesInSnapshots,
		"ConcurrentXattrs":              s.concurrentXattrs,
		"HardLinks":                     s.hardLinks,
		"RenamingLinks":                 s.renamingLinks,
		"HardLinksInSnapshots":          s.hardLinksInSnapshots,
		"ConcurrentLinks":               s.concurrentLinks,
		"NamesUp":                       s.namesUp,
		"Owners":                        s.owners,
		"OwnersInSnapshots":             s.ownersInSnapshots,
		"ConcurrentOwners":              s.concurrentOwners,
		"LookupIgnoringCase":            s.lookupFold,
		"ReplacingContent":              s.replaceContent,
		"LiveCopies":                    s.liveCopies,
	} {
		t.Run(name, fn)
	}
}

type suite struct{ open Opener }

// Decode reads test content: a list of 32-byte block ids, then perhaps a
// few bytes more standing for the file's key, which name no block; "bad"
// fails.
func Decode(content []byte) ([]blockstore.BlockID, error) {
	if string(content) == "bad" {
		return nil, errors.New("undecodable")
	}
	var ids []blockstore.BlockID
	for i := 0; i+32 <= len(content); i += 32 {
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

func named(s string) blockstore.BlockID { return blockstore.Sum([]byte(s)) }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (s *suite) store(t *testing.T) (meta.Store, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)}
	st := s.open(t, meta.Options{BlocksOf: Decode, Now: c.now})
	t.Cleanup(func() { st.Close() })
	return st, c
}

func mustVolume(t *testing.T, s meta.Store, name string, quota int64) meta.Volume {
	t.Helper()
	v, err := s.CreateVolume(ctx, name, "standard", quota, "")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustCreate(t *testing.T, s meta.Store, v meta.Volume, parent int64, name string, kind meta.Kind) meta.Inode {
	t.Helper()
	n, err := s.Create(ctx, v.ID, parent, name, kind, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// publish gives file n the content ids, as a commit would.
func publish(t *testing.T, s meta.Store, v meta.Volume, n meta.Inode, size int64, ids ...blockstore.BlockID) {
	t.Helper()
	if err := tryPublish(s, v, n, size, ids...); err != nil {
		t.Fatal(err)
	}
}

func tryPublish(s meta.Store, v meta.Volume, n meta.Inode, size int64, ids ...blockstore.BlockID) error {
	cur, err := s.Get(ctx, n.ID)
	if err != nil {
		return err
	}
	old, _ := Decode(cur.Content)
	return s.Apply(ctx, meta.Change{Volume: v.ID,
		Content: &meta.ContentUpdate{Inode: n.ID, Old: cur.Content, Size: size, Content: content(ids...), MTime: time.Now()},
		Added:   ids, Removed: old})
}

func refs(t *testing.T, s meta.Store, id blockstore.BlockID) int64 {
	t.Helper()
	n, err := s.Refs(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func used(t *testing.T, s meta.Store, v meta.Volume) int64 {
	t.Helper()
	got, err := s.VolumeByID(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got.Used
}

func (x *suite) volumes(t *testing.T) {
	s, c := x.store(t)
	v, err := s.CreateVolume(ctx, "media", "standard", 1000, "")
	if err != nil || v.Root == 0 || v.Quota != 1000 || !v.Created.Equal(c.now()) {
		t.Fatalf("CreateVolume = %+v, %v", v, err)
	}
	if _, err := s.CreateVolume(ctx, "media", "mirror", 0, ""); !errors.Is(err, fs.ErrExist) {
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
	if v.Policy != meta.DefaultPolicy {
		t.Fatalf("new volume's policy = %+v", v.Policy)
	}
	p := meta.Policy{Hourly: 1, Daily: 2, Weekly: 3, Monthly: 4, LockDays: 5}
	if err := s.SetPolicy(ctx, v.ID, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VolumeByID(ctx, v.ID); got.Policy != p {
		t.Fatalf("policy = %+v", got.Policy)
	}
	if err := s.SetPolicy(ctx, 99, p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetPolicy on missing volume: %v", err)
	}
	if _, err := s.Volume(ctx, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing volume: %v", err)
	}
	if _, err := s.VolumeByID(ctx, 99); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing volume id: %v", err)
	}
	root, err := s.Get(ctx, v.Root)
	if err != nil || root.Kind != meta.Dir || root.Parent != 0 || root.Volume != v.ID {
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
	if v.Description != "" {
		t.Fatalf("new volume's description = %q", v.Description)
	}
	if err := s.SetDescription(ctx, v.ID, "Off-site copy\nof the photos"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VolumeByID(ctx, v.ID); got.Description != "Off-site copy\nof the photos" {
		t.Fatalf("description = %q", got.Description)
	}
	if err := s.SetDescription(ctx, 99, "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetDescription on missing volume: %v", err)
	}
	// Faster saves are off until turned on (ADR-0067).
	if v.FastSaves {
		t.Fatal("a new volume has faster saves")
	}
	if err := s.SetFastSaves(ctx, v.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VolumeByID(ctx, v.ID); !got.FastSaves {
		t.Fatal("faster saves did not turn on")
	}
	if err := s.SetFastSaves(ctx, v.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Volume(ctx, v.Name); got.FastSaves {
		t.Fatal("faster saves did not turn off")
	}
	if err := s.SetFastSaves(ctx, 99, true); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetFastSaves on missing volume: %v", err)
	}

	// Changing a volume after it is made (ADR-0052): its profile, and its
	// name, which another volume's or a taken one is not.
	if err := s.SetProfile(ctx, v.ID, "mirror"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VolumeByID(ctx, v.ID); got.Profile != "mirror" {
		t.Fatalf("profile = %q", got.Profile)
	}
	if err := s.SetProfile(ctx, 99, "mirror"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetProfile on missing volume: %v", err)
	}
	other, err := s.CreateVolume(ctx, "other", "standard", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RenameVolume(ctx, other.ID, v.Name); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("renaming to a taken name: %v", err)
	}
	if err := s.RenameVolume(ctx, other.ID, "renamed"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Volume(ctx, "renamed"); err != nil || got.ID != other.ID || got.Root != other.Root {
		t.Fatalf("the renamed volume = %+v, %v", got, err)
	}
	if _, err := s.Volume(ctx, "other"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the old name still finds it: %v", err)
	}
	if err := s.RenameVolume(ctx, 99, "ghost"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RenameVolume on missing volume: %v", err)
	}
	if err := s.RenameVolume(ctx, other.ID, "other"); err != nil {
		t.Fatal(err)
	}

	// A private volume's own key (ADR-0045).
	if v.Key != "" {
		t.Fatalf("a volume made without a key has %q", v.Key)
	}
	priv, err := s.CreateVolume(ctx, "private", "standard", 0, "local-0123")
	if err != nil || priv.Key != "local-0123" {
		t.Fatalf("CreateVolume with a key = %+v, %v", priv, err)
	}
	if got, _ := s.Volume(ctx, "private"); got.Key != "local-0123" {
		t.Fatalf("key read back = %q", got.Key)
	}
	if err := s.SetVolumeKey(ctx, priv.ID, "local-4567"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VolumeByID(ctx, priv.ID); got.Key != "local-4567" {
		t.Fatalf("key after SetVolumeKey = %q", got.Key)
	}
	if err := s.SetVolumeKey(ctx, priv.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.VolumeByID(ctx, priv.ID); got.Key != "" {
		t.Fatalf("key after clearing = %q", got.Key)
	}
	if err := s.SetVolumeKey(ctx, 99, "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetVolumeKey on missing volume: %v", err)
	}
}

func (x *suite) inodes(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	c.advance(time.Minute)
	dir := mustCreate(t, s, v, v.Root, "docs", meta.Dir)
	if root, _ := s.Get(ctx, v.Root); !root.MTime.Equal(c.now()) {
		t.Fatal("creating an entry did not touch the parent's mtime")
	}
	f := mustCreate(t, s, v, dir.ID, "a.txt", meta.File)
	mustCreate(t, s, v, dir.ID, "B.txt", meta.File)
	if _, err := s.Create(ctx, v.ID, dir.ID, "a.txt", meta.File, 0o644); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.Create(ctx, v.ID, f.ID, "x", meta.File, 0o644); !errors.Is(err, meta.ErrNotDir) {
		t.Fatalf("create under a file: %v", err)
	}
	if _, err := s.Create(ctx, v.ID, 999, "x", meta.File, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("create under a missing parent: %v", err)
	}
	other := mustVolume(t, s, "other", 0)
	if _, err := s.Create(ctx, other.ID, dir.ID, "x", meta.File, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("create under another volume's directory: %v", err)
	}

	got, err := s.Lookup(ctx, dir.ID, "a.txt")
	if err != nil || got.ID != f.ID || got.Kind != meta.File || got.Mode != 0o644 {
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

// idsNeverReused checks that a deleted inode's id -- even the newest one,
// even with its whole volume -- is never handed out again: NFS clients
// keep inode ids in file handles.
func (x *suite) idsNeverReused(t *testing.T) {
	s, _ := x.store(t)
	seen := map[int64]bool{}
	fresh := func(id int64) {
		t.Helper()
		if seen[id] {
			t.Fatalf("inode id %d handed out twice", id)
		}
		seen[id] = true
	}
	v := mustVolume(t, s, "v", 0)
	fresh(v.Root)
	for range 3 {
		n := mustCreate(t, s, v, v.Root, "f", meta.File)
		fresh(n.ID)
		if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{n.ID}}); err != nil {
			t.Fatal(err)
		}
	}
	w := mustVolume(t, s, "w", 0)
	fresh(w.Root)
	fresh(mustCreate(t, s, w, w.Root, "d", meta.Dir).ID)
	if err := s.Apply(ctx, meta.Change{Volume: w.ID, DropVolume: true}); err != nil {
		t.Fatal(err)
	}
	u := mustVolume(t, s, "u", 0)
	fresh(u.Root)
	fresh(mustCreate(t, s, u, u.Root, "f", meta.File).ID)
}

func (x *suite) contentAndQuota(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 100)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	publish(t, s, v, f, 60, bid(1), bid(2))
	if used(t, s, v) != 60 || refs(t, s, bid(1)) != 1 {
		t.Fatal("first version not accounted")
	}
	if files, err := s.VolumeFiles(ctx, v.ID); err != nil || len(files) != 1 || files[0].ID != f.ID {
		t.Fatalf("VolumeFiles = %+v, %v", files, err)
	}
	// Growing past the quota fails and changes nothing.
	cur, _ := s.Get(ctx, f.ID)
	err := s.Apply(ctx, meta.Change{Volume: v.ID,
		Content: &meta.ContentUpdate{Inode: f.ID, Old: cur.Content, Size: 101, Content: content(bid(3)), MTime: time.Now()},
		Added:   []blockstore.BlockID{bid(3)}, Removed: []blockstore.BlockID{bid(1), bid(2)}})
	if !errors.Is(err, meta.ErrQuota) {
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
	err = s.Apply(ctx, meta.Change{Volume: v.ID, Content: &meta.ContentUpdate{Inode: f.ID, Old: cur.Content, Size: 1, Content: content(bid(4)), MTime: time.Now()}})
	if !errors.Is(err, meta.ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	for name, u := range map[string]*meta.ContentUpdate{
		"missing inode": {Inode: 999},
		"directory":     {Inode: v.Root},
	} {
		if err := s.Apply(ctx, meta.Change{Volume: v.ID, Content: u}); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.Apply(ctx, meta.Change{Volume: 999, Content: &meta.ContentUpdate{Inode: f.ID, Old: content(bid(3)), Size: 1}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("content update in the wrong volume: %v", err)
	}
}

func (x *suite) blockReferences(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	a := mustCreate(t, s, v, v.Root, "a", meta.File)
	b := mustCreate(t, s, v, v.Root, "b", meta.File)
	if err := s.Pin(ctx, bid(1), c.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.Pin(ctx, bid(1), c.now().Add(time.Minute)) // never shortens a pin
	if counts, _ := s.Counts(ctx); counts != (meta.Counts{Pinned: 1}) {
		t.Fatalf("counts = %+v", counts)
	}
	publish(t, s, v, a, 1, bid(1))
	publish(t, s, v, b, 1, bid(1)) // two files share a block id
	if refs(t, s, bid(1)) != 2 {
		t.Fatal("shared block not counted twice")
	}
	if counts, _ := s.Counts(ctx); counts != (meta.Counts{Referenced: 1}) {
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
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Removed: []blockstore.BlockID{bid(99)}}); err != nil {
		t.Fatal(err)
	}

	c.advance(time.Minute)
	ids, err := s.Released(ctx, c.now(), 10)
	if err != nil || len(ids) != 1 || ids[0] != bid(1) {
		t.Fatalf("Released = %v, %v", ids, err)
	}
	if ids, _ := s.Released(ctx, c.now().Add(-time.Hour), 10); len(ids) != 0 {
		t.Fatal("released list ignores the cutoff")
	}
	if err := s.Forget(ctx, bid(1)); err != nil {
		t.Fatal(err)
	}
	if known, _ := s.Known(ctx, bid(1)); known {
		t.Fatal("forgotten block still known")
	}
}

func (x *suite) pinsAndDiscard(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	s.Pin(ctx, bid(1), c.now().Add(time.Minute))
	s.Pin(ctx, bid(2), c.now().Add(time.Hour))
	s.Pin(ctx, bid(3), c.now().Add(time.Hour))
	publish(t, s, v, f, 1, bid(3))
	s.Pin(ctx, bid(3), c.now().Add(time.Hour)) // a referenced block pinned again
	if err := s.Discard(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Discard(ctx, []blockstore.BlockID{bid(2), bid(3)}); err != nil {
		t.Fatal(err)
	}
	if refs(t, s, bid(3)) != 1 {
		t.Fatal("discard touched a referenced block")
	}
	if ids, _ := s.Released(ctx, c.now().Add(time.Second), 10); len(ids) != 1 || ids[0] != bid(2) {
		t.Fatalf("discarded block not released: %v", ids)
	}
	n, err := s.ExpirePins(ctx, c.now().Add(2*time.Minute))
	if err != nil || n != 1 {
		t.Fatalf("ExpirePins = %d, %v", n, err)
	}
	for id, want := range map[blockstore.BlockID]bool{bid(1): false, bid(2): true, bid(3): true, bid(4): false} {
		if got, err := s.Known(ctx, id); err != nil || got != want {
			t.Errorf("Known(%v) = %v, %v; want %v", id, got, err, want)
		}
	}
}

func (x *suite) delete(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	dir := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	sub := mustCreate(t, s, v, dir.ID, "sub", meta.Dir)
	f1 := mustCreate(t, s, v, dir.ID, "f1", meta.File)
	f2 := mustCreate(t, s, v, sub.ID, "f2", meta.File)
	mustCreate(t, s, v, sub.ID, "empty", meta.File)
	publish(t, s, v, f1, 10, bid(1), bid(2))
	publish(t, s, v, f2, 20, bid(2), bid(3))
	if used(t, s, v) != 30 || refs(t, s, bid(2)) != 2 {
		t.Fatal("setup")
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{dir.ID}, RequireEmpty: true}); !errors.Is(err, meta.ErrNotEmpty) {
		t.Fatalf("non-empty delete: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{999}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("delete missing: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{f1.ID}, RequireEmpty: true}); err != nil {
		t.Fatalf("a file is never non-empty: %v", err)
	}
	if used(t, s, v) != 20 || refs(t, s, bid(1)) != 0 || refs(t, s, bid(2)) != 1 {
		t.Fatal("file delete not accounted")
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{dir.ID}}); err != nil {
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

func (x *suite) deleteUndecodable(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Content: &meta.ContentUpdate{Inode: f.ID, Size: 1, Content: []byte("bad")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{f.ID}}); err == nil {
		t.Fatal("deleted a file whose blocks cannot be determined")
	}
	if _, err := s.Get(ctx, f.ID); err != nil {
		t.Fatal("failed delete removed the file")
	}
}

func (x *suite) rename(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	a := mustCreate(t, s, v, v.Root, "a", meta.Dir)
	ab := mustCreate(t, s, v, a.ID, "b", meta.Dir)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	g := mustCreate(t, s, v, v.Root, "g", meta.File)
	publish(t, s, v, g, 5, bid(7))

	c.advance(time.Minute)
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: f.ID, NewParent: ab.ID, NewName: "x"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lookup(ctx, ab.ID, "x"); err != nil || got.ID != f.ID {
		t.Fatalf("after rename: %+v, %v", got, err)
	}
	if root, _ := s.Get(ctx, v.Root); !root.MTime.Equal(c.now()) {
		t.Fatal("rename did not touch the old parent")
	}
	for _, target := range []int64{a.ID, ab.ID} {
		err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: a.ID, NewParent: target, NewName: "loop"}})
		if !errors.Is(err, meta.ErrCycle) {
			t.Fatalf("cycle into %d: %v", target, err)
		}
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: g.ID, NewParent: v.Root, NewName: "a"}}); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("clash: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: g.ID, NewParent: g.ID, NewName: "z"}}); !errors.Is(err, meta.ErrNotDir) {
		t.Fatalf("into a file: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: g.ID, NewParent: 999, NewName: "z"}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("into a missing directory: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: 999, NewParent: v.Root, NewName: "z"}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}
	// Replace x (f) with g: the delete runs first, and g's blocks survive.
	err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{f.ID}, RequireEmpty: true,
		Rename: &meta.RenameUpdate{Inode: g.ID, NewParent: ab.ID, NewName: "x"}})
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

func (x *suite) dropVolume(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	keep := mustVolume(t, s, "keep", 0)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	f := mustCreate(t, s, v, d.ID, "f", meta.File)
	k := mustCreate(t, s, keep, keep.Root, "k", meta.File)
	publish(t, s, v, f, 3, bid(1), bid(2))
	publish(t, s, keep, k, 3, bid(2))
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, DropVolume: true}); err != nil {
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

// snapshot checks the portable format: whatever the driver, its snapshot
// opens with the SQLite driver and holds the same namespace.
func (x *suite) snapshot(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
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
	c, err := sqlitemeta.Open(ctx, dst, meta.Options{BlocksOf: Decode})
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

func (x *suite) closed(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	s.Close()
	checks := map[string]error{}
	_, checks["CreateVolume"] = s.CreateVolume(ctx, "x", "p", 0, "")
	_, checks["Volumes"] = s.Volumes(ctx)
	checks["SetVolumeKey"] = s.SetVolumeKey(ctx, v.ID, "k")
	_, checks["Children"] = s.Children(ctx, v.Root)
	_, checks["Create"] = s.Create(ctx, v.ID, v.Root, "x", meta.File, 0)
	checks["Apply"] = s.Apply(ctx, meta.Change{Volume: v.ID})
	checks["Discard"] = s.Discard(ctx, []blockstore.BlockID{bid(1)})
	_, checks["ExpirePins"] = s.ExpirePins(ctx, time.Now())
	_, checks["Released"] = s.Released(ctx, time.Now(), 1)
	checks["SetQuota"] = s.SetQuota(ctx, v.ID, 1)
	checks["SetDescription"] = s.SetDescription(ctx, v.ID, "x")
	checks["SetFastSaves"] = s.SetFastSaves(ctx, v.ID, true)
	checks["SetAttr"] = s.SetAttr(ctx, v.Root, 0, time.Now())
	_, checks["Symlink"] = s.Symlink(ctx, v.ID, v.Root, "l", "t")
	_, checks["Link"] = s.Link(ctx, v.ID, v.Root, v.Root, "l")
	_, checks["Names"] = s.Names(ctx, v.Root)
	_, checks["CreateNew"] = s.CreateNew(ctx, v.ID, v.Root, "n", meta.New{Kind: meta.File})
	checks["SetOwner"] = s.SetOwner(ctx, v.Root, 1, 1)
	_, checks["SetACL"] = s.SetACL(ctx, v.Root, []byte("x"))
	_, checks["ACL"] = s.ACL(ctx, 1)
	_, checks["NamesAt"] = s.NamesAt(ctx, meta.View{Volume: v.ID, Gen: 1}, v.Root)
	checks["SetXattr"] = s.SetXattr(ctx, v.Root, "user.a", nil, meta.XattrAny)
	checks["RemoveXattr"] = s.RemoveXattr(ctx, v.Root, "user.a")
	_, checks["Refs"] = s.Refs(ctx, bid(1))
	_, checks["TakeSnapshot"] = s.TakeSnapshot(ctx, v.ID, "", false, time.Time{})
	_, checks["ChildrenAt"] = s.ChildrenAt(ctx, meta.View{Volume: v.ID, Gen: 1}, v.Root)
	for name, err := range checks {
		if err == nil {
			t.Errorf("%s on a closed store succeeded", name)
		}
	}
}

// concurrentTree has many writers create, fill and move files across
// shared directories while readers list them, then checks that the
// bookkeeping adds up exactly.
func (x *suite) concurrentTree(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	const dirs, writers, files = 6, 12, 15
	var dirIDs []int64
	for i := range dirs {
		dirIDs = append(dirIDs, mustCreate(t, s, v, v.Root, fmt.Sprintf("d%d", i), meta.Dir).ID)
	}
	shared := named("shared")
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := s.Children(ctx, dirIDs[(r+i)%dirs]); err != nil {
					t.Errorf("Children: %v", err)
					return
				}
				if _, err := s.Counts(ctx); err != nil {
					t.Errorf("Counts: %v", err)
					return
				}
			}
		}()
	}
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range files {
				name := fmt.Sprintf("w%d-f%d", w, i)
				n, err := s.Create(ctx, v.ID, dirIDs[(w+i)%dirs], name, meta.File, 0o644)
				if err != nil {
					t.Errorf("Create %s: %v", name, err)
					return
				}
				if err := tryPublish(s, v, n, 10, named(name), shared); err != nil {
					t.Errorf("publish %s: %v", name, err)
					return
				}
				if i%3 == 0 { // move every third file to another directory
					err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: n.ID, NewParent: dirIDs[(w+i+1)%dirs], NewName: name}})
					if err != nil {
						t.Errorf("rename %s: %v", name, err)
					}
				}
				if i%5 == 4 { // delete every fifth
					if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{n.ID}}); err != nil {
						t.Errorf("delete %s: %v", name, err)
					}
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	readers.Wait()

	live := 0
	for _, d := range dirIDs {
		kids, err := s.Children(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		live += len(kids)
	}
	want := writers * (files - files/5)
	if live != want {
		t.Fatalf("%d files left, want %d", live, want)
	}
	if got := used(t, s, v); got != int64(live*10) {
		t.Fatalf("used = %d, want %d", got, live*10)
	}
	if got := refs(t, s, shared); got != int64(live) {
		t.Fatalf("shared block has %d references, want %d", got, live)
	}
	counts, _ := s.Counts(ctx)
	if counts.Referenced != int64(live+1) || counts.Released != int64(writers*(files/5)) {
		t.Fatalf("counts = %+v, want %d referenced and %d released", counts, live+1, writers*(files/5))
	}
}

// concurrentContent has many writers update one file, each based on the
// version it read, retrying on ErrConflict. Exactly one version wins each
// round; at the end only the last version's block is referenced.
func (x *suite) concurrentContent(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	const writers, updates = 8, 10
	var wg sync.WaitGroup
	var mu sync.Mutex
	conflicts := 0
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range updates {
				id := named(fmt.Sprintf("w%d-u%d", w, i))
				for {
					err := tryPublish(s, v, f, int64(w*100+i), id)
					if errors.Is(err, meta.ErrConflict) {
						mu.Lock()
						conflicts++
						mu.Unlock()
						continue
					}
					if err != nil {
						t.Errorf("update: %v", err)
					}
					break
				}
			}
		}()
	}
	wg.Wait()
	final, err := s.Get(ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids, _ := Decode(final.Content)
	if len(ids) != 1 || refs(t, s, ids[0]) != 1 {
		t.Fatalf("final content %v not referenced exactly once", ids)
	}
	counts, _ := s.Counts(ctx)
	if counts.Referenced != 1 || counts.Released != writers*updates-1 {
		t.Fatalf("counts = %+v; every superseded version must be released exactly once", counts)
	}
	if used(t, s, v) != final.Size {
		t.Fatalf("used %d, file size %d", used(t, s, v), final.Size)
	}
	t.Logf("%d conflicts retried", conflicts)
}
