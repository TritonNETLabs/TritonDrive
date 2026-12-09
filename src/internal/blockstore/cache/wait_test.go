package cache

import (
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Blocks a writer's sync stores wait before they go up, and those nothing
// refers to by then never do (ADR-0035).

var synced = blockstore.WithWait(ctx)

func waitFor50ms(o *Options)   { o.WaitFor = 50 * time.Millisecond }
func waitForAnHour(o *Options) { o.WaitFor = time.Hour }

func TestSyncedBlocksWaitThenGoUp(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, waitFor50ms)
	id, data := block(1)
	if err := c.Put(synced, id, data); err != nil {
		t.Fatal(err)
	}
	if below.has(id) {
		t.Fatal("a synced block went up at once")
	}
	if cached, dirty := c.Contains(id); !cached || !dirty {
		t.Fatal("a synced block is not journalled")
	}
	if st := c.Stats(); st.SyncWaiting != 1 {
		t.Fatalf("SyncWaiting = %d", st.SyncWaiting)
	}
	waitFor(t, "the block to go up", func() bool { return below.has(id) })
	mustGet(t, c, id, data)
	if _, dirty := c.Contains(id); dirty {
		t.Fatal("still dirty after going up")
	}
}

func TestCancelledBlocksNeverGoUp(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, waitFor50ms)
	id, data := block(2)
	c.Put(synced, id, data)
	c.Cancel([]blockstore.BlockID{id})
	time.Sleep(200 * time.Millisecond)
	if below.has(id) {
		t.Fatal("a cancelled block went up")
	}
	// Readable until deleted; out of the dirty budget, but never evicted.
	mustGet(t, c, id, data)
	st := c.Stats()
	if st.HeldBlocks != 1 || st.HeldBytes != blk || st.DirtyBytes != 0 || st.Canceled != 1 {
		t.Fatalf("held %d (%d bytes), dirty %d bytes, canceled %d", st.HeldBlocks, st.HeldBytes, st.DirtyBytes, st.Canceled)
	}
	if err := c.Flush(ctx); err != nil || below.has(id) {
		t.Fatalf("Flush = %v; it uploaded a held block: %v", err, below.has(id))
	}
	if err := c.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if cached, _ := c.Contains(id); cached || c.Stats().HeldBlocks != 0 {
		t.Fatal("a deleted held block is still held")
	}
}

// Another Put of the same block -- another file, the same content -- needs
// it stored: a cancel then leaves it alone.
func TestClaimedBlocksGoUpAnyway(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, waitFor50ms)
	id, data := block(3)
	c.Put(synced, id, data)
	c.Put(synced, id, data)
	c.Cancel([]blockstore.BlockID{id})
	waitFor(t, "a claimed block to go up", func() bool { return below.has(id) })
}

func TestPutAfterCancelStoresTheBlock(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, waitForAnHour)
	id, data := block(4)
	c.Put(synced, id, data)
	c.Cancel([]blockstore.BlockID{id})
	// A Put that is no sync, under write-through, returns once the block
	// is below, as it always has.
	if err := c.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	if !below.has(id) {
		t.Fatal("a write-through Put of a held block returned before it went up")
	}
	if st := c.Stats(); st.HeldBlocks != 0 || st.DirtyBlocks != 0 {
		t.Fatalf("held %d, dirty %d", st.HeldBlocks, st.DirtyBlocks)
	}
	// And a sync's Put of a held block makes it wait again.
	id2, data2 := block(5)
	c.Put(synced, id2, data2)
	c.Cancel([]blockstore.BlockID{id2})
	c.Put(synced, id2, data2)
	if st := c.Stats(); st.HeldBlocks != 0 || st.SyncWaiting != 1 {
		t.Fatalf("held %d, waiting %d", st.HeldBlocks, st.SyncWaiting)
	}
}

func TestUploadStoresWaitingBlocksNow(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, waitForAnHour)
	var ids []blockstore.BlockID
	for i := range 6 {
		id, data := block(uint64(10 + i))
		c.Put(synced, id, data)
		ids = append(ids, id)
	}
	c.Cancel(ids[5:]) // held: Upload stores it too, if asked
	if err := c.Upload(ctx, ids); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if !below.has(id) {
			t.Fatalf("%s did not go up", id)
		}
	}
	if st := c.Stats(); st.DirtyBlocks != 0 || st.HeldBlocks != 0 || st.SyncWaiting != 0 {
		t.Fatalf("dirty %d, held %d, waiting %d", st.DirtyBlocks, st.HeldBlocks, st.SyncWaiting)
	}
	// A failure is reported, and the block goes on waiting to go up.
	id, data := block(20)
	c.Put(synced, id, data)
	below.set(func(f *fakeBelow) { f.failPuts = 1 })
	if err := c.Upload(ctx, []blockstore.BlockID{id}); err == nil {
		t.Fatal("a failed upload was not reported")
	}
	waitFor(t, "the retry", func() bool { return below.has(id) })
}

// A pool snapshot copies the namespace, then uploads what waits. Between
// the two no cancel may take effect: the copy may name the block.
func TestHeldCancelsWaitForTheSnapshot(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, waitForAnHour)
	id, data := block(30)
	c.Put(synced, id, data)
	release := c.HoldCancels()
	c.Cancel([]blockstore.BlockID{id})
	if st := c.Stats(); st.HeldBlocks != 0 {
		t.Fatal("a cancel took effect while held off")
	}
	if err := c.Flush(ctx); err != nil || !below.has(id) {
		t.Fatalf("Flush = %v, uploaded %v", err, below.has(id))
	}
	release()
	release() // twice is once
	if st := c.Stats(); st.HeldBlocks != 0 {
		t.Fatal("an uploaded block was held")
	}

	// Without a snapshot meanwhile, the queued cancel takes effect.
	id2, data2 := block(31)
	c.Put(synced, id2, data2)
	release = c.HoldCancels()
	c.Cancel([]blockstore.BlockID{id2})
	release()
	if st := c.Stats(); st.HeldBlocks != 1 {
		t.Fatalf("held %d after the hold, want 1", st.HeldBlocks)
	}
}

func TestHeldBlocksAreBounded(t *testing.T) {
	below := newFakeBelow()
	// Waiting an hour: no block goes up on its timer before Cancel holds it.
	c := open(t, t.TempDir(), below, func(o *Options) { o.WaitFor = time.Hour; o.MaxHeldBytes = 2 * blk })
	var ids []blockstore.BlockID
	for i := range 5 {
		id, data := block(uint64(40 + i))
		c.Put(synced, id, data)
		ids = append(ids, id)
	}
	c.Cancel(ids)
	// The count follows the uploads: wait for both.
	waitFor(t, "the oldest held blocks to go up", func() bool {
		return below.has(ids[0]) && below.has(ids[1]) && below.has(ids[2]) && c.Stats().HeldUploaded == 3
	})
	if below.has(ids[3]) || below.has(ids[4]) {
		t.Fatal("more held blocks went up than the cap needs")
	}
	if st := c.Stats(); st.HeldBytes != 2*blk || st.HeldUploaded != 3 {
		t.Fatalf("held %d bytes, %d uploaded after all", st.HeldBytes, st.HeldUploaded)
	}
}

// Held and waiting blocks are journalled: after a restart they go up.
func TestWaitingAndHeldBlocksSurviveARestart(t *testing.T) {
	below := newFakeBelow()
	dir := t.TempDir()
	c := open(t, dir, below, waitForAnHour)
	a, da := block(50)
	b, db := block(51)
	c.Put(synced, a, da)
	c.Put(synced, b, db)
	c.Cancel([]blockstore.BlockID{b})
	c.Close()
	open(t, dir, below, waitForAnHour)
	waitFor(t, "both to go up after the restart", func() bool { return below.has(a) && below.has(b) })
}

// Small blocks keep going up in packs; a cancel holds them back too.
func TestCancelledSmallBlocksLeaveTheirPack(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) {
		o.Pack = &PackOptions{Below: 2 * blk, Target: 4 * blk, Linger: 20 * time.Millisecond}
	})
	a, da := block(60)
	b, db := block(61)
	c.Put(synced, a, da)
	c.Put(synced, b, db)
	c.Cancel([]blockstore.BlockID{b})
	waitFor(t, "the pack", func() bool { return below.has(a) })
	if below.has(b) {
		t.Fatal("a cancelled small block went up in a pack")
	}
}

// Blocks waiting after a sync give way to writes: a full dirty budget sends
// them up instead of holding the writer for WaitFor.
func TestWaitingBlocksGiveWayToWrites(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) { o.WaitFor = time.Hour; o.MaxDirtyBytes = 3 * blk })
	var ids []blockstore.BlockID
	for i := range 3 {
		id, data := block(uint64(70 + i))
		c.Put(synced, id, data)
		ids = append(ids, id)
	}
	id, data := block(73)
	done := make(chan error, 1)
	go func() { done <- c.Put(synced, id, data) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a write waited on blocks waiting after a sync")
	}
	if !below.has(ids[0]) {
		t.Fatal("the waiting blocks did not go up")
	}
}
