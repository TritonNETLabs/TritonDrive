package crypto

import (
	"context"
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Update is the result of a copy-on-write change: the new file version's
// metadata, and the block lifetime changes Layer 3 must record (ADR-0009).
// The old version stays readable until Layer 3 releases its blocks.
type Update struct {
	Meta FileMeta
	// Added are blocks newly stored for Meta.
	Added []blockstore.BlockID
	// Removed are blocks of the old version that Meta no longer references.
	// Other versions (snapshots) may still; Layer 3 decides when to delete.
	Removed []blockstore.BlockID
}

// WriteAt writes data at off, returning the new file version. Only the
// blocks the write touches are re-encrypted, each under a fresh salt; a write
// past the end extends the file, and whole blocks of the gap become holes.
// The blocks are stored at once, up to Options.ParallelPuts (ADR-0069).
// On error the returned Update's Added lists blocks already stored, for the
// caller to release; Meta is then zero.
func (e *Engine) WriteAt(ctx context.Context, meta FileMeta, data []byte, off int64) (Update, error) {
	return e.WriteBlocks(ctx, meta, []BlockWrite{{Off: off, Data: data}})
}

// BlockWrite is one of WriteBlocks' writes: Data at Off, its blocks stored
// under Ctx -- which names their profile, and whether they may wait (Layer
// 1's options). A nil Ctx is WriteBlocks' own.
type BlockWrite struct {
	Ctx  context.Context
	Off  int64
	Data []byte
}

// WriteBlocks makes the writes, as WriteAt would one after another, and
// returns one new version. The blocks they touch are stored at once, up to
// Options.ParallelPuts (ADR-0069); a block none touches that is stored again
// -- the old last block, grown -- goes under ctx. No two writes may touch
// the same block. On error the returned Update's Added lists blocks already
// stored, for the caller to release; Meta is then zero.
func (e *Engine) WriteBlocks(ctx context.Context, meta FileMeta, writes []BlockWrite) (Update, error) {
	size := meta.Size
	ws := make([]BlockWrite, 0, len(writes))
	for _, w := range writes {
		if w.Off < 0 {
			return Update{}, fmt.Errorf("%w: negative offset %d", ErrInvalidRange, w.Off)
		}
		if len(w.Data) == 0 {
			continue
		}
		if w.Ctx == nil {
			w.Ctx = ctx
		}
		size = max(size, w.Off+int64(len(w.Data)))
		ws = append(ws, w)
	}
	if len(ws) == 0 {
		return Update{Meta: meta.Clone()}, meta.Validate()
	}
	return e.modify(ctx, meta, size, ws)
}

// Truncate changes the file's size. Shrinking drops whole blocks past the new
// end and re-encrypts the new last block; growing re-encrypts the old last
// block with zeros appended and adds holes.
func (e *Engine) Truncate(ctx context.Context, meta FileMeta, size int64) (Update, error) {
	if size < 0 {
		return Update{}, fmt.Errorf("%w: negative size %d", ErrInvalidRange, size)
	}
	if size == meta.Size {
		return Update{Meta: meta.Clone()}, meta.Validate()
	}
	return e.modify(ctx, meta, size, nil)
}

// modify produces a version of size newSize with the writes made. Block
// boundaries never move: block i always covers plaintext [i*B, (i+1)*B).
// Blocks are made one after another, in order, and stored at once.
func (e *Engine) modify(ctx context.Context, meta FileMeta, newSize int64, writes []BlockWrite) (Update, error) {
	f, err := e.Open(ctx, meta)
	if err != nil {
		return Update{}, err
	}
	g := f.geom // the file's own geometry: block boundaries are part of it
	oldN, newN := int64(len(meta.Blocks)), g.blocks(newSize)

	// The write touching each block.
	touched := map[int64]int{}
	for k, w := range writes {
		for i := w.Off / g.block; i <= (w.Off+int64(len(w.Data))-1)/g.block; i++ {
			if _, ok := touched[i]; ok {
				return Update{}, fmt.Errorf("%w: two writes touch block %d", ErrInvalidRange, i)
			}
			touched[i] = k
		}
	}

	blocks := make([]BlockRef, newN)
	st := e.newStorer(g, meta.Key, f.dek)
	for i := int64(0); i < newN && !st.failed(); i++ {
		bStart := i * g.block
		newLen := g.blockPlain(newSize, i)
		oldLen := int64(0)
		if i < oldN {
			oldLen = g.blockPlain(meta.Size, i)
		}
		k, written := touched[i]
		if !written && newLen == oldLen {
			if i < oldN {
				blocks[i] = meta.Blocks[i] // untouched
			} // else: a whole block of the gap -- a hole
			continue
		}

		plain := make([]byte, newLen)
		bctx := ctx
		var w BlockWrite
		if written {
			w, bctx = writes[k], writes[k].Ctx
		}
		end := w.Off + int64(len(w.Data))
		if i < oldN && !meta.Blocks[i].IsHole() {
			keep := min(oldLen, newLen)
			if !written || w.Off > bStart || end < bStart+keep {
				// Part of the old content survives: read it (verified).
				if err := f.read(ctx, plain[:keep], bStart); err != nil {
					st.fail(err)
					break
				}
			}
		}
		if written {
			lo, hi := max(w.Off, bStart), min(end, bStart+newLen)
			copy(plain[lo-bStart:hi-bStart], w.Data[lo-w.Off:hi-w.Off])
		}
		st.store(bctx, i, plain, &blocks[i])
	}
	var up Update
	up.Added, err = st.wait()
	if err != nil {
		return Update{Added: up.Added}, err
	}

	for i := int64(0); i < oldN; i++ {
		old := meta.Blocks[i]
		if !old.IsHole() && (i >= newN || blocks[i].ID != old.ID) {
			up.Removed = append(up.Removed, old.ID)
		}
	}
	up.Meta = meta.Clone()
	up.Meta.Size, up.Meta.Blocks = newSize, blocks
	return up, nil
}
