package crypto

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// File is an open file version: its metadata and unwrapped data key. It is
// safe for concurrent reads.
type File struct {
	e    *Engine
	meta FileMeta
	geom geometry
	dek  []byte
}

// Open validates meta and unwraps its data key -- the only call to the KEK a
// file needs while its key stays cached.
func (e *Engine) Open(ctx context.Context, meta FileMeta) (*File, error) {
	if err := meta.Validate(); err != nil {
		return nil, err
	}
	g, _ := meta.geometry()
	dek, err := e.dek(ctx, meta.Key)
	if err != nil {
		return nil, err
	}
	return &File{e: e, meta: meta.Clone(), geom: g, dek: dek}, nil
}

// Size is the file's plaintext size.
func (f *File) Size() int64 { return f.meta.Size }

// Meta returns a copy of the file's metadata.
func (f *File) Meta() FileMeta { return f.meta.Clone() }

// ReadAt implements io.ReaderAt with a background context.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	return f.ReadAtContext(context.Background(), p, off)
}

// ReadAtContext reads len(p) bytes at off, with io.ReaderAt semantics: fewer
// bytes and io.EOF when the file ends first.
func (f *File) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidRange, off)
	}
	if off >= f.meta.Size {
		return 0, io.EOF
	}
	end := min(f.meta.Size, off+int64(len(p)))
	if err := f.read(ctx, p[:end-off], off); err != nil {
		return 0, err
	}
	if end-off < int64(len(p)) {
		return int(end - off), io.EOF
	}
	return len(p), nil
}

// ReadAt reads from the file meta describes, opening it first.
func (e *Engine) ReadAt(ctx context.Context, meta FileMeta, p []byte, off int64) (int, error) {
	f, err := e.Open(ctx, meta)
	if err != nil {
		return 0, err
	}
	return f.ReadAtContext(ctx, p, off)
}

// Read returns bytes [off, off+n) of the file meta describes. Like Layer 1,
// it is strict: a range past the end is ErrInvalidRange. n = -1 means to the
// end.
func (e *Engine) Read(ctx context.Context, meta FileMeta, off, n int64) ([]byte, error) {
	f, err := e.Open(ctx, meta)
	if err != nil {
		return nil, err
	}
	start, end, err := blockstore.ResolveRange(f.meta.Size, off, n)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRange, err)
	}
	out := make([]byte, end-start)
	if err := f.read(ctx, out, start); err != nil {
		return nil, err
	}
	return out, nil
}

// read fills dst with plaintext from off; the range lies within the file.
func (f *File) read(ctx context.Context, dst []byte, off int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g := f.geom
	end := off + int64(len(dst))
	for i := off / g.block; i*g.block < end; i++ {
		bStart := i * g.block
		bPlain := g.blockPlain(f.meta.Size, i)
		lo, hi := max(off, bStart)-bStart, min(end, bStart+bPlain)-bStart
		out := dst[bStart+lo-off : bStart+hi-off]
		ref := f.meta.Blocks[i]
		if ref.IsHole() {
			clear(out)
			continue
		}
		plain, err := f.readBlock(ctx, i, ref, bPlain, lo, hi)
		if err != nil {
			return err
		}
		copy(out, plain[lo-(lo/g.plain)*g.plain:])
	}
	return nil
}

// readBlock returns the plaintext of the frames of block i that cover block
// offsets [lo, hi), fetching only those frames. If they fail authentication
// it re-reads the whole block, which Layer 1 verifies and heals (ADR-0007).
func (f *File) readBlock(ctx context.Context, i int64, ref BlockRef, bPlain, lo, hi int64) ([]byte, error) {
	g := f.geom
	aead, err := deriveAEAD(f.dek, ref.Salt, blockKeyInfo, f.meta.Key.ID)
	if err != nil {
		return nil, err
	}
	first := uint64(i * g.frames)
	f0, f1 := lo/g.plain, (hi-1)/g.plain
	ctOff := f0 * g.frame
	ctLen := (f1-f0)*g.frame + g.framePlain(bPlain, f1) + TagOverhead

	if f.e.store == nil {
		return nil, ErrNoStore
	}
	f.e.stats.blocksRead.Add(1)
	ct, err := f.e.store.Get(ctx, ref.ID, ctOff, ctLen)
	if err == nil {
		plain, oerr := openFrames(aead, g, f.meta.Key.ID, first, bPlain, f0, f1, ct)
		if oerr == nil {
			return plain, nil
		}
	} else if !errors.Is(err, blockstore.ErrInvalidRange) {
		return nil, fmt.Errorf("crypto: read block %d: %w", i, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// The range was wrong or did not authenticate: read the whole block,
	// which Layer 1 checks against its id and rebuilds from redundancy.
	f.e.stats.rangeFallbacks.Add(1)
	f.e.stats.blocksRead.Add(1)
	whole, err := f.e.store.Get(ctx, ref.ID, 0, -1)
	if err != nil {
		return nil, fmt.Errorf("crypto: read block %d: %w", i, err)
	}
	if int64(len(whole)) != g.cipherLen(bPlain) {
		f.e.stats.authFailures.Add(1)
		return nil, fmt.Errorf("%w: block %d is %d bytes, metadata says %d", ErrAuth, i, len(whole), g.cipherLen(bPlain))
	}
	end := min(int64(len(whole)), ctOff+ctLen)
	plain, err := openFrames(aead, g, f.meta.Key.ID, first, bPlain, f0, f1, whole[ctOff:end])
	if err != nil {
		f.e.stats.authFailures.Add(1)
		return nil, fmt.Errorf("%w: block %d: %v", ErrAuth, i, err)
	}
	return plain, nil
}

// IsHole reports whether block i of the file is a hole: zeros stored
// nowhere, because nothing was written there or zeros were.
func (f *File) IsHole(i int64) bool {
	return i >= 0 && i < int64(len(f.meta.Blocks)) && f.meta.Blocks[i].IsHole()
}
