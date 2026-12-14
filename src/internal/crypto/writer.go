package crypto

import (
	"context"
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Writer encrypts a new file as it is written, storing each block in Layer 1
// as soon as it is full. It is an io.Writer; Close returns the metadata
// Layer 3 records for the file. A Writer is not safe for concurrent use.
type Writer struct {
	e      *Engine
	ctx    context.Context
	key    FileKey
	dek    []byte
	buf    []byte
	blocks []BlockRef
	size   int64
	added  []blockstore.BlockID
	err    error
	done   bool
}

// Create starts a new file with a fresh data key. ctx governs every block
// write, and carries the durability profile (blockstore.WithProfile).
func (e *Engine) Create(ctx context.Context) (*Writer, error) {
	fk, dek, err := e.newFileKey(ctx)
	if err != nil {
		return nil, err
	}
	return &Writer{e: e, ctx: ctx, key: fk, dek: dek, buf: make([]byte, 0, e.geom.block)}, nil
}

// Write implements io.Writer. After the first error every call returns it.
func (w *Writer) Write(p []byte) (int, error) {
	if w.done {
		return 0, ErrClosed
	}
	if w.err != nil {
		return 0, w.err
	}
	n := len(p)
	for len(p) > 0 {
		take := min(len(p), int(w.e.geom.block)-len(w.buf))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		if int64(len(w.buf)) == w.e.geom.block {
			if err := w.flush(); err != nil {
				return 0, err // the writer is unusable now; nothing is guaranteed stored
			}
		}
	}
	return n, nil
}

func (w *Writer) flush() error {
	ref, err := w.e.storeBlock(w.ctx, w.e.geom, w.key, w.dek, int64(len(w.blocks)), w.buf)
	if err != nil {
		w.err = err
		return err
	}
	if !ref.IsHole() {
		w.added = append(w.added, ref.ID)
	}
	w.blocks = append(w.blocks, ref)
	w.size += int64(len(w.buf))
	w.buf = w.buf[:0]
	return nil
}

// Close stores the final partial block and returns the file's metadata. On
// error, Added lists the blocks already stored, for the caller to release.
func (w *Writer) Close() (FileMeta, error) {
	if w.done {
		return FileMeta{}, ErrClosed
	}
	if w.err != nil {
		return FileMeta{}, w.err
	}
	if len(w.buf) > 0 {
		if err := w.flush(); err != nil {
			return FileMeta{}, err
		}
	}
	w.done = true
	clear(w.dek)
	m := w.e.newMeta(w.key)
	m.Size, m.Blocks = w.size, w.blocks
	return m, nil
}

// Added lists the blocks stored so far, in order.
func (w *Writer) Added() []blockstore.BlockID {
	return append([]blockstore.BlockID(nil), w.added...)
}

// Abort abandons the file and deletes the blocks it stored. They are safe to
// delete: every block was sealed under a fresh random salt, so no other file
// can reference it.
func (w *Writer) Abort() error {
	if w.done {
		return ErrClosed
	}
	w.done = true
	clear(w.dek)
	var errs []error
	for _, id := range w.added {
		if err := w.e.store.Delete(context.WithoutCancel(w.ctx), id); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("crypto: abort: %d blocks not deleted: %w", len(errs), errs[0])
	}
	return nil
}

// NewFile returns a new, empty file: its own data key, and blocks of block
// bytes -- BlockPlainSize, SmallBlockPlainSize, or any whole number of
// frames that fits a block. Its blocks are then written with WriteBlocks.
func (e *Engine) NewFile(ctx context.Context, block int64) (FileMeta, error) {
	frames := block / e.geom.plain
	if block <= 0 || block%e.geom.plain != 0 {
		return FileMeta{}, fmt.Errorf("crypto: blocks of %d bytes: not a whole number of %d-byte frames", block, e.geom.plain)
	}
	if _, err := newGeometry(e.frameSize, int(frames)); err != nil {
		return FileMeta{}, fmt.Errorf("crypto: %w", err)
	}
	fk, dek, err := e.newFileKey(ctx)
	if err != nil {
		return FileMeta{}, err
	}
	clear(dek)
	m := e.newMeta(fk)
	m.BlockFrames = int(frames)
	return m, m.Validate()
}

// Write encrypts and stores data as a new file in one call. On error the
// blocks already stored are returned for the caller to release.
func (e *Engine) Write(ctx context.Context, data []byte) (FileMeta, []blockstore.BlockID, error) {
	w, err := e.Create(ctx)
	if err != nil {
		return FileMeta{}, nil, err
	}
	if _, err := w.Write(data); err != nil {
		return FileMeta{}, w.Added(), err
	}
	m, err := w.Close()
	if err != nil {
		return FileMeta{}, w.Added(), err
	}
	return m, w.Added(), nil
}
