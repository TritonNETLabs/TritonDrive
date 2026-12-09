package vfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

func TestOpenValidation(t *testing.T) {
	x := newFixture(t)
	good := x.opts
	for name, tweak := range map[string]func(*Options){
		"no meta path":  func(o *Options) { o.MetaPath = "" },
		"no blocks":     func(o *Options) { o.Blocks = nil },
		"no keys":       func(o *Options) { o.Keys = nil },
		"bad geometry":  func(o *Options) { o.Crypto.FrameSize = 3 },
		"unopenable db": func(o *Options) { o.MetaPath = filepath.Join(t.TempDir(), "missing", "x.db") },
	} {
		o := good
		o.MetaPath = filepath.Join(t.TempDir(), "m.db")
		tweak(&o)
		if f, err := Open(ctx, o); err == nil {
			f.Close()
			t.Errorf("%s: opened", name)
		}
	}
	// Defaults apply.
	if x.fs.opts.PinTTL != time.Hour || x.fs.opts.DeleteGrace != time.Hour || x.fs.opts.MaxDirtyBlocks != 8 {
		t.Fatalf("defaults: %+v", x.fs.opts)
	}
}

func TestVolumeLifecycle(t *testing.T) {
	pool := int64(-1)
	x := newFixture(t, func(o *Options) {
		o.Profiles = []string{"standard", "mirror"}
		o.FreeSpace = func(ctx context.Context, profile string) (int64, error) {
			if profile == "mirror" {
				return 0, errInjected
			}
			return pool, nil
		}
	})
	for name, call := range map[string]func() error{
		"bad name":       func() error { _, err := x.fs.CreateVolume(ctx, "-x", "standard", 0); return err },
		"slash in name":  func() error { _, err := x.fs.CreateVolume(ctx, "a/b", "standard", 0); return err },
		"long name":      func() error { _, err := x.fs.CreateVolume(ctx, strings.Repeat("a", 65), "standard", 0); return err },
		"negative quota": func() error { _, err := x.fs.CreateVolume(ctx, "a", "standard", -1); return err },
		"unknown prof":   func() error { _, err := x.fs.CreateVolume(ctx, "a", "nope", 0); return err },
		"no profile":     func() error { _, err := x.fs.CreateVolume(ctx, "a", "", 0); return err },
	} {
		if err := call(); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	info, err := x.fs.CreateVolume(ctx, "media", "standard", 1000)
	if err != nil || info.Free != 1000 || info.Used != 0 || info.Profile != "standard" {
		t.Fatalf("CreateVolume = %+v, %v", info, err)
	}
	if _, err := x.fs.CreateVolume(ctx, "media", "mirror", 0); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := x.fs.CreateVolume(ctx, "docs", "mirror", 0); err != nil {
		t.Fatal(err)
	}

	v, _ := x.fs.Volume(ctx, "media")
	if v.Name() != "media" || v.Profile() != "standard" {
		t.Fatal("volume accessors")
	}
	if err := v.WriteFile(ctx, "a", pattern(300, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	// Free is the smaller of the quota's remainder and the pool's space.
	for _, tc := range []struct {
		pool, want int64
	}{{-1, 700}, {5000, 700}, {100, 100}} {
		pool = tc.pool
		if got, _ := v.Info(ctx); got.Used != 300 || got.Free != tc.want {
			t.Errorf("pool %d: info = %+v, want free %d", tc.pool, got, tc.want)
		}
	}
	pool = -1
	vs, err := x.fs.Volumes(ctx)
	if err != nil || len(vs) != 2 || vs[0].Name != "docs" || vs[0].Free != -1 || vs[1].Used != 300 {
		t.Fatalf("Volumes = %+v, %v", vs, err)
	}
	if err := x.fs.SetQuota(ctx, "media", 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.Info(ctx); got.Free != -1 || got.Quota != 0 {
		t.Fatalf("after removing the quota: %+v", got)
	}
	if err := x.fs.SetQuota(ctx, "media", -5); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("negative quota: %v", err)
	}
	if err := x.fs.SetQuota(ctx, "nope", 5); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("quota on a missing volume: %v", err)
	}
	if _, err := x.fs.Volume(ctx, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing volume: %v", err)
	}

	referenced, _, _ := x.counts()
	if err := x.fs.DeleteVolume(ctx, "media"); err != nil {
		t.Fatal(err)
	}
	if err := x.fs.DeleteVolume(ctx, "media"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("second delete: %v", err)
	}
	if _, err := v.Info(ctx); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("info of a deleted volume: %v", err)
	}
	if r, _, rel := x.counts(); r != 0 || rel != referenced {
		t.Fatalf("delete left %d referenced, %d released (had %d)", r, rel, referenced)
	}
}

func TestNamespace(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	if err := v.MkdirAll(ctx, "/a/b/c", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := v.MkdirAll(ctx, "a/b", 0o750); err != nil {
		t.Fatal("MkdirAll of an existing path:", err)
	}
	if err := v.MkdirAll(ctx, "/", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := v.Mkdir(ctx, "a/x", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile(ctx, "a/file.txt", []byte("hello"), 0o640); err != nil {
		t.Fatal(err)
	}

	e, err := v.Stat(ctx, "a/b/../file.txt")
	if err != nil || e.Name != "file.txt" || e.Size != 5 || e.IsDir || e.Mode != 0o640 {
		t.Fatalf("Stat = %+v, %v", e, err)
	}
	if fi := e.FileInfo(); fi.Name() != "file.txt" || fi.Size() != 5 || fi.IsDir() || fi.Mode() != 0o640 || fi.Sys() != nil || !fi.ModTime().Equal(e.ModTime) {
		t.Fatalf("FileInfo = %+v", fi)
	}
	root, err := v.Stat(ctx, "../..")
	if err != nil || root.Name != "/" || !root.IsDir || root.Mode != fs.ModeDir|0o755 {
		t.Fatalf("root = %+v, %v", root, err)
	}
	if d, _ := v.Stat(ctx, "a/b"); !d.IsDir || d.Mode.Perm() != 0o750 || d.Size != 0 {
		t.Fatalf("dir = %+v", d)
	}
	list, err := v.List(ctx, "a")
	if err != nil || len(list) != 3 || list[0].Name != "b" || list[1].Name != "file.txt" || list[2].Name != "x" {
		t.Fatalf("List = %+v, %v", list, err)
	}

	// Errors, each wrapped in a PathError that os.Is* understands.
	notExist := []error{}
	_, err = v.Stat(ctx, "missing")
	notExist = append(notExist, err)
	_, err = v.List(ctx, "missing")
	notExist = append(notExist, err)
	notExist = append(notExist, v.Mkdir(ctx, "missing/x", 0o755), v.Remove(ctx, "missing"),
		v.Rename(ctx, "missing", "y"), v.Rename(ctx, "a/file.txt", "missing/y"),
		v.Chmod(ctx, "missing", 0), v.Chtimes(ctx, "missing", time.Now()))
	_, err = v.Open(ctx, "missing")
	notExist = append(notExist, err)
	for i, err := range notExist {
		var pe *fs.PathError
		if !os.IsNotExist(err) || !errors.As(err, &pe) {
			t.Errorf("not-exist case %d: %v", i, err)
		}
	}
	if err := v.Mkdir(ctx, "a/b", 0o755); !os.IsExist(err) {
		t.Fatalf("Mkdir existing: %v", err)
	}
	if _, err := v.List(ctx, "a/file.txt"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("List of a file: %v", err)
	}
	if _, err := v.Stat(ctx, "a/file.txt/x"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("path through a file: %v", err)
	}
	if err := v.Mkdir(ctx, "a/file.txt/x", 0o755); !errors.Is(err, ErrNotDir) {
		t.Fatalf("Mkdir under a file: %v", err)
	}
	if err := v.MkdirAll(ctx, "a/file.txt/x", 0o755); !errors.Is(err, ErrNotDir) {
		t.Fatalf("MkdirAll through a file: %v", err)
	}
	for _, bad := range []string{"a/\x00", "a/" + strings.Repeat("n", 256)} {
		if err := v.Mkdir(ctx, bad, 0o755); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Mkdir(%q): %v", bad, err)
		}
		if err := v.MkdirAll(ctx, bad, 0o755); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("MkdirAll(%q): %v", bad, err)
		}
	}
	for name, err := range map[string]error{
		"mkdir root":  v.Mkdir(ctx, "/", 0o755),
		"remove root": v.Remove(ctx, ""),
		"rename root": v.Rename(ctx, "/", "x"),
		"onto root":   v.Rename(ctx, "a", "/"),
	} {
		if !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	nul := []error{v.Remove(ctx, "\x00"), v.RemoveAll(ctx, "\x00"), v.Chmod(ctx, "\x00", 0), v.Chtimes(ctx, "\x00", time.Now()),
		v.Rename(ctx, "\x00", "a"), v.Rename(ctx, "a", "\x00")}
	_, err = v.Stat(ctx, "\x00")
	nul = append(nul, err)
	_, err = v.List(ctx, "\x00")
	nul = append(nul, err)
	_, err = v.OpenFile(ctx, "\x00", os.O_RDONLY, 0)
	nul = append(nul, err)
	for i, err := range nul {
		if !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("NUL case %d: %v", i, err)
		}
	}

	// Attributes.
	mt := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := v.Chmod(ctx, "a/file.txt", 0o600|fs.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	if err := v.Chtimes(ctx, "a/file.txt", mt); err != nil {
		t.Fatal(err)
	}
	if e, _ := v.Stat(ctx, "a/file.txt"); e.Mode != 0o600 || !e.ModTime.Equal(mt) {
		t.Fatalf("after chmod/chtimes: %+v", e)
	}

	// Remove: files and empty directories only.
	if err := v.Remove(ctx, "a"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Remove non-empty: %v", err)
	}
	if err := v.Remove(ctx, "a/x"); err != nil {
		t.Fatal(err)
	}
	if err := v.Remove(ctx, "a/file.txt"); err != nil {
		t.Fatal(err)
	}
	if err := v.RemoveAll(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := v.RemoveAll(ctx, "a"); err != nil {
		t.Fatal("RemoveAll of a missing path:", err)
	}
	if err := v.RemoveAll(ctx, "zzz/\x01"); err != nil {
		t.Fatal(err)
	}
	if list, _ := v.List(ctx, "/"); len(list) != 0 {
		t.Fatalf("left behind: %+v", list)
	}
	if _, _, rel := x.counts(); rel == 0 {
		t.Fatal("removing a file released nothing")
	}
}

func TestRemoveAllRoot(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	if err := v.RemoveAll(ctx, "/"); err != nil {
		t.Fatal("emptying an empty volume:", err)
	}
	v.MkdirAll(ctx, "a/b", 0o755)
	v.WriteFile(ctx, "a/b/f", pattern(500, 3), 0o644)
	v.WriteFile(ctx, "g", pattern(10, 4), 0o644)
	if err := v.RemoveAll(ctx, "/"); err != nil {
		t.Fatal(err)
	}
	if list, _ := v.List(ctx, ""); len(list) != 0 {
		t.Fatalf("left behind: %+v", list)
	}
	if info, _ := v.Info(ctx); info.Used != 0 {
		t.Fatalf("usage after emptying: %+v", info)
	}
	if _, err := v.Stat(ctx, "/"); err != nil {
		t.Fatal("root removed:", err)
	}
}

func TestRename(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "d1/sub", 0o755)
	v.MkdirAll(ctx, "d2", 0o755)
	v.MkdirAll(ctx, "full/x", 0o755)
	v.WriteFile(ctx, "f1", []byte("one"), 0o644)
	v.WriteFile(ctx, "f2", []byte("two"), 0o644)

	if err := v.Rename(ctx, "f1", "f1"); err != nil {
		t.Fatal("rename to itself:", err)
	}
	if err := v.Rename(ctx, "f1", "/d1/../f1"); err != nil {
		t.Fatal("rename to an equivalent path:", err)
	}
	if err := v.Rename(ctx, "f1", "d1/sub/moved"); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.ReadFile(ctx, "d1/sub/moved"); string(got) != "one" {
		t.Fatalf("moved content %q", got)
	}
	// Replace a file: the old one's blocks are released.
	_, _, before := x.counts()
	if err := v.Rename(ctx, "f2", "d1/sub/moved"); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.ReadFile(ctx, "d1/sub/moved"); string(got) != "two" {
		t.Fatalf("replaced content %q", got)
	}
	if _, _, after := x.counts(); after <= before {
		t.Fatal("replaced file's blocks not released")
	}
	if info, _ := v.Info(ctx); info.Used != 3 {
		t.Fatalf("usage after replace: %d", info.Used)
	}
	// Directories.
	if err := v.Rename(ctx, "d1", "d2"); err != nil {
		t.Fatal("replace an empty directory:", err)
	}
	if err := v.Rename(ctx, "d2", "full"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("replace a non-empty directory: %v", err)
	}
	if err := v.Rename(ctx, "d2", "d2/sub/inside"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("directory below itself: %v", err)
	}
	if err := v.Rename(ctx, "d2", "d2/sub/moved/x"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("into a file: %v", err)
	}
	if err := v.Rename(ctx, "d2", "d2/sub/moved"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("directory over a file: %v", err)
	}
	if err := v.Rename(ctx, "d2/sub/moved", "full"); !errors.Is(err, ErrIsDir) {
		t.Fatalf("file over a directory: %v", err)
	}
	if err := v.Rename(ctx, "d2/sub/moved", "full/x/.."); !errors.Is(err, ErrIsDir) {
		t.Fatalf("file over a directory via ..: %v", err)
	}
	if list, _ := v.List(ctx, "/"); len(list) != 2 {
		t.Fatalf("root = %+v", list)
	}
}

// TestPathOf finds entries by id: ids survive renames, PathOf follows
// them, and a deleted entry or another volume's id is not found.
func TestPathOf(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	other := x.volume("other", 0)
	v.MkdirAll(ctx, "a/b", 0o755)
	v.WriteFile(ctx, "a/b/f.txt", []byte("x"), 0o644)
	f, _ := v.Stat(ctx, "a/b/f.txt")
	root, _ := v.Stat(ctx, "/")
	if f.ID == 0 || root.ID == 0 || f.ID == root.ID {
		t.Fatalf("ids: file %d, root %d", f.ID, root.ID)
	}
	for id, want := range map[int64]string{f.ID: "/a/b/f.txt", root.ID: "/"} {
		if got, err := v.PathOf(ctx, id); err != nil || got != want {
			t.Fatalf("PathOf(%d) = %q, %v; want %q", id, got, err, want)
		}
	}
	if err := v.Rename(ctx, "a/b", "c"); err != nil {
		t.Fatal(err)
	}
	if got, err := v.PathOf(ctx, f.ID); err != nil || got != "/c/f.txt" {
		t.Fatalf("after rename PathOf = %q, %v", got, err)
	}
	if list, _ := v.List(ctx, "c"); len(list) != 1 || list[0].ID != f.ID {
		t.Fatalf("List ids = %+v", list)
	}
	if _, err := other.PathOf(ctx, f.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("another volume's id: %v", err)
	}
	v.Remove(ctx, "c/f.txt")
	if _, err := v.PathOf(ctx, f.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted id: %v", err)
	}
	if _, err := v.PathOf(ctx, 1<<40); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestPurgeAndReconcile(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.DeleteGrace = time.Hour; o.PinTTL = 10 * time.Minute })
	v := x.volume("v", 0)
	v.WriteFile(ctx, "keep", pattern(400, 1), 0o644)
	v.WriteFile(ctx, "gone", pattern(400, 2), 0o644)
	v.Remove(ctx, "gone")
	_, _, released := x.counts()
	if released != 3 {
		t.Fatalf("released %d blocks, want 3", released)
	}
	n, err := x.fs.Purge(ctx)
	if err != nil || n != 0 {
		t.Fatalf("Purge inside the grace period deleted %d: %v", n, err)
	}
	x.store.deleteErr = errInjected
	x.clock.advance(2 * time.Hour)
	if _, err := x.fs.Purge(ctx); !errors.Is(err, errInjected) {
		t.Fatalf("Purge with failing deletes: %v", err)
	}
	x.store.deleteErr = nil
	if n, err := x.fs.Purge(ctx); err != nil || n != 3 {
		t.Fatalf("Purge = %d, %v", n, err)
	}
	if _, _, rel := x.counts(); rel != 0 || len(x.store.ids()) != 3 {
		t.Fatalf("after purge: released %d, stored %d", rel, len(x.store.ids()))
	}

	// An orphan (stored, never pinned) and a stale pin (a crashed commit).
	orphan := blockstore.Sum([]byte("orphan"))
	x.store.Put(ctx, orphan, []byte("orphan"))
	stale := blockstore.Sum([]byte("stale"))
	x.fs.pin(ctx, stale)
	x.store.Put(ctx, stale, []byte("stale"))
	fresh := blockstore.Sum([]byte("fresh"))
	x.clock.advance(time.Hour)
	x.fs.pin(ctx, fresh)
	x.store.Put(ctx, fresh, []byte("fresh"))

	x.store.listErr = errInjected
	if _, err := x.fs.Reconcile(ctx, x.store.list); !errors.Is(err, errInjected) {
		t.Fatalf("Reconcile with a failing list: %v", err)
	}
	x.store.listErr = nil
	x.store.deleteErr = errInjected
	if _, err := x.fs.Reconcile(ctx, x.store.list); !errors.Is(err, errInjected) {
		t.Fatalf("Reconcile with failing deletes: %v", err)
	}
	x.store.deleteErr = nil
	r, err := x.fs.Reconcile(ctx, x.store.list)
	if err != nil || r.Deleted != 2 || r.Checked != 6 {
		t.Fatalf("Reconcile = %+v, %v", r, err)
	}
	if x.store.has(orphan) || x.store.has(stale) || !x.store.has(fresh) {
		t.Fatal("reconcile deleted the wrong blocks")
	}
	if got, _ := v.ReadFile(ctx, "keep"); string(got) != string(pattern(400, 1)) {
		t.Fatal("reconcile damaged a live file")
	}
	x.fs.meta.Discard(ctx, []blockstore.BlockID{fresh}) // tidy for the invariant check
}

func TestSnapshotTo(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(250, 9), 0o644)
	dst := filepath.Join(t.TempDir(), "snap.db")
	if err := x.fs.SnapshotTo(ctx, dst); err != nil {
		t.Fatal(err)
	}
	// The snapshot is a complete namespace: open a second filesystem on it
	// over the same blocks.
	o := x.opts
	o.MetaPath = dst
	g, err := Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	w, err := g.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := w.ReadFile(ctx, "f"); err != nil || string(got) != string(pattern(250, 9)) {
		t.Fatalf("snapshot read = %v", err)
	}
	if x.fs.Stats().BlocksWritten == 0 {
		t.Fatal("no Layer 2 stats")
	}
}

func TestMapErr(t *testing.T) {
	for in, want := range map[error]error{
		meta.ErrCycle:          fs.ErrInvalid,
		blockstore.ErrNoSpace:  ErrNoSpace,
		meta.ErrQuota:          ErrNoSpace,
		crypto.ErrAuth:         crypto.ErrAuth,
		context.Canceled:       context.Canceled,
		meta.ErrNotEmpty:       ErrNotEmpty,
		meta.ErrNotDir:         ErrNotDir,
		meta.ErrExist:          fs.ErrExist,
		meta.ErrNotExist:       fs.ErrNotExist,
		errors.New("whatever"): nil,
	} {
		got := mapErr(in)
		if want != nil && !errors.Is(got, want) {
			t.Errorf("mapErr(%v) = %v, want %v", in, got, want)
		}
	}
	if mapErr(nil) != nil {
		t.Fatal("mapErr(nil)")
	}
}
