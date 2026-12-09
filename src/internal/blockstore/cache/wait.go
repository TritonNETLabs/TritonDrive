package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Blocks a sync stored (ADR-0035). A writer that syncs before its file is
// done -- an NFS COMMIT, an fsync, a pause in writing -- stores blocks it
// may replace within seconds: the block being written, the one a random
// write just changed. Stored through to the clouds, each version would go
// up. Instead such a block is acknowledged once journalled, like a
// write-back block, and waits WaitFor before it goes up. If the writer
// replaces it first, Layer 3 says nothing refers to it any more (Cancel),
// and it never goes up: it is held on local disk, readable, until it is
// deleted. The file's close uploads what its last version still has waiting
// (Upload).
//
// Held blocks are dirty -- never evicted, uploaded after a restart -- but
// out of the dirty budget, which is for blocks that must go up. Too many
// held, and the oldest go up after all.

var _ blockstore.Waiter = (*Cache)(nil)

// startWait makes a block just journalled wait before it goes up.
func (c *Cache) startWait(id blockstore.BlockID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[id]; e != nil && e.dirty && !e.held {
		c.waitLocked(e)
	}
}

func (c *Cache) waitLocked(e *entry) {
	e.wait, e.due = true, time.Now().Add(c.opts.WaitFor)
	c.waiting[e.id] = e
	delete(c.flushPending, e.id)
}

// unwaitLocked ends a block's wait, without queueing it.
func (c *Cache) unwaitLocked(e *entry) {
	if e.wait {
		e.wait = false
		delete(c.waiting, e.id)
	}
}

// queueLocked queues a dirty block for upload: in a pack if small.
func (c *Cache) queueLocked(e *entry) {
	if c.isSmall(e.size) {
		if c.small[e.id] != e {
			c.small[e.id] = e
			c.smallBytes += e.size
			e.since = time.Now()
		}
		return
	}
	c.flushPending[e.id] = true
}

// unholdLocked puts a held block back among those that must go up, without
// queueing it.
func (c *Cache) unholdLocked(e *entry) {
	e.held = false
	c.heldBytes -= e.size
	c.heldCount--
	c.dirtyCount++
	c.dirtyBytes += e.size
}

// putPresent handles a Put of a block the cache has. The caller holds id's
// lock. A clean block is stored below already. A dirty one is claimed --
// stored by this Put too, so Cancel leaves it alone -- and a held one goes
// back to waiting or uploading. A Put that is not a sync, under
// write-through, returns once the block is stored below, as it would have.
func (c *Cache) putPresent(ctx context.Context, id blockstore.BlockID, wait bool) error {
	c.mu.Lock()
	e := c.entries[id]
	if e == nil || !e.dirty {
		c.mu.Unlock()
		return nil
	}
	e.claimed = true
	if e.held {
		c.unholdLocked(e)
		if wait && !c.isSmall(e.size) {
			c.waitLocked(e)
		} else {
			c.queueLocked(e)
		}
	}
	now := !wait && c.opts.WritePolicy == WriteThrough && !c.isSmall(e.size)
	c.mu.Unlock()
	c.signalFlush()
	c.signalPack()
	if now {
		return c.uploadNow(ctx, id)
	}
	return nil
}

// Upload implements blockstore.Waiter: each block still waiting, held or
// queued is uploaded now, several at once, and Upload returns once they all
// are. Small blocks keep going up in packs (ADR-0022). A failed upload is
// reported and tried again in the background.
func (c *Cache) Upload(ctx context.Context, ids []blockstore.BlockID) error {
	if c.isClosed() {
		return ErrClosed
	}
	sem := make(chan struct{}, c.opts.FlushWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for _, id := range ids {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			unlock := c.locks.Lock(id)
			defer unlock()
			if err := c.uploadNow(ctx, id); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// uploadNow uploads a dirty block at once, taking it over from waiting, the
// held or the queue, or waiting for an upload already in flight. The caller
// holds id's lock.
func (c *Cache) uploadNow(ctx context.Context, id blockstore.BlockID) error {
	for {
		c.mu.Lock()
		e := c.entries[id]
		if e == nil || !e.dirty || c.isSmall(e.size) {
			c.mu.Unlock()
			return nil
		}
		if e.flushing {
			done := e.flushDone
			c.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if e.held {
			c.unholdLocked(e)
		}
		c.unwaitLocked(e)
		delete(c.flushPending, id)
		e.flushing, e.flushDone = true, make(chan struct{})
		c.mu.Unlock()
		return c.upload(ctx, e, true)
	}
}

// upload stores e, which the caller marked flushing, in the layer below and
// ends the flush; on success e is clean. A block that cannot be read back is
// lost, and dropped. A failed upload is tried again in the background.
// locked says whether the caller holds e's lock.
func (c *Cache) upload(ctx context.Context, e *entry, locked bool) error {
	id := e.id
	c.mu.Lock()
	profile := e.profile
	c.mu.Unlock()
	data, err := c.readBlock(id)
	if err == nil && blockstore.Sum(data) != id {
		err = blockstore.ErrCorrupt
	}
	if err != nil {
		c.finishFlush(e)
		unlock := func() {}
		if !locked {
			unlock = c.locks.Lock(id)
		}
		c.mu.Lock()
		still := c.entries[id] == e
		c.mu.Unlock()
		if still {
			// The only copy is gone or damaged; nothing can be uploaded.
			c.stats.lostDirty.Add(1)
			c.drop(e)
		}
		unlock()
		return fmt.Errorf("cache: upload %s: %w", id, err)
	}

	pctx := ctx
	if profile != "" {
		pctx = blockstore.WithProfile(pctx, profile)
	}
	if err := c.next.Put(pctx, id, data); err != nil {
		c.stats.flushErrors.Add(1)
		c.mu.Lock()
		e.attempts++
		delay := c.backoff(e.attempts)
		retry := !c.closed && c.entries[id] == e
		c.mu.Unlock()
		c.finishFlush(e)
		if retry {
			time.AfterFunc(delay, func() { c.enqueueFlush(id) })
		}
		return err
	}

	c.mu.Lock()
	cleaned := false
	if c.entries[id] == e && e.dirty {
		e.dirty = false
		e.attempts = 0
		c.dirtyCount--
		c.stats.flushed.Add(1) // before the release wakes Flush
		c.releaseDirtyLocked(e.size)
		cleaned = true
	}
	c.mu.Unlock()
	if cleaned {
		// A crash before this lands re-uploads the block on restart, which
		// is idempotent.
		c.idx.markClean(context.Background(), id)
	}
	c.finishFlush(e)
	return nil
}

// Cancel implements blockstore.Waiter.
func (c *Cache) Cancel(ids []blockstore.BlockID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.holds > 0 {
		c.cancels = append(c.cancels, ids...)
		return
	}
	c.cancelLocked(ids)
}

// cancelLocked holds the blocks not yet on their way up: none being
// uploaded, and none another Put stored too.
func (c *Cache) cancelLocked(ids []blockstore.BlockID) {
	for _, id := range ids {
		e := c.entries[id]
		if e == nil || !e.dirty || e.held || e.flushing || e.claimed {
			continue
		}
		c.unwaitLocked(e)
		delete(c.flushPending, id)
		c.unsmallLocked(e)
		e.held = true
		c.dirtyCount--
		c.releaseDirtyLocked(e.size)
		c.heldBytes += e.size
		c.heldCount++
		c.heldOrder = append(c.heldOrder, id)
		c.stats.canceled.Add(1)
	}
}

// HoldCancels implements blockstore.Waiter.
func (c *Cache) HoldCancels() (release func()) {
	c.mu.Lock()
	c.holds++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.holds--
			if c.holds == 0 {
				ids := c.cancels
				c.cancels = nil
				c.cancelLocked(ids)
			}
		})
	}
}

// waitWorker queues the waiting blocks that are due, and the oldest held
// ones while too many are.
func (c *Cache) waitWorker() {
	defer c.wg.Done()
	tick := time.Second
	if w := c.opts.WaitFor; w > 0 {
		tick = min(max(w/4, 20*time.Millisecond), time.Second)
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-c.waitSignal:
		case <-c.stop:
			return
		}
		c.waitRound(time.Now())
	}
}

func (c *Cache) waitRound(now time.Time) {
	queued := false
	c.mu.Lock()
	for _, e := range c.waiting {
		if !now.Before(e.due) {
			c.unwaitLocked(e)
			c.queueLocked(e)
			queued = true
		}
	}
	for c.heldBytes > c.opts.MaxHeldBytes && len(c.heldOrder) > 0 {
		id := c.heldOrder[0]
		c.heldOrder = c.heldOrder[1:]
		if e := c.entries[id]; e != nil && e.held {
			c.unholdLocked(e)
			c.queueLocked(e)
			c.stats.heldUploaded.Add(1)
			queued = true
		}
	}
	if len(c.heldOrder) > 2*c.heldCount+1024 {
		kept := c.heldOrder[:0]
		for _, id := range c.heldOrder {
			if e := c.entries[id]; e != nil && e.held {
				kept = append(kept, id)
			}
		}
		c.heldOrder = kept
	}
	c.mu.Unlock()
	if queued {
		c.signalFlush()
		c.signalPack()
	}
}

// hurryLocked queues every block still waiting, when the dirty budget is
// full: they go up now rather than hold writers back. It reports whether
// any was queued.
func (c *Cache) hurryLocked() bool {
	queued := len(c.waiting) > 0
	for _, e := range c.waiting {
		c.unwaitLocked(e)
		c.queueLocked(e)
	}
	return queued
}
