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
// On error the returned Update's Added lists blocks already stored, for the
// caller to release; Meta is then zero.
func (e *Engine) WriteAt(ctx context.Context, meta FileMeta, data []byte, off int64) (Update, error) {
	if off < 0 {
		return Update{}, fmt.Errorf("%w: negative offset %d", ErrInvalidRange, off)
	}
	if len(data) == 0 {
		return Update{Meta: meta.Clone()}, meta.Validate()
	}
	return e.modify(ctx, meta, max(meta.Size, off+int64(len(data))), off, data)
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
	return e.modify(ctx, meta, size, size, nil)
}

// modify produces a version of size newSize with data written at off. Block
// boundaries never move: block i always covers plaintext [i*B, (i+1)*B).
func (e *Engine) modify(ctx context.Context, meta FileMeta, newSize, off int64, data []byte) (Update, error) {
	f, err := e.Open(ctx, meta)
	if err != nil {
		return Update{}, err
	}
	g := f.geom // the file's own geometry: block boundaries are part of it
	oldN, newN := int64(len(meta.Blocks)), g.blocks(newSize)
	end := off + int64(len(data))

	var up Update
	blocks := make([]BlockRef, newN)
	for i := int64(0); i < newN; i++ {
		bStart := i * g.block
		newLen := g.blockPlain(newSize, i)
		oldLen := int64(0)
		if i < oldN {
			oldLen = g.blockPlain(meta.Size, i)
		}
		written := len(data) > 0 && off < bStart+newLen && end > bStart
		if !written && newLen == oldLen {
			if i < oldN {
				blocks[i] = meta.Blocks[i] // untouched
			} // else: a whole block of the gap -- a hole
			continue
		}

		plain := make([]byte, newLen)
		if i < oldN && !meta.Blocks[i].IsHole() {
			keep := min(oldLen, newLen)
			if !written || off > bStart || end < bStart+keep {
				// Part of the old content survives: read it (verified).
				if err := f.read(ctx, plain[:keep], bStart); err != nil {
					return Update{Added: up.Added}, err
				}
			}
		}
		if written {
			lo, hi := max(off, bStart), min(end, bStart+newLen)
			copy(plain[lo-bStart:hi-bStart], data[lo-off:hi-off])
		}
		ref, err := e.storeBlock(ctx, g, meta.Key, f.dek, i, plain)
		if err != nil {
			return Update{Added: up.Added}, err
		}
		blocks[i] = ref
		if !ref.IsHole() {
			up.Added = append(up.Added, ref.ID)
		}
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
