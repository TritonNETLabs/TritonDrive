package vfs

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
)

// Blocks a sync stores wait on the cache's disk before they go up, and
// those a later commit replaces never go up (ADR-0035).

// cachedFixture is a filesystem over a cache over the memory store, as a
// node has. When the test ends the cache uploads what waits, as a pool
// snapshot would, before the fixture checks every referenced block is
// stored.
func cachedFixture(t *testing.T, waitFor time.Duration) (*fixture, *cache.Cache) {
	var c *cache.Cache
	x := newFixture(t, func(o *Options) {
		var err error
		c, err = cache.New(cache.Options{Dir: t.TempDir(), MaxBytes: 1 << 20, WaitFor: waitFor,
			FlushRetryBase: time.Millisecond, FlushRetryMax: 10 * time.Millisecond}, o.Blocks)
		if err != nil {
			t.Fatal(err)
		}
		o.Blocks = c
		t.Cleanup(func() { c.Close() }) // after the fixture's own
	})
	t.Cleanup(func() {
		if err := c.Flush(ctx); err != nil {
			t.Error(err)
		}
	})
	return x, c
}

func (x *fixture) blocksOfFile(v *Volume, p string) []blockstore.BlockID {
	x.t.Helper()
	n, err := v.lookup(ctx, "/"+p)
	if err != nil {
		x.t.Fatal(err)
	}
	ids, err := blocksOf(n.Content)
	if err != nil {
		x.t.Fatal(err)
	}
	return ids
}

func TestSyncedBlocksReplacedNeverGoUp(t *testing.T) {
	x, c := cachedFixture(t, time.Hour)
	v := x.volume("v", 0)
	want := pattern(tBlock+tBlock/2, 4)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	// An NFS client's COMMITs, or fsyncs, as the first block fills.
	for _, end := range []int{tBlock / 3, 2 * tBlock / 3, len(want)} {
		start := int(f.Size())
		if _, err := f.WriteAt(want[start:end], int64(start)); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
	}
	// Block 0, once the handle has finished what it committed half written,
	// goes up at once; the tail waits.
	if x.store.putCount() != 1 {
		t.Fatalf("%d blocks went up before the file closed, want block 0", x.store.putCount())
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	final := x.blocksOfFile(v, "f")
	for _, id := range final {
		if !x.store.has(id) {
			t.Fatal("close returned before the file's blocks went up")
		}
	}
	if puts := x.store.putCount(); puts != len(final) {
		t.Fatalf("%d blocks went up for a file of %d", puts, len(final))
	}
	if st := c.Stats(); st.Canceled != 2 || st.HeldBlocks != 2 {
		t.Fatalf("canceled %d, held %d; want the two versions of block 0 replaced", st.Canceled, st.HeldBlocks)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

// A block a snapshot refers to is not let go, though the file replaced it.
func TestSnapshotsKeepSyncedBlocks(t *testing.T) {
	x, c := cachedFixture(t, time.Hour)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	f.Write(pattern(tBlock/2, 1))
	f.Sync()
	if _, err := x.fs.TakeSnapshot(ctx, "v", ""); err != nil {
		t.Fatal(err)
	}
	f.Write(pattern(tBlock/2, 2))
	f.Sync()
	f.Close()
	if st := c.Stats(); st.Canceled != 0 {
		t.Fatalf("canceled %d blocks; the snapshot needs them", st.Canceled)
	}
	// The cleanup's flush uploads the snapshot's block, and the fixture
	// checks it is stored.
}

// A handle reading the version a sync published reads it on, though a later
// commit replaced its block: held blocks stay readable.
func TestReplacedSyncedBlocksStayReadable(t *testing.T) {
	x, _ := cachedFixture(t, time.Hour)
	v := x.volume("v", 0)
	w := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	first := pattern(tBlock/2, 7)
	w.Write(first)
	w.Sync()
	r := mustOpen(t, v, "f", os.O_RDONLY)
	defer r.Close()
	w.Write(pattern(tBlock/2, 8))
	w.Sync()
	got := make([]byte, len(first))
	if _, err := r.ReadAt(got, 0); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("reading the replaced version: %v", err)
	}
	w.Close()
}

// An aborted handle's synced blocks are the file's: they go up in time.
func TestAbortedHandlesSyncedBlocksGoUp(t *testing.T) {
	x, _ := cachedFixture(t, 30*time.Millisecond)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	f.Write(pattern(2*tBlock, 3))
	f.Sync()
	f.Abort()
	ids := x.blocksOfFile(v, "f")
	deadline := time.Now().Add(10 * time.Second)
	for _, id := range ids {
		for !x.store.has(id) {
			if time.Now().After(deadline) {
				t.Fatal("a synced block never went up")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// Flush stores what syncs left waiting, keeping the handle open.
func TestFlushStoresWaitingBlocks(t *testing.T) {
	x, _ := cachedFixture(t, time.Hour)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	f.Write(pattern(3*tBlock-10, 5))
	f.Sync()
	if x.store.putCount() != 2 {
		t.Fatalf("%d blocks went up at the sync, want the two complete ones", x.store.putCount())
	}
	if err := f.FlushContext(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range x.blocksOfFile(v, "f") {
		if !x.store.has(id) {
			t.Fatal("flush returned before the file's blocks went up")
		}
	}
	f.Write([]byte("more"))
	f.Close()
}

// Random writes into a file: each sync rewrites a whole block, which waits,
// and versions a later sync replaces never go up -- the cost fio's random
// writes showed.
func TestRewrittenBlocksWait(t *testing.T) {
	x, c := cachedFixture(t, time.Hour)
	v := x.volume("v", 0)
	want := pattern(2*tBlock, 6)
	if err := v.WriteFile(ctx, "f", want, 0o644); err != nil {
		t.Fatal(err)
	}
	before := x.store.putCount()
	f := mustOpen(t, v, "f", os.O_RDWR)
	for i := range 5 {
		b := []byte{byte(i), byte(i + 1)}
		f.WriteAt(b, int64(10+i))
		copy(want[10+i:], b)
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
	}
	if puts := x.store.putCount() - before; puts != 0 {
		t.Fatalf("%d rewritten blocks went up before close", puts)
	}
	f.Close()
	if puts := x.store.putCount() - before; puts != 1 {
		t.Fatalf("%d blocks went up for one block rewritten five times", puts)
	}
	// With the write log, the five syncs are logged and the block stored
	// once, at close: no version is replaced (ADR-0054).
	canceled := uint64(4)
	if x.fs.wlog != nil {
		canceled = 0
	}
	if st := c.Stats(); st.Canceled != canceled {
		t.Fatalf("canceled %d, want %d", st.Canceled, canceled)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}
