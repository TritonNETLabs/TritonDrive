package cache

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

var ctx = context.Background()

const blk = 1000 // block size used by most tests

func open(t *testing.T, dir string, below blockstore.BlockStore, mod func(*Options)) *Cache {
	t.Helper()
	o := Options{Dir: dir, MaxBytes: 100 * blk, FlushRetryBase: time.Millisecond, FlushRetryMax: 10 * time.Millisecond}
	if mod != nil {
		mod(&o)
	}
	c, err := New(o, below)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func writeBack(o *Options) { o.WritePolicy = WriteBack }

func block(seed uint64) (blockstore.BlockID, []byte) { return blockstoretest.NewBlock(seed, blk) }

func mustGet(t *testing.T, s blockstore.BlockStore, id blockstore.BlockID, want []byte) {
	t.Helper()
	got, err := s.Get(ctx, id, 0, -1)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get(%s): wrong bytes", id)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ---- Contract --------------------------------------------------------------

func TestContractWriteThrough(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return open(t, t.TempDir(), newFakeBelow(), nil)
	})
}

func TestContractWriteBack(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return open(t, t.TempDir(), newFakeBelow(), writeBack)
	})
}

func TestContractTinyCache(t *testing.T) {
	// Smaller than most suite blocks: constant eviction and write-through
	// fallback for blocks over the dirty cap.
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return open(t, t.TempDir(), newFakeBelow(), func(o *Options) {
			o.WritePolicy, o.MaxBytes, o.MaxDirtyBytes = WriteBack, 20_000, 10_000
		})
	})
}

// ---- Options ---------------------------------------------------------------

func TestOptionsValidation(t *testing.T) {
	dir := t.TempDir()
	below := newFakeBelow()
	cases := map[string]Options{
		"no dir":           {MaxBytes: 1},
		"no max":           {Dir: dir},
		"bad policy":       {Dir: dir, MaxBytes: 10, WritePolicy: "write-sometimes"},
		"dirty over max":   {Dir: dir, MaxBytes: 10, MaxDirtyBytes: 11},
		"negative dirty":   {Dir: dir, MaxBytes: 10, MaxDirtyBytes: -1},
		"negative workers": {Dir: dir, MaxBytes: 10, FlushWorkers: -1},
		"bad fraction":     {Dir: dir, MaxBytes: 10, ProtectedFraction: 1.5},
		"negative limit":   {Dir: dir, MaxBytes: 10, PrefetchLimit: -1},
	}
	for name, o := range cases {
		if c, err := New(o, below); err == nil {
			c.Close()
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(Options{Dir: dir, MaxBytes: 10}, nil); err == nil {
		t.Error("accepted a nil layer below")
	}
	c, err := New(Options{Dir: dir, MaxBytes: 1000}, below)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.opts.WritePolicy != WriteThrough || c.opts.MaxDirtyBytes != 250 || c.opts.FlushWorkers != 4 || c.opts.PrefetchLimit != 16 {
		t.Fatalf("defaults not applied: %+v", c.opts)
	}
}

// ---- Reads -----------------------------------------------------------------

func TestHitDoesNotGoBelow(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		mustGet(t, c, id, data)
	}
	if got, err := c.Get(ctx, id, 10, 20); err != nil || !bytes.Equal(got, data[10:30]) {
		t.Fatalf("range hit: %v", err)
	}
	if _, gets, _ := below.counts(); gets != 0 {
		t.Fatalf("%d Gets reached the layer below", gets)
	}
	if st := c.Stats(); st.Hits != 4 || st.Misses != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestMissFetchesWholeBlockOnce(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	below.store(id, data)

	got, err := c.Get(ctx, id, 100, 50)
	if err != nil || !bytes.Equal(got, data[100:150]) {
		t.Fatalf("range miss: %v", err)
	}
	mustGet(t, c, id, data)
	below.mu.Lock()
	gets, ranges := below.gets, below.getRanges
	below.mu.Unlock()
	if gets != 1 || ranges[0] != [2]int64{0, -1} {
		t.Fatalf("below saw %d Gets %v; want one whole-block Get", gets, ranges)
	}
	if st := c.Stats(); st.Misses != 1 || st.Hits != 1 || st.Blocks != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestConcurrentMissesFetchOnce(t *testing.T) {
	below := newFakeBelow()
	below.getDelay = 20 * time.Millisecond
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	below.store(id, data)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mustGet(t, c, id, data)
		}()
	}
	wg.Wait()
	if _, gets, _ := below.counts(); gets != 1 {
		t.Fatalf("10 concurrent misses made %d fetches, want 1", gets)
	}
}

func TestCorruptCachedCopyIsRefetched(t *testing.T) {
	for name, damage := range map[string]func(path string){
		"bit flip": func(path string) {
			b, _ := os.ReadFile(path)
			b[len(b)/2] ^= 0xff
			os.WriteFile(path, b, 0o600)
		},
		"truncated": func(path string) { os.Truncate(path, 10) },
		"deleted":   func(path string) { os.Remove(path) },
	} {
		t.Run(name, func(t *testing.T) {
			below := newFakeBelow()
			c := open(t, t.TempDir(), below, nil)
			id, data := block(1)
			if err := c.Put(ctx, id, data); err != nil {
				t.Fatal(err)
			}
			damage(c.blockPath(id))

			mustGet(t, c, id, data)
			if st := c.Stats(); st.CorruptDropped != 1 || st.Misses != 1 {
				t.Fatalf("stats = %+v", st)
			}
			// The fresh copy replaced the bad one.
			disk, err := os.ReadFile(c.blockPath(id))
			if err != nil || !bytes.Equal(disk, data) {
				t.Fatalf("cache file not repaired: %v", err)
			}
		})
	}
}

func TestBelowReturningWrongBytesIsRejected(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	below.store(id, data)
	below.set(func(f *fakeBelow) { f.lie = true })
	if _, err := c.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrCorrupt) {
		t.Fatalf("Get: %v", err)
	}
	if cached, _ := c.Contains(id); cached {
		t.Fatal("cached a block that failed verification")
	}
}

func TestStat(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	cachedID, cachedData := block(1)
	c.Put(ctx, cachedID, cachedData)
	belowID, belowData := blockstoretest.NewBlock(2, 777)
	below.store(belowID, belowData)

	if info, err := c.Stat(ctx, cachedID); err != nil || info.Size != blk {
		t.Fatalf("Stat(cached) = %+v, %v", info, err)
	}
	if info, err := c.Stat(ctx, belowID); err != nil || info.Size != 777 {
		t.Fatalf("Stat(below only) = %+v, %v", info, err)
	}
}

// ---- Eviction --------------------------------------------------------------

func TestEvictionKeepsWithinMaxBytes(t *testing.T) {
	c := open(t, t.TempDir(), newFakeBelow(), func(o *Options) { o.MaxBytes = 10 * blk })
	var ids []blockstore.BlockID
	for i := 0; i < 15; i++ {
		id, data := block(uint64(i))
		if err := c.Put(ctx, id, data); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	st := c.Stats()
	if st.UsedBytes > 10*blk || st.Blocks != 10 || st.Evictions != 5 {
		t.Fatalf("stats = %+v", st)
	}
	c.discardPending() // files go in the background; wait for them
	for i, id := range ids {
		cached, _ := c.Contains(id)
		if want := i >= 5; cached != want {
			t.Fatalf("block %d cached = %v, want %v (oldest go first)", i, cached, want)
		}
		if _, err := os.Stat(c.blockPath(id)); (err == nil) != (i >= 5) {
			t.Fatalf("block %d file presence wrong: %v", i, err)
		}
	}
}

// An evicted block written again before its file is discarded keeps the new
// copy: here an unflushed write, whose loss would lose acknowledged data.
func TestEvictionNeverDeletesAReadmittedBlock(t *testing.T) {
	dir := t.TempDir()
	below := newFakeBelow()
	c := open(t, dir, below, func(o *Options) { o.MaxBytes = 10 * blk; o.WritePolicy = WriteBack })
	id, data := block(42)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// Evict it as the cache would, leaving the file for the discard worker.
	c.mu.Lock()
	c.removeLocked(c.entries[id])
	c.discards = append(c.discards, id)
	c.mu.Unlock()
	// It is written again (dirty) before the discard runs.
	below.Delete(ctx, id)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	c.discardPending()
	if _, err := os.Stat(c.blockPath(id)); err != nil {
		t.Fatalf("the discard deleted the new copy: %v", err)
	}
	mustGet(t, c, id, data)
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := below.Get(ctx, id, 0, -1); err != nil {
		t.Fatalf("the rewritten block never reached the layer below: %v", err)
	}
}

func TestRecentlyReadBlockSurvives(t *testing.T) {
	c := open(t, t.TempDir(), newFakeBelow(), func(o *Options) { o.MaxBytes = 5 * blk })
	first, firstData := block(0)
	c.Put(ctx, first, firstData)
	for i := 1; i < 5; i++ {
		id, data := block(uint64(i))
		c.Put(ctx, id, data)
	}
	mustGet(t, c, first, firstData) // now the most valuable block
	for i := 5; i < 9; i++ {
		id, data := block(uint64(i))
		c.Put(ctx, id, data)
	}
	if cached, _ := c.Contains(first); !cached {
		t.Fatal("recently read block was evicted before unread ones")
	}
}

func TestScanResistance(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) { o.MaxBytes = 10 * blk })

	// A working set, each block read twice: promoted to the protected segment.
	var hot []blockstore.BlockID
	for i := 0; i < 4; i++ {
		id, data := block(uint64(i))
		below.store(id, data)
		mustGet(t, c, id, data)
		mustGet(t, c, id, data)
		hot = append(hot, id)
	}
	// A large sequential scan, each block read once.
	for i := 100; i < 150; i++ {
		id, data := block(uint64(i))
		below.store(id, data)
		mustGet(t, c, id, data)
	}
	for i, id := range hot {
		if cached, _ := c.Contains(id); !cached {
			t.Fatalf("hot block %d flushed out by a scan", i)
		}
	}
	if c.Stats().UsedBytes > 10*blk {
		t.Fatal("over capacity")
	}
}

func TestProtectedSegmentIsBounded(t *testing.T) {
	c := open(t, t.TempDir(), newFakeBelow(), func(o *Options) {
		o.MaxBytes, o.ProtectedFraction = 10*blk, 0.5
	})
	for i := 0; i < 8; i++ {
		id, data := block(uint64(i))
		c.Put(ctx, id, data)
		mustGet(t, c, id, data) // promote every block
	}
	c.mu.Lock()
	prot := c.segBytes[protected]
	c.mu.Unlock()
	if prot > 5*blk {
		t.Fatalf("protected segment holds %d bytes, cap %d", prot, 5*blk)
	}
}

func TestBlockLargerThanCacheIsNotCached(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) { o.MaxBytes = 500 })
	id, data := block(1)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	if cached, _ := c.Contains(id); cached {
		t.Fatal("cached a block larger than the whole cache")
	}
	if !below.has(id) {
		t.Fatal("block not stored below")
	}
	mustGet(t, c, id, data)
}

// ---- Write-through -----------------------------------------------------------

func TestWriteThroughStoresBelowBeforeReturning(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	if err := c.Put(blockstore.WithProfile(ctx, "mirror"), id, data); err != nil {
		t.Fatal(err)
	}
	if !below.has(id) {
		t.Fatal("write-through returned before the block was below")
	}
	if below.profiles[0] != "mirror" {
		t.Fatalf("profile not passed down: %q", below.profiles[0])
	}
	if cached, dirty := c.Contains(id); !cached || dirty {
		t.Fatalf("cached=%v dirty=%v, want a clean entry", cached, dirty)
	}
}

func TestWriteThroughFailureCachesNothing(t *testing.T) {
	below := newFakeBelow()
	below.failAllPuts = true
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	if err := c.Put(ctx, id, data); !errors.Is(err, errInjected) {
		t.Fatalf("Put: %v", err)
	}
	if cached, _ := c.Contains(id); cached {
		t.Fatal("failed write was cached")
	}
}

func TestPutOfCachedBlockIsDeduplicated(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	c.Put(ctx, id, data)
	c.Put(ctx, id, data)
	if puts, _, _ := below.counts(); puts != 1 {
		t.Fatalf("%d Puts below, want 1", puts)
	}
}

// ---- Write-back --------------------------------------------------------------

func TestWriteBackAcknowledgesBeforeUpload(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	c := open(t, t.TempDir(), below, writeBack)

	id, data := block(1)
	if err := c.Put(blockstore.WithProfile(ctx, "archive"), id, data); err != nil {
		t.Fatal(err)
	}
	if cached, dirty := c.Contains(id); !cached || !dirty {
		t.Fatalf("cached=%v dirty=%v after write-back Put", cached, dirty)
	}
	if below.has(id) {
		t.Fatal("block below before the upload was released")
	}
	mustGet(t, c, id, data) // served from the dirty local copy

	release()
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if !below.has(id) {
		t.Fatal("Flush returned before the block was below")
	}
	if _, dirty := c.Contains(id); dirty {
		t.Fatal("entry still dirty after upload")
	}
	below.mu.Lock()
	profile := below.profiles[len(below.profiles)-1]
	below.mu.Unlock()
	if profile != "archive" {
		t.Fatalf("upload used profile %q, want archive", profile)
	}
	if st := c.Stats(); st.Flushed != 1 || st.DirtyBlocks != 0 || st.DirtyBytes != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestWriteBackBackpressure(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	c := open(t, t.TempDir(), below, func(o *Options) {
		o.WritePolicy, o.MaxDirtyBytes = WriteBack, 2*blk
	})
	for i := 0; i < 2; i++ {
		id, data := block(uint64(i))
		if err := c.Put(ctx, id, data); err != nil {
			t.Fatal(err)
		}
	}

	// The dirty budget is full: the next Put waits.
	id, data := block(99)
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := c.Put(short, id, data); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Put over the dirty budget: %v", err)
	}
	if cached, _ := c.Contains(id); cached {
		t.Fatal("a Put that gave up was cached")
	}

	done := make(chan error, 1)
	go func() { done <- c.Put(ctx, id, data) }()
	select {
	case err := <-done:
		t.Fatalf("Put returned (%v) while the budget was full", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("Put after uploads drained: %v", err)
	}
	if c.Stats().BackpressureWaits < 2 {
		t.Fatalf("BackpressureWaits = %d", c.Stats().BackpressureWaits)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBlockOverDirtyCapIsWrittenThrough(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) {
		o.WritePolicy, o.MaxDirtyBytes = WriteBack, blk/2
	})
	id, data := block(1)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	if !below.has(id) {
		t.Fatal("oversized block not written through")
	}
	if _, dirty := c.Contains(id); dirty {
		t.Fatal("written-through block marked dirty")
	}
}

func TestDirtyBlocksAreNeverEvicted(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	defer release()
	c := open(t, t.TempDir(), below, func(o *Options) {
		o.WritePolicy, o.MaxBytes, o.MaxDirtyBytes = WriteBack, 4*blk, 4*blk
	})
	var dirty []blockstore.BlockID
	for i := 0; i < 4; i++ {
		id, data := block(uint64(i))
		if err := c.Put(ctx, id, data); err != nil {
			t.Fatal(err)
		}
		dirty = append(dirty, id)
	}
	// Reads of other blocks want room; only clean entries may make it.
	for i := 10; i < 20; i++ {
		id, data := block(uint64(i))
		below.store(id, data)
		mustGet(t, c, id, data)
	}
	for i, id := range dirty {
		if cached, isDirty := c.Contains(id); !cached || !isDirty {
			t.Fatalf("dirty block %d evicted (cached=%v dirty=%v)", i, cached, isDirty)
		}
	}
}

func TestFlushRetriesFailedUploads(t *testing.T) {
	below := newFakeBelow()
	below.failPuts = 3
	c := open(t, t.TempDir(), below, writeBack)
	id, data := block(1)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if !below.has(id) {
		t.Fatal("block never uploaded")
	}
	if st := c.Stats(); st.FlushErrors < 3 || st.Flushed != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestFlushHonoursContext(t *testing.T) {
	below := newFakeBelow()
	below.failAllPuts = true
	c := open(t, t.TempDir(), below, writeBack)
	id, data := block(1)
	c.Put(ctx, id, data)
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := c.Flush(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Flush with a dead uplink: %v", err)
	}
}

func TestDeleteDirtyBlockBeforeUpload(t *testing.T) {
	below := newFakeBelow()
	below.failPuts = 1 // first upload fails; the retry is an hour away
	c := open(t, t.TempDir(), below, func(o *Options) {
		o.WritePolicy, o.FlushRetryBase, o.FlushRetryMax = WriteBack, time.Hour, time.Hour
	})
	id, data := block(1)
	c.Put(ctx, id, data)
	waitFor(t, "first upload attempt", func() bool { return c.Stats().FlushErrors == 1 })

	if err := c.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("Get after Delete: %v", err)
	}
	if st := c.Stats(); st.DirtyBlocks != 0 || st.DirtyBytes != 0 {
		t.Fatalf("dirty accounting after Delete: %+v", st)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if puts, _, _ := below.counts(); puts != 1 || below.has(id) {
		t.Fatalf("deleted block uploaded anyway (puts=%d)", puts)
	}
}

func TestDeleteDuringUploadDoesNotResurrect(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	started := make(chan blockstore.BlockID, 1)
	below.putStarted = started
	c := open(t, t.TempDir(), below, writeBack)
	id, data := block(1)
	c.Put(ctx, id, data)
	<-started // the upload is in flight, blocked at the gate

	deleted := make(chan error, 1)
	go func() { deleted <- c.Delete(ctx, id) }()
	select {
	case err := <-deleted:
		t.Fatalf("Delete returned (%v) while the upload was in flight", err)
	case <-time.After(30 * time.Millisecond):
	}
	release()
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if below.has(id) {
		t.Fatal("upload landed after the delete and resurrected the block")
	}
	if _, err := c.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("Get after Delete: %v", err)
	}
}

func TestCorruptDirtyBlockIsReported(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	defer release()
	started := make(chan blockstore.BlockID, 1)
	below.putStarted = started
	c := open(t, t.TempDir(), below, writeBack)
	id, data := block(1)
	c.Put(ctx, id, data)
	<-started // the upload has read the file and is parked at the gate
	path := c.blockPath(id)
	b, _ := os.ReadFile(path)
	b[0] ^= 1
	os.WriteFile(path, b, 0o600)

	if _, err := c.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrCorrupt) {
		t.Fatalf("Get of a damaged unflushed block: %v", err)
	}
	if c.Stats().LostDirty != 1 {
		t.Fatal("LostDirty not counted")
	}
}

// ---- Restart and recovery ------------------------------------------------------

func TestDirtyBlocksSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	dead := newFakeBelow()
	dead.failAllPuts = true
	c1, err := New(Options{Dir: dir, MaxBytes: 100 * blk, WritePolicy: WriteBack,
		FlushRetryBase: time.Hour, FlushRetryMax: time.Hour}, dead)
	if err != nil {
		t.Fatal(err)
	}
	var ids []blockstore.BlockID
	var datas [][]byte
	for i := 0; i < 3; i++ {
		id, data := block(uint64(i))
		if err := c1.Put(blockstore.WithProfile(ctx, "mirror"), id, data); err != nil {
			t.Fatal(err)
		}
		ids, datas = append(ids, id), append(datas, data)
	}
	if err := c1.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen against a working uplink, even as write-through: leftover dirty
	// blocks must still be uploaded, under the profile they were written with.
	// Uploads start the moment the cache opens, so hold them at a gate until
	// the recovered state has been checked.
	live := newFakeBelow()
	release := live.gatePuts()
	defer release()
	c2 := open(t, dir, live, nil)
	if st := c2.Stats(); st.DirtyBlocks != 3 || st.LostDirty != 0 {
		t.Fatalf("after reopen: %+v", st)
	}
	release()
	if err := c2.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if !live.has(id) {
			t.Fatalf("dirty block %d not uploaded after restart", i)
		}
		mustGet(t, c2, id, datas[i])
	}
	for _, p := range live.profiles {
		if p != "mirror" {
			t.Fatalf("recovered upload used profile %q", p)
		}
	}
}

func TestCleanBlocksSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	below := newFakeBelow()
	c1, _ := New(Options{Dir: dir, MaxBytes: 100 * blk}, below)
	id, data := block(1)
	c1.Put(ctx, id, data)
	c1.Close()

	c2 := open(t, dir, below, nil)
	mustGet(t, c2, id, data)
	if _, gets, _ := below.counts(); gets != 0 {
		t.Fatal("cached block refetched after restart")
	}
}

func TestRecencySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	below := newFakeBelow()
	limits := func(o *Options) { o.MaxBytes = 6 * blk }

	c1 := open(t, dir, below, limits)
	hot, hotData := block(0)
	below.store(hot, hotData)
	mustGet(t, c1, hot, hotData)
	mustGet(t, c1, hot, hotData) // protected
	c1.Close()

	c2 := open(t, dir, below, limits)
	for i := 1; i < 20; i++ {
		id, data := block(uint64(i))
		below.store(id, data)
		mustGet(t, c2, id, data)
	}
	if cached, _ := c2.Contains(hot); !cached {
		t.Fatal("protected block lost its standing across a restart")
	}
}

func TestRecoveryReconcilesFilesAndIndex(t *testing.T) {
	dir := t.TempDir()
	below := newFakeBelow()
	release := below.gatePuts()

	c1, _ := New(Options{Dir: dir, MaxBytes: 100 * blk, WritePolicy: WriteBack}, below)
	cleanID, cleanData := block(1)
	below.store(cleanID, cleanData)
	mustGet(t, c1, cleanID, cleanData) // clean entry
	lostID, lostData := block(2)
	c1.Put(ctx, lostID, lostData) // dirty entry, upload stuck at the gate
	c1.Close()
	release()

	// While stopped: a clean file vanishes, a dirty file vanishes, an
	// unindexed block file appears, plus junk and a half-written temp file.
	os.Remove(c1.blockPath(cleanID))
	os.Remove(c1.blockPath(lostID))
	adoptID, adoptData := block(3)
	adoptPath := c1.blockPath(adoptID)
	os.MkdirAll(filepath.Dir(adoptPath), 0o700)
	os.WriteFile(adoptPath, adoptData, 0o600)
	junk := filepath.Join(filepath.Dir(adoptPath), "not-a-block")
	os.WriteFile(junk, []byte("?"), 0o600)
	os.WriteFile(filepath.Join(dir, "tmp", "blk-123"), []byte("partial"), 0o600)

	c2 := open(t, dir, below, nil)
	if cached, _ := c2.Contains(cleanID); cached {
		t.Fatal("entry kept although its file is gone")
	}
	if cached, _ := c2.Contains(lostID); cached {
		t.Fatal("dirty entry kept although its file is gone")
	}
	if st := c2.Stats(); st.LostDirty != 1 {
		t.Fatalf("LostDirty = %d, want 1 (an acknowledged write was lost)", st.LostDirty)
	}
	if cached, dirty := c2.Contains(adoptID); !cached || dirty {
		t.Fatal("unindexed block file not adopted as clean")
	}
	mustGet(t, c2, adoptID, adoptData)
	if _, err := os.Stat(junk); !os.IsNotExist(err) {
		t.Fatal("junk file left in the cache")
	}
	if tmps, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(tmps) != 0 {
		t.Fatal("temp files left after recovery")
	}
}

func TestShrinkingMaxBytesEvictsOnOpen(t *testing.T) {
	dir := t.TempDir()
	below := newFakeBelow()
	c1, _ := New(Options{Dir: dir, MaxBytes: 100 * blk}, below)
	for i := 0; i < 10; i++ {
		id, data := block(uint64(i))
		c1.Put(ctx, id, data)
	}
	c1.Close()
	c2 := open(t, dir, below, func(o *Options) { o.MaxBytes = 3 * blk })
	if st := c2.Stats(); st.Blocks != 3 || st.UsedBytes != 3*blk {
		t.Fatalf("after reopening smaller: %+v", st)
	}
}

// ---- Lifecycle -------------------------------------------------------------------

func TestClosedCacheRejectsOperations(t *testing.T) {
	c, err := New(Options{Dir: t.TempDir(), MaxBytes: 100 * blk}, newFakeBelow())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	id, data := block(1)
	for name, err := range map[string]error{
		"Put":    c.Put(ctx, id, data),
		"Delete": c.Delete(ctx, id),
		"Flush":  c.Flush(ctx),
	} {
		if !errors.Is(err, ErrClosed) {
			t.Errorf("%s after Close: %v", name, err)
		}
	}
	if _, err := c.Get(ctx, id, 0, -1); !errors.Is(err, ErrClosed) {
		t.Errorf("Get after Close: %v", err)
	}
	if _, err := c.Stat(ctx, id); !errors.Is(err, ErrClosed) {
		t.Errorf("Stat after Close: %v", err)
	}
}

func TestCloseWakesWritersWaitingForBudget(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	defer release()
	c, _ := New(Options{Dir: t.TempDir(), MaxBytes: 100 * blk, WritePolicy: WriteBack, MaxDirtyBytes: blk}, below)
	id, data := block(1)
	c.Put(ctx, id, data)

	done := make(chan error, 1)
	go func() {
		id2, data2 := block(2)
		done <- c.Put(ctx, id2, data2)
	}()
	time.Sleep(20 * time.Millisecond)
	c.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("waiting Put returned %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close left a writer blocked")
	}
}

func TestBackoff(t *testing.T) {
	c := &Cache{opts: Options{FlushRetryBase: time.Second, FlushRetryMax: 10 * time.Second}}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i, w := range want {
		if got := c.backoff(i + 1); got != w {
			t.Errorf("backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
}

func TestBlockFilesAreSharded(t *testing.T) {
	c := open(t, t.TempDir(), newFakeBelow(), nil)
	id, data := block(1)
	c.Put(ctx, id, data)
	rel, _ := filepath.Rel(c.opts.Dir, c.blockPath(id))
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 || parts[0] != "blocks" || parts[1] != id.String()[:2] || parts[2] != id.String() {
		t.Fatalf("block stored at %s", rel)
	}
}

// ---- Gaps the first coverage review found ------------------------------------

func TestCorruptionFoundAtUploadTimeIsReported(t *testing.T) {
	below := newFakeBelow()
	below.failPuts = 1 // the first upload fails, so the file is read again later
	c := open(t, t.TempDir(), below, func(o *Options) {
		o.WritePolicy, o.FlushRetryBase, o.FlushRetryMax = WriteBack, 100*time.Millisecond, 100*time.Millisecond
	})
	id, data := block(1)
	c.Put(ctx, id, data)
	waitFor(t, "first upload attempt", func() bool { return c.Stats().FlushErrors == 1 })

	path := c.blockPath(id)
	b, _ := os.ReadFile(path)
	b[3] ^= 0xff
	os.WriteFile(path, b, 0o600)

	waitFor(t, "the retry to notice the damage", func() bool { return c.Stats().LostDirty == 1 })
	if cached, _ := c.Contains(id); cached {
		t.Fatal("damaged unflushed block still cached")
	}
	if below.has(id) {
		t.Fatal("damaged bytes were uploaded")
	}
	if st := c.Stats(); st.DirtyBytes != 0 || st.DirtyBlocks != 0 {
		t.Fatalf("dirty accounting after loss: %+v", st)
	}
}

func TestLocalDiskFailureDoesNotFailReadsOrWriteThrough(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	// Make every new cache file impossible to create.
	broken := filepath.Join(t.TempDir(), "not-a-directory")
	os.WriteFile(broken, nil, 0o600)
	c.tmpDir = broken

	id, data := block(1)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatalf("write-through Put failed because the cache disk did: %v", err)
	}
	if !below.has(id) {
		t.Fatal("block not stored below")
	}
	otherID, otherData := block(2)
	below.store(otherID, otherData)
	mustGet(t, c, otherID, otherData)
	if st := c.Stats(); st.AdmitErrors != 2 || st.Blocks != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestWriteBackFailsWhenLocalDiskFails(t *testing.T) {
	c := open(t, t.TempDir(), newFakeBelow(), writeBack)
	broken := filepath.Join(t.TempDir(), "not-a-directory")
	os.WriteFile(broken, nil, 0o600)
	c.tmpDir = broken
	id, data := block(1)
	if err := c.Put(ctx, id, data); err == nil {
		t.Fatal("write-back acknowledged a block it could not store locally")
	}
	if st := c.Stats(); st.DirtyBytes != 0 {
		t.Fatalf("dirty budget leaked: %+v", st)
	}
}

func TestDeleteWaitingForUploadHonoursContext(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	defer release()
	started := make(chan blockstore.BlockID, 1)
	below.putStarted = started
	c := open(t, t.TempDir(), below, writeBack)
	id, data := block(1)
	c.Put(ctx, id, data)
	<-started
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := c.Delete(short, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete while an upload is stuck: %v", err)
	}
}

func TestRangeHitReadsOnlyTheRange(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, id, 100, 50)
	if err != nil || !bytes.Equal(got, data[100:150]) {
		t.Fatalf("range = %v", err)
	}
	if st := c.Stats(); st.Hits != 1 || st.ReadBytes != 50 {
		t.Fatalf("after a range hit: %+v", st)
	}
	mustGet(t, c, id, data)
	if st := c.Stats(); st.Hits != 2 || st.ReadBytes != 50+blk {
		t.Fatalf("after a whole hit: %+v", st)
	}
	if _, err := c.Get(ctx, id, blk-10, 20); !errors.Is(err, blockstore.ErrInvalidRange) {
		t.Fatalf("range past the end: %v", err)
	}
	if _, gets, _ := below.counts(); gets != 0 {
		t.Fatalf("%d gets below for cached reads", gets)
	}
}

// A range hit is not verified (ADR-0007): Layer 2 authenticates what it
// reads and asks for the whole block when that fails, and the whole-block
// read finds the damage, drops the copy and fetches a good one.
func TestDamagedRangeIsCaughtByTheWholeRead(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	path := c.blockPath(id)
	b, _ := os.ReadFile(path)
	b[120] ^= 0xff
	os.WriteFile(path, b, 0o600)

	got, err := c.Get(ctx, id, 100, 50)
	if err != nil || bytes.Equal(got, data[100:150]) {
		t.Fatalf("range read of a damaged copy = %v (verified after all?)", err)
	}
	mustGet(t, c, id, data)
	if st := c.Stats(); st.CorruptDropped != 1 || st.Misses != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if got, err := c.Get(ctx, id, 100, 50); err != nil || !bytes.Equal(got, data[100:150]) {
		t.Fatalf("range after the repair = %v", err)
	}

	// A copy cut short cannot answer the range: it is read whole, found
	// wanting, and fetched again.
	os.Truncate(path, 10)
	if got, err := c.Get(ctx, id, 100, 50); err != nil || !bytes.Equal(got, data[100:150]) {
		t.Fatalf("range of a truncated copy = %v", err)
	}
	if st := c.Stats(); st.CorruptDropped != 2 || st.Misses != 2 {
		t.Fatalf("stats = %+v", st)
	}
}
