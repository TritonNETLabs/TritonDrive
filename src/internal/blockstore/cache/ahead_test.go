package cache

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// ---- Neighbours (ADR-0023) ---------------------------------------------------

// neighbourBelow is a fakeBelow that is also a blockstore.NeighbourReader:
// a read of an id hands up the blocks set as its neighbours.
type neighbourBelow struct {
	*fakeBelow
	nmu sync.Mutex
	of  map[blockstore.BlockID][]blockstore.Block
}

func newNeighbourBelow() *neighbourBelow {
	return &neighbourBelow{fakeBelow: newFakeBelow(), of: map[blockstore.BlockID][]blockstore.Block{}}
}

func (n *neighbourBelow) GetWithNeighbours(ctx context.Context, id blockstore.BlockID) ([]byte, []blockstore.Block, error) {
	data, err := n.Get(ctx, id, 0, -1)
	if err != nil {
		return nil, nil, err
	}
	n.nmu.Lock()
	defer n.nmu.Unlock()
	return data, n.of[id], nil
}

// Packed reports the blocks pack stored.
func (n *neighbourBelow) Packed(ctx context.Context, id blockstore.BlockID) bool {
	n.nmu.Lock()
	defer n.nmu.Unlock()
	_, ok := n.of[id]
	return ok
}

// pack stores blocks below and makes each the neighbour of every other.
func (n *neighbourBelow) pack(seeds ...uint64) (ids []blockstore.BlockID, data [][]byte) {
	var all []blockstore.Block
	for _, s := range seeds {
		id, d := block(s)
		n.store(id, d)
		ids, data = append(ids, id), append(data, d)
		all = append(all, blockstore.Block{ID: id, Data: d})
	}
	n.nmu.Lock()
	defer n.nmu.Unlock()
	for i, id := range ids {
		var others []blockstore.Block
		for j, b := range all {
			if j != i {
				others = append(others, b)
			}
		}
		n.of[id] = others
	}
	return ids, data
}

func TestNeighboursAreKept(t *testing.T) {
	below := newNeighbourBelow()
	c := open(t, t.TempDir(), below, nil)
	ids, data := below.pack(1, 2, 3, 4)

	mustGet(t, c, ids[0], data[0])
	if st := c.Stats(); st.Kept != 3 || st.Blocks != 4 || st.DirtyBlocks != 0 {
		t.Fatalf("after one read: %+v; want 3 neighbours kept, clean", st)
	}
	// Indexed, not left for the next start-up to find and verify.
	if rows, err := c.idx.all(ctx); err != nil || len(rows) != 4 {
		t.Fatalf("the index has %d rows, %v; want the block read and its 3 neighbours", len(rows), err)
	}
	mustGet(t, c, ids[1], data[1])
	if _, err := c.Get(ctx, ids[2], 10, 20); err != nil {
		t.Fatal(err)
	}
	if _, gets, _ := below.counts(); gets != 1 {
		t.Fatalf("reading kept neighbours went below: %d Gets", gets)
	}
	if st := c.Stats(); st.Hits != 2 || st.AheadUsed != 2 {
		t.Fatalf("stats = %+v; want 2 hits, 2 kept blocks used", st)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if puts, _, _ := below.counts(); puts != 0 {
		t.Fatalf("kept blocks were uploaded: %d Puts", puts)
	}
}

func TestKeepSkipsCachedLockedAndWrongBlocks(t *testing.T) {
	below := newNeighbourBelow()
	c := open(t, t.TempDir(), below, nil)
	var ids []blockstore.BlockID
	var data [][]byte
	for s := uint64(1); s <= 4; s++ {
		id, d := block(s)
		below.store(id, d)
		ids, data = append(ids, id), append(data, d)
	}
	mustGet(t, c, ids[1], data[1])

	// 1 is cached; 2 is locked, as by a read fetching it; 3's bytes do not
	// match its id. None is kept, and the read does not wait for 2.
	wrong := append([]byte(nil), data[3]...)
	wrong[0] ^= 1
	below.nmu.Lock()
	below.of[ids[0]] = []blockstore.Block{{ID: ids[1], Data: data[1]}, {ID: ids[2], Data: data[2]}, {ID: ids[3], Data: wrong}}
	below.nmu.Unlock()
	unlock := c.locks.Lock(ids[2])
	done := make(chan struct{})
	go func() {
		defer close(done)
		mustGet(t, c, ids[0], data[0])
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read waited for a neighbour's lock")
	}
	unlock()
	if st := c.Stats(); st.Kept != 0 || st.Blocks != 2 {
		t.Fatalf("stats = %+v; want nothing kept, 2 blocks", st)
	}
}

func TestReadsOfOnePackAtOnceDoNotDeadlock(t *testing.T) {
	below := newNeighbourBelow()
	below.getDelay = 20 * time.Millisecond // both reads are in flight at once
	c := open(t, t.TempDir(), below, nil)
	ids, data := below.pack(1, 2)

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				mustGet(t, c, ids[i], data[i])
			}()
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("two reads of one pack deadlocked")
	}
	mustGet(t, c, ids[0], data[0])
	mustGet(t, c, ids[1], data[1])
}

func TestKeptBlocksSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	below := newNeighbourBelow()
	ids, data := below.pack(1, 2, 3)
	c := open(t, dir, below, nil)
	mustGet(t, c, ids[0], data[0])
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = open(t, dir, below, nil)
	mustGet(t, c, ids[1], data[1])
	mustGet(t, c, ids[2], data[2])
	if _, gets, _ := below.counts(); gets != 1 {
		t.Fatalf("kept blocks were fetched again after a restart: %d Gets", gets)
	}
}

// ---- Prefetch ----------------------------------------------------------------

func TestPrefetchCachesBlocks(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	var ids []blockstore.BlockID
	var data [][]byte
	for s := uint64(1); s <= 3; s++ {
		id, d := block(s)
		below.store(id, d)
		ids, data = append(ids, id), append(data, d)
	}
	c.Prefetch(ctx, ids)
	waitFor(t, "3 blocks fetched ahead", func() bool { return c.Stats().Prefetched == 3 })
	for i := range ids {
		mustGet(t, c, ids[i], data[i])
	}
	if _, gets, _ := below.counts(); gets != 3 {
		t.Fatalf("below saw %d Gets, want 3", gets)
	}
	if st := c.Stats(); st.Hits != 3 || st.Misses != 0 || st.AheadUsed != 3 || st.DirtyBlocks != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestPrefetchSkipsCachedAndBusyBlocks(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	cached, cdata := block(1)
	busy, bdata := block(2)
	below.store(cached, cdata)
	below.store(busy, bdata)
	mustGet(t, c, cached, cdata)

	started, release := below.gateGets()
	c.Prefetch(ctx, []blockstore.BlockID{cached, busy})
	if got := <-started; got != busy {
		t.Fatalf("fetched %s ahead, want only %s", got, busy)
	}
	c.Prefetch(ctx, []blockstore.BlockID{busy}) // being fetched already
	release()
	waitFor(t, "the block fetched ahead", func() bool { return c.Stats().Prefetched == 1 })
	if n := below.getsOf(busy); n != 1 {
		t.Fatalf("a block asked for twice was fetched %d times", n)
	}
	if n := below.getsOf(cached); n != 1 {
		t.Fatalf("a cached block was fetched again: %d Gets", n)
	}
}

func TestPrefetchOfCachedBlocksTakesNoSlot(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) { o.PrefetchLimit = 1 })
	cached, cdata := block(1)
	other, odata := block(2)
	below.store(cached, cdata)
	below.store(other, odata)
	mustGet(t, c, cached, cdata)
	unlock := c.locks.Lock(cached) // being read meanwhile
	defer unlock()

	c.Prefetch(ctx, []blockstore.BlockID{cached, other})
	waitFor(t, "the other block fetched ahead", func() bool { return c.Stats().Prefetched == 1 })
	if st := c.Stats(); st.PrefetchSkipped != 0 {
		t.Fatalf("a cached block took the only slot: %+v", st)
	}
}

func TestPrefetchLimit(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) { o.PrefetchLimit = 2 })
	var ids []blockstore.BlockID
	for s := uint64(1); s <= 5; s++ {
		id, d := block(s)
		below.store(id, d)
		ids = append(ids, id)
	}
	started, release := below.gateGets()
	c.Prefetch(ctx, ids)
	<-started
	<-started
	if st := c.Stats(); st.PrefetchSkipped != 3 {
		t.Fatalf("skipped %d, want 3 over the limit of 2", st.PrefetchSkipped)
	}
	release()
	waitFor(t, "2 blocks fetched ahead", func() bool { return c.Stats().Prefetched == 2 })
	if _, gets, _ := below.counts(); gets != 2 {
		t.Fatalf("below saw %d Gets, want 2", gets)
	}
}

func TestReadWaitsForPrefetchInsteadOfFetchingAgain(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	below.store(id, data)
	started, release := below.gateGets()
	c.Prefetch(ctx, []blockstore.BlockID{id})
	<-started

	done := make(chan struct{})
	go func() {
		defer close(done)
		mustGet(t, c, id, data)
	}()
	time.Sleep(20 * time.Millisecond) // the read is waiting for the fetch
	release()
	<-done
	if n := below.getsOf(id); n != 1 {
		t.Fatalf("the block was fetched %d times, want once", n)
	}
	if st := c.Stats(); st.Prefetched != 1 || st.AheadUsed != 1 || st.Misses != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestPrefetchStopsWhenCancelled(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	below.store(id, data)
	started, release := below.gateGets()
	defer release()

	pctx, cancel := context.WithCancel(ctx)
	c.Prefetch(pctx, []blockstore.BlockID{id})
	<-started
	cancel()
	waitFor(t, "the fetch to stop", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.prefetching) == 0
	})
	if st := c.Stats(); st.Prefetched != 0 || st.Blocks != 0 {
		t.Fatalf("a cancelled fetch cached something: %+v", st)
	}
	c.Prefetch(pctx, []blockstore.BlockID{id}) // asked with an ended context
	waitFor(t, "the second fetch to stop", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.prefetching) == 0
	})
	if n := below.getsOf(id); n != 1 {
		t.Fatalf("a fetch with an ended context went below: %d Gets", n)
	}
}

func TestCloseCancelsPrefetches(t *testing.T) {
	below := newFakeBelow()
	c, err := New(Options{Dir: t.TempDir(), MaxBytes: 100 * blk}, below)
	if err != nil {
		t.Fatal(err)
	}
	id, data := block(1)
	below.store(id, data)
	started, release := below.gateGets()
	defer release()
	c.Prefetch(ctx, []blockstore.BlockID{id})
	<-started

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for a fetch ahead")
	}
	other, odata := block(2)
	below.store(other, odata)
	c.Prefetch(ctx, []blockstore.BlockID{other})
	if n := below.getsOf(other); n != 0 {
		t.Fatalf("a closed cache fetched ahead")
	}
}

func TestUnreadAheadBlocksAreCountedWhenEvicted(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) { o.MaxBytes = 3 * blk })
	var ahead []blockstore.BlockID
	for s := uint64(1); s <= 3; s++ {
		id, d := block(s)
		below.store(id, d)
		ahead = append(ahead, id)
	}
	c.Prefetch(ctx, ahead)
	waitFor(t, "3 blocks fetched ahead", func() bool { return c.Stats().Prefetched == 3 })
	for s := uint64(11); s <= 13; s++ {
		id, d := block(s)
		below.store(id, d)
		mustGet(t, c, id, d)
	}
	if st := c.Stats(); st.AheadUnused != 3 || st.AheadUsed != 0 {
		t.Fatalf("stats = %+v; want 3 blocks evicted unread", st)
	}
}

func TestPrefetchRejectsWrongBytes(t *testing.T) {
	below := newFakeBelow()
	below.lie = true
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	below.store(id, data)
	c.Prefetch(ctx, []blockstore.BlockID{id})
	waitFor(t, "the fetch to end", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.prefetching) == 0
	})
	if st := c.Stats(); st.Prefetched != 0 || st.Blocks != 0 {
		t.Fatalf("wrong bytes fetched ahead were cached: %+v", st)
	}
}
