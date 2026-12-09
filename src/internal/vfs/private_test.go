package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// volumeKey returns a private volume's key made from seed.
func volumeKey(seed byte) keys.Wrapper {
	k, _ := keys.NewLocal("", bytes.Repeat([]byte{seed}, 32))
	return k
}

// privateVolume creates a private volume with key.
func (x *fixture) privateVolume(name string, key keys.Wrapper) *Volume {
	x.t.Helper()
	if _, err := x.fs.CreatePrivateVolume(ctx, name, "standard", 0, key); err != nil {
		x.t.Fatal(err)
	}
	v, err := x.fs.Volume(ctx, name)
	if err != nil {
		x.t.Fatal(err)
	}
	return v
}

// wrappedBy returns the KEK a file's live key is wrapped by.
func (x *fixture) wrappedBy(v *Volume, p string) string {
	x.t.Helper()
	n, err := v.lookup(ctx, "/"+p)
	if err != nil {
		x.t.Fatal(err)
	}
	var m crypto.FileMeta
	if err := m.UnmarshalBinary(n.Content); err != nil {
		x.t.Fatal(err)
	}
	return m.Key.KEK
}

// isLocked checks that err is the refusal of a locked volume, which every
// protocol takes for a refusal of access.
func isLocked(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrVolumeLocked) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("%s on a locked volume: %v", what, err)
	}
}

// TestPrivateVolume: a private volume's files' keys are wrapped by its own
// key. Locked, the volume refuses every read and change, through new and
// open handles alike, while its snapshots' schedule goes on and other
// volumes are untouched; a master key rotation leaves its files alone; a
// restart finds it locked, and only its key opens it.
func TestPrivateVolume(t *testing.T) {
	x := newFixture(t)
	vk := volumeKey(1)
	v := x.privateVolume("private", vk)
	plain := x.volume("plain", 0)
	a, b := pattern(2*tBlock+3, 1), pattern(100, 2)
	if err := v.WriteFile(ctx, "a", a, 0o644); err != nil {
		t.Fatal(err)
	}
	v.WriteFile(ctx, "b", b, 0o644)
	if _, err := x.fs.TakeSnapshot(ctx, "private", "before"); err != nil {
		t.Fatal(err)
	}
	a2 := pattern(tBlock, 3)
	v.WriteFile(ctx, "a", a2, 0o644)
	plain.WriteFile(ctx, "p", pattern(50, 4), 0o644)
	if got := x.wrappedBy(v, "a"); got != vk.ID() {
		t.Fatalf("a's key is wrapped by %s, want the volume's %s", got, vk.ID())
	}
	if got := x.wrappedBy(plain, "p"); got != "test" {
		t.Fatalf("p's key is wrapped by %s, want the master key", got)
	}
	if info, _ := v.Info(ctx); !info.Private || info.Locked {
		t.Fatalf("open private volume: %+v", info)
	}
	if info, _ := plain.Info(ctx); info.Private || info.Locked {
		t.Fatalf("plain volume: %+v", info)
	}
	if n, err := x.fs.StaleKeys(ctx); err != nil || n != 0 {
		t.Fatalf("the master key's stale keys: %d, %v", n, err)
	}

	reading, err := v.Open(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	writing, err := v.OpenFile(ctx, "w", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writing.Write([]byte("buffered, never committed")); err != nil {
		t.Fatal(err)
	}

	if err := x.fs.LockVolume(ctx, "private"); err != nil {
		t.Fatal(err)
	}
	if info, _ := v.Info(ctx); !info.Private || !info.Locked {
		t.Fatalf("locked private volume: %+v", info)
	}
	if _, open, _ := x.fs.VolumeKey(ctx, "private"); open {
		t.Fatal("VolumeKey says the locked volume is open")
	}
	_, err = v.Stat(ctx, "a")
	isLocked(t, "Stat", err)
	_, err = v.List(ctx, "/")
	isLocked(t, "List", err)
	_, err = v.ReadFile(ctx, "a")
	isLocked(t, "ReadFile", err)
	isLocked(t, "WriteFile", v.WriteFile(ctx, "c", []byte("x"), 0o644))
	isLocked(t, "Mkdir", v.Mkdir(ctx, "d", 0o755))
	isLocked(t, "Remove", v.Remove(ctx, "b"))
	_, err = reading.ReadAt(make([]byte, 10), 0)
	isLocked(t, "reading an open handle", err)
	_, err = writing.Write([]byte("more"))
	isLocked(t, "writing an open handle", err)
	isLocked(t, "committing buffered writes", writing.Close())
	reading.Close()
	if _, err := x.fs.Volume(ctx, "private"); err != nil {
		t.Fatalf("the volume's record: %v", err)
	}
	if _, err := x.fs.TakeSnapshot(ctx, "private", "while locked"); err != nil {
		t.Fatalf("a snapshot of the locked volume: %v", err)
	}
	if snaps, err := x.fs.Snapshots(ctx, "private"); err != nil || len(snaps) != 2 {
		t.Fatalf("its snapshots: %d, %v", len(snaps), err)
	}
	if got, err := plain.ReadFile(ctx, "p"); err != nil || !bytes.Equal(got, pattern(50, 4)) {
		t.Fatalf("the plain volume while the other is locked: %v", err)
	}

	// A master key rotation re-wraps only the plain volume's file.
	only := x.rotate("new", 8)
	if n, err := x.fs.RewrapKeys(ctx, nil); err != nil || n != 1 {
		t.Fatalf("RewrapKeys with the private volume locked = %d, %v", n, err)
	}
	if n, _ := x.fs.StaleKeys(ctx); n != 0 {
		t.Fatalf("after RewrapKeys: %d stale", n)
	}

	// A restart, with the new master key alone: still locked.
	x.reopenWith(only)
	v, _ = x.fs.Volume(ctx, "private")
	_, err = v.ReadFile(ctx, "a")
	isLocked(t, "ReadFile after a restart", err)
	if err := x.fs.OpenVolume(ctx, "private", volumeKey(2)); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("opened with another key: %v", err)
	}
	if err := x.fs.OpenVolume(ctx, "plain", vk); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("opened a volume that is not private: %v", err)
	}
	if err := x.fs.LockVolume(ctx, "plain"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("locked a volume that is not private: %v", err)
	}
	if err := x.fs.OpenVolume(ctx, "private", vk); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string][]byte{"a": a2, "b": b} {
		if got, err := v.ReadFile(ctx, p); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s after opening: %v", p, err)
		}
	}
	if _, err := v.Stat(ctx, "w"); err != nil {
		t.Fatalf("w, created before the lock: %v", err)
	}
	if got, _ := v.ReadFile(ctx, "w"); len(got) != 0 {
		t.Fatalf("w holds %q: the buffered writes were committed after the lock", got)
	}
	snaps, _ := x.fs.Snapshots(ctx, "private")
	i := slices.IndexFunc(snaps, func(s Snapshot) bool { return s.Name == "before" })
	if i < 0 {
		t.Fatalf("no snapshot before: %+v", snaps)
	}
	then, err := v.Snapshot(ctx, snaps[i].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := then.ReadFile(ctx, "a"); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("the snapshot's a: %v", err)
	}

	// Deleted, its key leaves the ring.
	if err := x.fs.DeleteVolume(ctx, "private"); err != nil {
		t.Fatal(err)
	}
	if x.opts.Keys.Has(vk.ID()) {
		t.Fatal("a deleted volume's key is still held")
	}
	if _, err := x.fs.CreatePrivateVolume(ctx, "x", "standard", 0, nil); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("a private volume without a key: %v", err)
	}
}

// TestVolumeKeyChange: a private volume's key is replaced, as when someone
// leaves it: its file versions, live and kept, are re-wrapped by the new
// key, and the old one retired, while writers go on. A restart in between
// opens with both keys.
func TestVolumeKeyChange(t *testing.T) {
	x := newFixture(t)
	old, next := volumeKey(1), volumeKey(2)
	v := x.privateVolume("v", old)
	plain := x.volume("plain", 0)
	plain.WriteFile(ctx, "p", pattern(10, 9), 0o644)
	for i := range 10 {
		v.WriteFile(ctx, fmt.Sprintf("f%d", i), pattern(tBlock+i, byte(i)), 0o644)
	}
	if _, err := x.fs.TakeSnapshot(ctx, "v", ""); err != nil {
		t.Fatal(err)
	}
	v.WriteFile(ctx, "f0", pattern(7, 70), 0o644) // the snapshot keeps f0's first version

	if err := x.fs.SwitchVolumeKey(ctx, "v", next); err != nil {
		t.Fatal(err)
	}
	if n, _ := x.fs.StaleVolumeKeys(ctx, "v"); n != 11 {
		t.Fatalf("after the switch: %d stale, want 10 live and 1 kept", n)
	}
	if n, _ := x.fs.StaleKeys(ctx); n != 0 {
		t.Fatalf("the master key sees %d stale", n)
	}
	if err := x.fs.RetireVolumeKey(ctx, "v", next.ID()); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("retired the key in use: %v", err)
	}

	// A restart before the re-wrap: both keys open it.
	x.reopenWith(x.opts.Keys)
	if err := x.fs.OpenVolume(ctx, "v", old); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("opened with the old key alone: %v", err)
	}
	if err := x.fs.OpenVolume(ctx, "v", next, old); err != nil {
		t.Fatal(err)
	}
	v, _ = x.fs.Volume(ctx, "v")
	plain, _ = x.fs.Volume(ctx, "plain")

	var stop atomic.Bool
	var wg sync.WaitGroup
	last := make([][]byte, 3)
	errs := make(chan error, len(last))
	for w := range last {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; !stop.Load(); round++ {
				data := pattern(tBlock+round%5, byte(w*17+round))
				if err := v.WriteFile(ctx, fmt.Sprintf("f%d", w+1), data, 0o644); err != nil {
					errs <- err
					return
				}
				last[w] = data
			}
		}()
	}
	n, err := x.fs.RewrapVolumeKeys(ctx, "v", nil)
	stale, serr := x.fs.StaleVolumeKeys(ctx, "v")
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a writer: %v", err)
	}
	if err != nil || n < 11-len(last) || serr != nil || stale != 0 {
		t.Fatalf("RewrapVolumeKeys = %d, %v; then %d stale, %v", n, err, stale, serr)
	}
	if got := x.wrappedBy(plain, "p"); got != "test" {
		t.Fatalf("the plain volume's file was re-wrapped by %s", got)
	}
	if err := x.fs.RetireVolumeKey(ctx, "v", old.ID()); err != nil {
		t.Fatal(err)
	}
	if x.opts.Keys.Has(old.ID()) {
		t.Fatal("the old key is still held")
	}

	// The new key alone opens everything.
	x.reopenWith(x.opts.Keys)
	if err := x.fs.OpenVolume(ctx, "v", next); err != nil {
		t.Fatal(err)
	}
	v, _ = x.fs.Volume(ctx, "v")
	for w, want := range last {
		if got, err := v.ReadFile(ctx, fmt.Sprintf("f%d", w+1)); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("f%d with the new key alone: %v", w+1, err)
		}
	}
	snaps, _ := x.fs.Snapshots(ctx, "v")
	then, _ := v.Snapshot(ctx, snaps[0].ID)
	if got, err := then.ReadFile(ctx, "f0"); err != nil || !bytes.Equal(got, pattern(tBlock, 0)) {
		t.Fatalf("the snapshot's f0 with the new key alone: %v", err)
	}
}

// TestMakeVolumePrivate: a volume made private after the fact has its
// files' keys re-wrapped from the master key to its own; a master key
// rotation meanwhile moves what is still under the old master key to the
// new one, without needing the volume's key.
func TestMakeVolumePrivate(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	for i := range 4 {
		v.WriteFile(ctx, fmt.Sprintf("f%d", i), pattern(tBlock, byte(i)), 0o644)
	}
	vk := volumeKey(3)
	if err := x.fs.SwitchVolumeKey(ctx, "v", vk); err != nil {
		t.Fatal(err)
	}
	if err := x.fs.SwitchVolumeKey(ctx, "v", nil); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("switched to no key: %v", err)
	}
	if info, _ := v.Info(ctx); !info.Private || info.Locked {
		t.Fatalf("made private: %+v", info)
	}
	x.rotate("new", 8)
	if n, err := x.fs.RewrapKeys(ctx, nil); err != nil || n != 4 {
		t.Fatalf("the master rotation's re-wrap = %d, %v", n, err)
	}
	if got := x.wrappedBy(v, "f0"); got != "new" {
		t.Fatalf("f0 wrapped by %s, want the new master key", got)
	}
	if err := x.fs.LockVolume(ctx, "v"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.fs.RewrapVolumeKeys(ctx, "v", nil); !errors.Is(err, ErrVolumeLocked) {
		t.Fatalf("re-wrapped a locked volume: %v", err)
	}
	if err := x.fs.OpenVolume(ctx, "v", vk); err != nil {
		t.Fatal(err)
	}
	if n, err := x.fs.RewrapVolumeKeys(ctx, "v", nil); err != nil || n != 4 {
		t.Fatalf("RewrapVolumeKeys = %d, %v", n, err)
	}
	if got := x.wrappedBy(v, "f3"); got != vk.ID() {
		t.Fatalf("f3 wrapped by %s, want the volume's key", got)
	}
	data, err := io.ReadAll(must(v.Open(ctx, "f2")))
	if err != nil || !bytes.Equal(data, pattern(tBlock, 2)) {
		t.Fatalf("f2: %v", err)
	}
}

func must(f *File, err error) *File {
	if err != nil {
		panic(err)
	}
	return f
}
