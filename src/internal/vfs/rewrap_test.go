package vfs

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// rotate adds a new master key to x's ring and makes it current, as a
// rotation's switch does, and returns a ring with only that key.
func (x *fixture) rotate(id string, seed byte) *keys.Ring {
	x.t.Helper()
	k, _ := keys.NewLocal(id, bytes.Repeat([]byte{seed}, 32))
	if err := x.opts.Keys.Add(k); err != nil {
		x.t.Fatal(err)
	}
	if err := x.fs.SwitchKey(func() error { return x.opts.Keys.SetCurrent(id) }); err != nil {
		x.t.Fatal(err)
	}
	only, _ := keys.NewRing(k)
	return only
}

// reopenWith closes x's filesystem and opens it again on the same metadata
// and blocks, with ring.
func (x *fixture) reopenWith(ring *keys.Ring) {
	x.t.Helper()
	if err := x.fs.Close(); err != nil {
		x.t.Fatal(err)
	}
	x.opts.Keys = ring
	f, err := Open(ctx, x.opts)
	if err != nil {
		x.t.Fatal(err)
	}
	x.fs = f
}

// TestRewrapKeys: after a switch to a new master key, RewrapKeys re-wraps
// the data key of every file version -- live, and kept for a snapshot --
// without touching a block; then the old master key is not needed to read
// any of them.
func TestRewrapKeys(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	a, b := pattern(3*tBlock+10, 1), pattern(100, 2)
	v.WriteFile(ctx, "a", a, 0o644)
	v.WriteFile(ctx, "b", b, 0o644)
	v.WriteFile(ctx, "empty", nil, 0o644)
	s, err := x.fs.TakeSnapshot(ctx, "v", "before")
	if err != nil {
		t.Fatal(err)
	}
	a2 := pattern(tBlock, 3)
	v.WriteFile(ctx, "a", a2, 0o644) // the snapshot keeps a's first version
	if n, err := x.fs.StaleKeys(ctx); err != nil || n != 0 {
		t.Fatalf("before a rotation: %d stale, %v", n, err)
	}

	only := x.rotate("new", 8)
	if n, _ := x.fs.StaleKeys(ctx); n != 3 {
		t.Fatalf("after the switch: %d stale, want a, a kept and b", n)
	}
	x.store.mu.Lock()
	blocks, puts := len(x.store.data), x.store.puts
	x.store.mu.Unlock()
	var progress []string
	n, err := x.fs.RewrapKeys(ctx, func(done, of int) { progress = append(progress, fmt.Sprintf("%d/%d", done, of)) })
	if err != nil || n != 3 || fmt.Sprint(progress) != "[1/3 2/3 3/3]" {
		t.Fatalf("RewrapKeys = %d, %v, progress %v", n, err, progress)
	}
	if n, _ := x.fs.StaleKeys(ctx); n != 0 {
		t.Fatalf("after RewrapKeys: %d stale", n)
	}
	x.store.mu.Lock()
	if len(x.store.data) != blocks || x.store.puts != puts {
		t.Errorf("blocks %d -> %d, puts %d -> %d: a rotation stores nothing", blocks, len(x.store.data), puts, x.store.puts)
	}
	x.store.mu.Unlock()
	if again, err := x.fs.RewrapKeys(ctx, nil); err != nil || again != 0 {
		t.Fatalf("RewrapKeys again = %d, %v", again, err)
	}

	// Without the old master key, everything reads.
	x.reopenWith(only)
	v, _ = x.fs.Volume(ctx, "v")
	for name, want := range map[string][]byte{"a": a2, "b": b, "empty": nil} {
		if got, err := v.ReadFile(ctx, name); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s with the new key only: %v", name, err)
		}
	}
	then, err := v.Snapshot(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := then.ReadFile(ctx, "a"); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("the snapshot's a with the new key only: %v", err)
	}
	// A restore copies what the snapshot kept, now under the new key.
	if _, err := v.Restore(sysCtx, s.ID, "/a", false); err != nil {
		t.Fatal(err)
	}
	if n, _ := x.fs.StaleKeys(ctx); n != 0 {
		t.Fatalf("after a restore: %d stale", n)
	}
}

// TestRewrapKeysWhileWriting: writers commit all the while a switch and the
// re-wrap run; once RewrapKeys returns, no version anywhere is left
// wrapped by the old master key, writers or not, and nothing a writer
// published was lost to it.
func TestRewrapKeysWhileWriting(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	for i := range 20 {
		v.WriteFile(ctx, fmt.Sprintf("f%d", i), pattern(tBlock+i, byte(i)), 0o644)
	}
	if _, err := x.fs.TakeSnapshot(ctx, "v", ""); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	last := make([][]byte, 4)
	errs := make(chan error, len(last))
	for w := range last {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; !stop.Load(); round++ {
				data := pattern(tBlock+round%7, byte(w*31+round))
				if err := v.WriteFile(ctx, fmt.Sprintf("f%d", w), data, 0o644); err != nil {
					errs <- err
					return
				}
				last[w] = data
			}
		}()
	}
	only := x.rotate("new", 8)
	_, err := x.fs.RewrapKeys(ctx, nil)
	stale, serr := x.fs.StaleKeys(ctx)
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a writer: %v", err)
	}
	if err != nil || serr != nil || stale != 0 {
		t.Fatalf("RewrapKeys: %v; then %d stale, %v", err, stale, serr)
	}
	x.reopenWith(only)
	v, _ = x.fs.Volume(ctx, "v")
	for w, want := range last {
		if got, err := v.ReadFile(ctx, fmt.Sprintf("f%d", w)); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("f%d with the new key only: %v", w, err)
		}
	}
}

// TestRewrapKeysCommitAcrossTheSwitch: a new file's first commit takes its
// file key before the switch and publishes after RewrapKeys has finished
// -- it was uploading meanwhile, and a file without content is not yet a
// version to re-wrap. It still publishes its key wrapped by the new master
// key.
func TestRewrapKeysCommitAcrossTheSwitch(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	f, err := v.Create(ctx, "new")
	if err != nil {
		t.Fatal(err)
	}
	uploading, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x.store.onPut = func() {
		once.Do(func() {
			close(uploading)
			<-release
		})
	}
	data := pattern(2*tBlock, 5)
	done := make(chan error, 1)
	go func() {
		if _, err := f.Write(data); err != nil {
			done <- err
			return
		}
		done <- f.Close()
	}()
	<-uploading
	only := x.rotate("new", 8)
	if n, err := x.fs.RewrapKeys(ctx, nil); err != nil || n != 0 {
		t.Fatalf("RewrapKeys = %d, %v", n, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n, _ := x.fs.StaleKeys(ctx); n != 0 {
		t.Fatalf("%d stale after the commit", n)
	}
	x.store.onPut = nil
	x.reopenWith(only)
	v, _ = x.fs.Volume(ctx, "v")
	if got, err := v.ReadFile(ctx, "new"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("new with the new key only: %v", err)
	}
}
