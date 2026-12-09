package cache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

// Packing small blocks (ADR-0022) in the cache.

const small = 500 // bytes: below the tests' packing threshold

func packing(linger time.Duration) func(*Options) {
	return func(o *Options) { o.Pack = &PackOptions{Below: 600, Target: 3000, Linger: linger} }
}

func smallBlock(seed uint64) (blockstore.BlockID, []byte) {
	return blockstoretest.NewBlock(seed, small)
}

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func uploaded(below *fakeBelow, ids []blockstore.BlockID) bool {
	for _, id := range ids {
		if !below.has(id) {
			return false
		}
	}
	return true
}

func TestContractPacking(t *testing.T) {
	blockstoretest.Run(t, func(t *testing.T) blockstore.BlockStore {
		return open(t, t.TempDir(), newFakeBelow(), func(o *Options) {
			o.MaxBytes, o.Pack = 1<<30, &PackOptions{Below: 64 << 10, Target: 256 << 10, Linger: 5 * time.Millisecond}
		})
	})
}

func TestPackOptions(t *testing.T) {
	dir := t.TempDir()
	for name, p := range map[string]PackOptions{
		"below over target": {Below: 2000, Target: 1000},
		"target over dirty": {Below: 100, Target: 30 * blk},
		"negative below":    {Below: -1},
		"negative linger":   {Linger: -time.Second, Below: 10, Target: 20},
	} {
		if c, err := New(Options{Dir: dir, MaxBytes: 100 * blk, Pack: &p}, newFakeBelow()); err == nil {
			c.Close()
			t.Errorf("%s: accepted", name)
		}
	}
	// The layer below must pack.
	type plain struct{ blockstore.BlockStore }
	if _, err := New(Options{Dir: dir, MaxBytes: 100 * blk, Pack: &PackOptions{}}, plain{newFakeBelow()}); err == nil {
		t.Fatal("packing over a layer that cannot pack")
	}
	c, err := New(Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Pack: &PackOptions{}}, newFakeBelow())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if p := c.opts.Pack; p.Below != 1<<20 || p.Target != 4<<20 || p.Linger != 5*time.Second {
		t.Fatalf("defaults: %+v", *p)
	}
}

// TestSmallBlocksGoUpInPacks: small blocks are acknowledged before any
// upload, read back from the cache meanwhile, then go up in packs no larger
// than the target; a large block is written through as before.
func TestSmallBlocksGoUpInPacks(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, packing(time.Hour))
	var ids []blockstore.BlockID
	for i := range 20 {
		id, data := smallBlock(uint64(i))
		if err := c.Put(ctx, id, data); err != nil {
			t.Fatal(err)
		}
		mustGet(t, c, id, data)
		ids = append(ids, id)
	}
	// Six fill a pack: three have gone or are going; the last two wait.
	if below.has(ids[18]) || below.has(ids[19]) {
		t.Fatal("blocks short of a pack went up before the linger")
	}
	big, data := block(100) // 1000 bytes: not small
	if err := c.Put(ctx, big, data); err != nil || !below.has(big) {
		t.Fatalf("a large block was not written through: %v", err)
	}
	fctx, cancel := contextWithTimeout(5 * time.Second)
	defer cancel()
	if err := c.Flush(fctx); err != nil {
		t.Fatal(err)
	}
	if !uploaded(below, ids) {
		t.Fatal("Flush left small blocks behind")
	}
	if puts, _, _ := below.counts(); puts != 1 {
		t.Fatalf("%d single Puts below; only the large block should be one", puts)
	}
	calls := below.packCalls()
	n := 0
	for _, call := range calls {
		if call.bytes > 3000 {
			t.Fatalf("a pack of %d bytes, over the 3000-byte target", call.bytes)
		}
		n += len(call.ids)
	}
	if n != 20 || len(calls) != 4 {
		t.Fatalf("%d blocks in %d packs; want 20 in 4: three full, one flushed", n, len(calls))
	}
	st := c.Stats()
	if st.Packs != uint64(len(calls)) || st.Packed != 20 || st.WaitingBlocks != 0 || st.DirtyBlocks != 0 {
		t.Fatalf("stats = %+v", st)
	}
	for i, id := range ids {
		_, data := smallBlock(uint64(i))
		mustGet(t, c, id, data)
	}
}

// TestSmallBlocksWaitForOthers: a lone small block waits for the linger;
// a pack's worth goes at once.
func TestSmallBlocksWaitForOthers(t *testing.T) {
	below := newFakeBelow()
	linger := 300 * time.Millisecond
	c := open(t, t.TempDir(), below, packing(linger))
	start := time.Now()
	id, data := smallBlock(1)
	c.Put(ctx, id, data)
	if st := c.Stats(); st.WaitingBlocks != 1 || st.WaitingBytes != small {
		t.Fatalf("stats while waiting = %+v", st)
	}
	time.Sleep(linger / 3)
	if below.has(id) && time.Since(start) < linger {
		t.Fatal("a lone small block went up before the linger")
	}
	waitFor(t, "the lone block", func() bool { return below.has(id) })
	if time.Since(start) < linger {
		t.Fatalf("uploaded after %v, before the %v linger", time.Since(start), linger)
	}
	// Six blocks fill the 3000-byte target: they go without waiting.
	c2 := open(t, t.TempDir(), newFakeBelow(), packing(time.Hour))
	below2 := c2.next.(*fakeBelow)
	var ids []blockstore.BlockID
	for i := range 6 {
		id, data := smallBlock(uint64(10 + i))
		c2.Put(ctx, id, data)
		ids = append(ids, id)
	}
	waitFor(t, "a full pack", func() bool { return uploaded(below2, ids) })
	if calls := below2.packCalls(); len(calls) != 1 || len(calls[0].ids) != 6 {
		t.Fatalf("pack calls = %+v", calls)
	}
}

func TestPacksKeepProfilesApart(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, packing(time.Hour))
	for i := range 4 {
		id, data := smallBlock(uint64(20 + i))
		profile := "mirror"
		if i%2 == 0 {
			profile = "parity"
		}
		c.Put(blockstore.WithProfile(ctx, profile), id, data)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	calls := below.packCalls()
	if len(calls) != 2 || len(calls[0].ids) != 2 || len(calls[1].ids) != 2 || calls[0].profile == calls[1].profile {
		t.Fatalf("pack calls = %+v; want one per profile", calls)
	}
}

func TestFlushUploadsWaitingBlocksAtOnce(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, packing(time.Hour))
	var ids []blockstore.BlockID
	for i := range 3 {
		id, data := smallBlock(uint64(30 + i))
		c.Put(ctx, id, data)
		ids = append(ids, id)
	}
	if uploaded(below, ids[:1]) {
		t.Fatal("uploaded before the linger with no Flush")
	}
	fctx, cancel := contextWithTimeout(5 * time.Second)
	defer cancel()
	if err := c.Flush(fctx); err != nil {
		t.Fatal(err)
	}
	if !uploaded(below, ids) || len(below.packCalls()) != 1 {
		t.Fatalf("Flush left blocks waiting: %+v", below.packCalls())
	}
}

func TestFailedPacksAreRetried(t *testing.T) {
	below := newFakeBelow()
	below.set(func(f *fakeBelow) { f.failPuts = 2 })
	c := open(t, t.TempDir(), below, packing(5*time.Millisecond))
	var ids []blockstore.BlockID
	for i := range 4 {
		id, data := smallBlock(uint64(40 + i))
		c.Put(ctx, id, data)
		ids = append(ids, id)
	}
	waitFor(t, "uploads after failures", func() bool { return uploaded(below, ids) })
	if st := c.Stats(); st.FlushErrors < 2 || st.LostDirty != 0 || st.DirtyBlocks != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

// TestWaitingBlocksSurviveRestart: small blocks journalled but not uploaded
// when the cache closes go up in a pack when it opens again.
func TestWaitingBlocksSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	below := newFakeBelow()
	o := Options{Dir: dir, MaxBytes: 100 * blk, FlushRetryBase: time.Millisecond, FlushRetryMax: 10 * time.Millisecond,
		Pack: &PackOptions{Below: 600, Target: 3000, Linger: time.Hour}}
	c, err := New(o, below)
	if err != nil {
		t.Fatal(err)
	}
	var ids []blockstore.BlockID
	for i := range 5 {
		id, data := smallBlock(uint64(50 + i))
		c.Put(ctx, id, data)
		ids = append(ids, id)
	}
	c.Close()
	if uploaded(below, ids[:1]) || len(below.packCalls()) != 0 {
		t.Fatal("uploaded before the restart")
	}
	c, err = New(o, below)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitFor(t, "journalled blocks after a restart", func() bool { return uploaded(below, ids) })
	if calls := below.packCalls(); len(calls) != 1 || len(calls[0].ids) != 5 {
		t.Fatalf("pack calls after the restart = %+v", calls)
	}
	if st := c.Stats(); st.LostDirty != 0 {
		t.Fatalf("lost %d blocks", st.LostDirty)
	}
}

func TestDeletingAWaitingBlock(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, packing(time.Hour))
	gone, data := smallBlock(60)
	keep, keepData := smallBlock(61)
	c.Put(ctx, gone, data)
	c.Put(ctx, keep, keepData)
	if err := c.Delete(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, gone, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("a deleted waiting block reads: %v", err)
	}
	if st := c.Stats(); st.WaitingBlocks != 1 || st.WaitingBytes != small {
		t.Fatalf("stats = %+v", st)
	}
	fctx, cancel := contextWithTimeout(5 * time.Second)
	defer cancel()
	c.Flush(fctx)
	if below.has(gone) || !below.has(keep) {
		t.Fatal("the deleted block was uploaded, or the other was not")
	}
}

// TestDeleteDuringPackUpload: a block deleted while its pack is going up
// is deleted below once the upload lands, never left behind.
func TestDeleteDuringPackUpload(t *testing.T) {
	below := newFakeBelow()
	release := below.gatePuts()
	c := open(t, t.TempDir(), below, packing(5*time.Millisecond))
	id, data := smallBlock(70)
	c.Put(ctx, id, data)
	waitFor(t, "the pack upload to start", func() bool { return len(below.packCalls()) == 1 })
	done := make(chan error, 1)
	go func() { done <- c.Delete(ctx, id) }()
	time.Sleep(20 * time.Millisecond)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if below.has(id) {
		t.Fatal("deleted during upload, and left below")
	}
}
