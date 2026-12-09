package cache

import (
	"context"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Fetching ahead (ADR-0023). Two ways blocks reach the cache before anyone
// asks for them: a pack's other pieces, handed up with the one read
// (keep), and the next blocks of a file being read from start to end
// (Prefetch). Either way they enter like any other block -- whole, verified
// by the layer below, on probation -- marked ahead until first read, so the
// counters show whether fetching ahead pays.

var _ blockstore.Prefetcher = (*Cache)(nil)

// keep admits blocks handed up with a read as clean entries, in one index
// transaction. A block already cached, or one another operation holds the
// lock of -- a read fetching it, a Put storing it -- is skipped: keeping is
// optional, and taking locks with TryLock means it never waits, so it can
// never deadlock against the read it came with. Like every block the cache
// takes from below, each is checked against its id first.
func (c *Cache) keep(blocks []blockstore.Block) {
	var unlocks []func()
	defer func() {
		for _, u := range unlocks {
			u()
		}
	}()
	var take []blockstore.Block
	for _, b := range blocks {
		size := int64(len(b.Data))
		if size == 0 || size > c.opts.MaxBytes || blockstore.Sum(b.Data) != b.ID {
			continue
		}
		unlock, ok := c.locks.TryLock(b.ID)
		if !ok {
			continue
		}
		c.mu.Lock()
		_, present := c.entries[b.ID]
		c.mu.Unlock()
		if present || c.writeBlock(b.ID, b.Data, false) != nil {
			unlock()
			continue
		}
		unlocks = append(unlocks, unlock)
		take = append(take, b)
	}
	if len(take) == 0 {
		return
	}
	rows := make([]indexRow, len(take))
	for i, b := range take {
		rows[i] = indexRow{id: b.ID, size: int64(len(b.Data))}
	}
	if err := c.idx.insertAll(context.Background(), rows); err != nil {
		for _, b := range take {
			c.removeBlock(b.ID)
		}
		c.stats.admitErrors.Add(uint64(len(take)))
		return
	}
	c.mu.Lock()
	for _, b := range take {
		e := &entry{id: b.ID, size: int64(len(b.Data)), seg: probation, since: time.Now(), ahead: true}
		e.elem = c.lists[probation].PushFront(e)
		c.entries[b.ID] = e
		c.used += e.size
		c.segBytes[probation] += e.size
	}
	c.evictLocked()
	c.mu.Unlock()
	c.stats.kept.Add(uint64(len(take)))
}

// Prefetch implements blockstore.Prefetcher: each block not cached and not
// being fetched already is fetched whole in the background and cached. At
// most PrefetchLimit fetches run at once across the cache; blocks beyond
// that are skipped, and simply read when they are asked for. A reader that
// reaches a block while it is being fetched waits for that fetch, on the
// block's lock, instead of fetching it again.
func (c *Cache) Prefetch(ctx context.Context, ids []blockstore.BlockID) {
	for _, id := range ids {
		c.mu.Lock()
		_, present := c.entries[id]
		busy := c.prefetching[id]
		full := len(c.prefetching) >= c.opts.PrefetchLimit
		closed := c.closed
		if present || busy || full || closed {
			c.mu.Unlock()
			if full && !present && !busy {
				c.stats.prefetchSkipped.Add(1)
			}
			continue
		}
		c.prefetching[id] = true
		c.wg.Add(1)
		c.mu.Unlock()
		go c.prefetchOne(ctx, id)
	}
}

// prefetchOne fetches one block into the cache. It stops when ctx ends --
// the reader closed its file -- or the cache closes.
func (c *Cache) prefetchOne(ctx context.Context, id blockstore.BlockID) {
	defer c.wg.Done()
	defer func() {
		c.mu.Lock()
		delete(c.prefetching, id)
		c.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.runCtx, cancel)
	defer stop()

	unlock := c.locks.Lock(id)
	defer unlock()
	c.mu.Lock()
	_, present := c.entries[id]
	c.mu.Unlock()
	if present || ctx.Err() != nil {
		return // read meanwhile, or no longer wanted
	}
	data, err := c.next.Get(ctx, id, 0, -1)
	if err != nil || blockstore.Sum(data) != id {
		return // the read that needs it will try, and report
	}
	if err := c.admit(context.WithoutCancel(ctx), id, data, false, ""); err != nil {
		c.stats.admitErrors.Add(1)
		return
	}
	c.mu.Lock()
	if e := c.entries[id]; e != nil {
		e.ahead = true
	}
	c.mu.Unlock()
	c.stats.prefetched.Add(1)
}

// maxFirstReads bounds the blocks remembered for FirstReadWindow.
const maxFirstReads = 4096

// firstMiss records a first read missing block id, and reports whether to
// fetch just its range: not if a first read missed the block within the
// window already -- one block read from the start twice is read often
// enough to keep.
func (c *Cache) firstMiss(id blockstore.BlockID) bool {
	window := c.opts.FirstReadWindow
	if window < 0 {
		return false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.firstReads[id]; ok && now.Sub(t) <= window {
		delete(c.firstReads, id)
		return false
	}
	if len(c.firstReads) >= maxFirstReads {
		for k, t := range c.firstReads {
			if now.Sub(t) > window {
				delete(c.firstReads, k)
			}
		}
		for k := range c.firstReads { // still full: make room anyhow
			if len(c.firstReads) < maxFirstReads {
				break
			}
			delete(c.firstReads, k)
		}
	}
	c.firstReads[id] = now
	return true
}
