package cache

import (
	"context"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Settling blocks for the pool's journal (ADR-0066). A batch of record
// changes may go up only once every block its records name is uploaded.
// The journal takes the blocks not yet uploaded right after it reads the
// records -- some it does not need, but none it needs is missed -- and
// Settle uploads them, without waiting their turn.

// Pending returns the blocks not yet uploaded that something may refer
// to: dirty, and not held back for nothing referring to them (ADR-0035).
func (c *Cache) Pending() []blockstore.BlockID {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []blockstore.BlockID
	for id, e := range c.entries {
		if e.dirty && !e.held {
			out = append(out, id)
		}
	}
	return out
}

// Settle uploads each of ids still dirty now: one waiting after a sync or
// queued goes at once, and small ones go in a pack at once (ADR-0022). It
// returns once none of them is dirty, held back or gone, trying failed
// uploads again until ctx is done.
func (c *Cache) Settle(ctx context.Context, ids []blockstore.BlockID) error {
	// still returns the blocks of ids not yet uploaded, and a channel
	// closed once more dirty bytes are freed.
	still := func() (big, small []blockstore.BlockID, freed chan struct{}, closed bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, id := range ids {
			e := c.entries[id]
			if e == nil || !e.dirty || e.held {
				continue
			}
			if c.isSmall(e.size) {
				small = append(small, id)
			} else {
				big = append(big, id)
			}
		}
		return big, small, c.dirtyFreed, c.closed
	}
	kick := func(big, small []blockstore.BlockID) error {
		if len(small) > 0 {
			c.mu.Lock()
			c.packForce = true
			c.mu.Unlock()
			c.signalPack()
		}
		if len(big) > 0 {
			// Upload's failures are tried again: by the next kick.
			if err := c.Upload(ctx, big); err != nil && ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return nil
	}
	retry := time.NewTicker(max(c.opts.FlushRetryBase, 50*time.Millisecond))
	defer retry.Stop()
	big, small, freed, closed := still()
	if closed {
		return ErrClosed
	}
	if err := kick(big, small); err != nil {
		return err
	}
	for {
		big, small, freed, closed = still()
		switch {
		case closed:
			return ErrClosed
		case len(big) == 0 && len(small) == 0:
			return nil
		}
		select {
		case <-freed:
		case <-retry.C:
			if err := kick(big, small); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
