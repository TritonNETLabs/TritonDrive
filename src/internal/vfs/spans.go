package vfs

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
)

// span is a byte range [lo, hi) within a block.
type span struct{ lo, hi int64 }

// spans are the bytes of a buffered block the handle knows: read from the
// committed version, or written. Sorted, disjoint and not touching; a block
// written in order is one span.
type spans []span

// add returns s with [lo, hi) added.
func (s spans) add(lo, hi int64) spans {
	if lo >= hi {
		return s
	}
	out := make(spans, 0, len(s)+1)
	for _, x := range s {
		switch {
		case x.hi < lo:
			out = append(out, x)
		case x.lo > hi:
			if lo < hi {
				out = append(out, span{lo, hi})
				lo, hi = 0, 0
			}
			out = append(out, x)
		default: // overlapping or touching: merge
			lo, hi = min(lo, x.lo), max(hi, x.hi)
		}
	}
	if lo < hi {
		out = append(out, span{lo, hi})
	}
	return out
}

// covers reports whether s holds all of [0, n).
func (s spans) covers(n int64) bool {
	return n <= 0 || len(s) > 0 && s[0].lo <= 0 && s[0].hi >= n
}

// clip returns s cut to [0, n).
func (s spans) clip(n int64) spans {
	out := slices.Clone(s)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].lo >= n {
			out = out[:i]
		} else if out[i].hi > n {
			out[i].hi = n
		}
	}
	return out
}

// ---- What commits cost ------------------------------------------------------

// Commit causes. Close, Sync and a full buffer are the VFS's own; adapters
// name finer ones for their syncs (WithCommitCause): an NFS COMMIT, a
// FUSE flush, a pause in writing.
const (
	CauseClose = "close"
	CauseSync  = "sync"
	CauseFull  = "full" // more than MaxDirtyBlocks buffered
)

type commitCauseKey struct{}

// WithCommitCause names, for the counters, why a Sync on ctx commits.
func WithCommitCause(ctx context.Context, cause string) context.Context {
	return context.WithValue(ctx, commitCauseKey{}, cause)
}

func causeOf(ctx context.Context, fallback string) string {
	if c, ok := ctx.Value(commitCauseKey{}).(string); ok && c != "" {
		return c
	}
	return fallback
}

// Kinds of block a commit writes.
const (
	BlockFull    = "full"    // every byte of the block known
	BlockTail    = "tail"    // the file's last block, known up to its end
	BlockPartial = "partial" // bytes the handle never wrote nor read: zeros, for now
)

// WriteStats counts what commits wrote: commits by cause, blocks by cause
// and kind, and blocks read back from the committed version to change part
// of them. A block committed partial or as the tail, and written again, is
// stored again -- the cost these show.
type WriteStats struct {
	Commits  map[string]uint64            `json:"commits"`
	Blocks   map[string]map[string]uint64 `json:"blocks"` // cause, then kind
	ReadBack uint64                       `json:"read_back"`
}

type writeCounters struct {
	mu       sync.Mutex
	commits  map[string]uint64
	blocks   map[string]map[string]uint64
	readBack atomic.Uint64
}

func (w *writeCounters) commit(cause string, kinds map[string]uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.commits == nil {
		w.commits, w.blocks = map[string]uint64{}, map[string]map[string]uint64{}
	}
	w.commits[cause]++
	if w.blocks[cause] == nil {
		w.blocks[cause] = map[string]uint64{}
	}
	for k, n := range kinds {
		w.blocks[cause][k] += n
	}
}

func (w *writeCounters) snapshot() WriteStats {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := WriteStats{Commits: map[string]uint64{}, Blocks: map[string]map[string]uint64{}, ReadBack: w.readBack.Load()}
	for c, n := range w.commits {
		st.Commits[c] = n
	}
	for c, kinds := range w.blocks {
		st.Blocks[c] = map[string]uint64{}
		for k, n := range kinds {
			st.Blocks[c][k] = n
		}
	}
	return st
}

// WriteStats returns the commit counters since the filesystem opened.
func (f *FS) WriteStats() WriteStats { return f.writes.snapshot() }
