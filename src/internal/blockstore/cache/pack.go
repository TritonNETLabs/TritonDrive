package cache

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Packing small blocks (ADR-0022). A small block is journalled like a
// write-back block -- fsync'd and recorded dirty before Put returns -- and
// waits here for others of its profile. A profile's small blocks go up as
// one pack once Target bytes have gathered, once the oldest has waited
// Linger, or at once when Flush asks. A pack that fails is retried with
// backoff; its blocks stay journalled, and readable from here, meanwhile.

func (c *Cache) signalPack() {
	select {
	case c.packSignal <- struct{}{}:
	default:
	}
}

func (c *Cache) packWorker() {
	defer c.wg.Done()
	tick := min(max(c.opts.Pack.Linger/4, 10*time.Millisecond), time.Second)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
		case <-c.packSignal:
		}
		c.packRound()
	}
}

// packRound uploads the packs that are due, up to FlushWorkers at once.
func (c *Cache) packRound() {
	type batch struct {
		profile string
		entries []*entry
	}
	now := time.Now()
	target, linger := c.opts.Pack.Target, c.opts.Pack.Linger
	c.mu.Lock()
	force := c.packForce
	c.packForce = false
	byProfile := map[string][]*entry{}
	for _, e := range c.small {
		if !e.flushing && !now.Before(e.retryAt) {
			byProfile[e.profile] = append(byProfile[e.profile], e)
		}
	}
	var due []batch
	for profile, es := range byProfile {
		slices.SortFunc(es, func(a, b *entry) int { return a.since.Compare(b.since) })
		var cur []*entry
		var size int64
		take := func(last bool) {
			// A full pack goes now; the rest only when it is due by itself.
			if len(cur) > 0 && (!last || force || size >= target || now.Sub(cur[0].since) >= linger) {
				due = append(due, batch{profile, cur})
				for _, e := range cur {
					e.flushing = true
					e.flushDone = make(chan struct{})
				}
			}
			cur, size = nil, 0
		}
		for _, e := range es {
			if len(cur) > 0 && size+e.size > target {
				take(false)
			}
			cur = append(cur, e)
			size += e.size
		}
		take(true)
	}
	c.mu.Unlock()

	sem := make(chan struct{}, c.opts.FlushWorkers)
	var wg sync.WaitGroup
	for _, b := range due {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			c.packBatch(b.profile, b.entries)
		}()
	}
	wg.Wait()
}

// packBatch uploads entries as one pack. Like flushOne, it runs without
// the blocks' locks, so reads are not held up behind the network, and a
// Delete waits on each block's flushDone.
func (c *Cache) packBatch(profile string, entries []*entry) {
	blocks := make([]blockstore.Block, 0, len(entries))
	kept := make([]*entry, 0, len(entries))
	for _, e := range entries {
		data, err := c.readBlock(e.id)
		if err == nil && blockstore.Sum(data) != e.id {
			err = blockstore.ErrCorrupt
		}
		if err != nil {
			c.finishFlush(e)
			unlock := c.locks.Lock(e.id)
			c.mu.Lock()
			still := c.entries[e.id] == e
			c.mu.Unlock()
			if still {
				// The only copy is gone or damaged; nothing can be uploaded.
				c.stats.lostDirty.Add(1)
				c.drop(e)
			}
			unlock()
			continue
		}
		blocks = append(blocks, blockstore.Block{ID: e.id, Data: data})
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		return
	}
	pctx := c.runCtx
	if profile != "" {
		pctx = blockstore.WithProfile(pctx, profile)
	}
	if err := c.packer.PutPacked(pctx, blocks); err != nil {
		c.stats.flushErrors.Add(1)
		c.mu.Lock()
		for _, e := range kept {
			e.attempts++
			e.retryAt = time.Now().Add(c.backoff(e.attempts))
		}
		c.mu.Unlock()
		for _, e := range kept {
			c.finishFlush(e)
		}
		return
	}
	c.stats.packs.Add(1)
	var cleaned []blockstore.BlockID
	c.mu.Lock()
	for _, e := range kept {
		if c.entries[e.id] == e && e.dirty {
			e.dirty, e.attempts = false, 0
			c.dirtyCount--
			c.unsmallLocked(e)
			c.stats.flushed.Add(1) // before the release wakes Flush
			c.stats.packed.Add(1)
			c.releaseDirtyLocked(e.size)
			cleaned = append(cleaned, e.id)
		}
	}
	c.mu.Unlock()
	// A crash before this lands packs the blocks again on restart; they are
	// stored already, so nothing more is uploaded.
	c.idx.markCleanAll(context.Background(), cleaned)
	for _, e := range kept {
		c.finishFlush(e)
	}
}
