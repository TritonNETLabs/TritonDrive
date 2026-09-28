package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/crypto"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/meta"
)

// File is an open file. ReadAt and WriteAt may be called concurrently;
// Read, Write and Seek share one offset. Methods without a context use the
// one the file was opened with, minus its cancellation.
//
// Writes are buffered per block and become visible to other handles when
// committed: on Sync, on Close, and whenever more than MaxDirtyBlocks are
// buffered. A file larger than that is therefore published in stages. A
// commit for a full buffer takes only the blocks whose every byte the handle
// knows, keeping the ones still being written: a block stored before it is
// complete is stored again once it is.
type File struct {
	v     *Volume
	ino   int64
	path  string
	mode  fs.FileMode
	read  bool
	write bool
	app   bool
	ctx   context.Context
	// protocol is the opener's: other protocols' locks bind the handle,
	// unless checked is false -- a snapshot's file, which nobody locks.
	protocol string
	checked  bool

	mu       sync.RWMutex
	reader   *crypto.File                // the committed version this handle reads; nil if empty
	ahead    *crypto.ReadAhead           // reads reader for this handle, fetching ahead
	content  []byte                      // that version, encoded; nil if never committed
	baseSize int64                       // its size
	block    int64                       // plaintext bytes per block
	size     int64                       // this handle's size, including buffered writes
	truncTo  int64                       // smallest size truncated to since the last commit; -1 none
	dirty    map[int64][]byte            // buffered blocks by index, each from the block's start
	filled   map[int64]spans             // the bytes of each buffered block read or written
	waits    map[blockstore.BlockID]bool // blocks a sync stored, perhaps still waiting to go up (ADR-0035)
	rewrites map[int64]bool              // buffered blocks read back to change part of them
	halves   map[int64]spans             // blocks committed half written: the bytes the handle knew of each
	synced   bool                        // the handle has synced: its commits may let blocks wait
	keep     int                         // blocks still being written a full buffer keeps; 0 MaxDirtyBlocks
	mtime    time.Time
	changed  bool
	closed   bool

	pos sync.Mutex
	off int64
}

func (v *Volume) newFile(ctx context.Context, n meta.Inode, p string, flag int) (*File, error) {
	acc := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	f := &File{
		v: v, ino: n.ID, path: p, mode: fs.FileMode(n.Mode) & fs.ModePerm,
		read: acc != os.O_WRONLY, write: acc != os.O_RDONLY, app: flag&os.O_APPEND != 0,
		ctx: context.WithoutCancel(ctx), truncTo: -1, dirty: map[int64][]byte{}, filled: map[int64]spans{}, waits: map[blockstore.BlockID]bool{}, rewrites: map[int64]bool{}, halves: map[int64]spans{}, mtime: n.MTime,
		protocol: ActorOf(ctx).Protocol, checked: v.at == nil,
	}
	if err := f.setBase(ctx, n.Content); err != nil {
		return nil, err
	}
	if f.write && flag&os.O_TRUNC != 0 && f.size > 0 {
		f.truncTo, f.size, f.changed, f.mtime = 0, 0, true, v.fs.opts.Now()
	}
	return f, nil
}

// setBase makes content the committed version the handle reads from.
func (f *File) setBase(ctx context.Context, content []byte) error {
	f.closeAhead()
	f.content, f.reader, f.ahead, f.baseSize = content, nil, nil, 0
	f.block = f.v.fs.engine.BlockPlainSize()
	if content != nil {
		var m crypto.FileMeta
		if err := m.UnmarshalBinary(content); err != nil {
			return fmt.Errorf("vfs: file %s: %w", f.path, err)
		}
		r, err := f.v.fs.engine.Open(ctx, m)
		if err != nil {
			return fmt.Errorf("vfs: file %s: %w", f.path, err)
		}
		f.reader, f.ahead, f.baseSize, f.block = r, r.ReadAhead(), m.Size, m.BlockPlainSize()
	}
	f.size = f.baseSize
	return nil
}

// Name returns the path the file was opened with.
func (f *File) Name() string { return f.path }

// Size returns the file's size as this handle sees it.
func (f *File) Size() int64 {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.size
}

// Stat describes the file as this handle sees it.
func (f *File) Stat() (fs.FileInfo, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.closed {
		return nil, f.err("stat", fs.ErrClosed)
	}
	return Entry{Name: path.Base(f.path), Size: f.size, Mode: f.mode, ModTime: f.mtime}.FileInfo(), nil
}

func (f *File) err(op string, err error) error {
	if err == nil {
		return nil
	}
	return &fs.PathError{Op: op, Path: f.path, Err: mapErr(err)}
}

// validBase is how much of the committed version is still part of the file.
func (f *File) validBase() int64 {
	if f.truncTo >= 0 && f.truncTo < f.baseSize {
		return f.truncTo
	}
	return f.baseSize
}

// ---- Reading ----------------------------------------------------------------

// ReadAt implements io.ReaderAt.
func (f *File) ReadAt(p []byte, off int64) (int, error) { return f.ReadAtContext(f.ctx, p, off) }

// ReadAtContext reads len(p) bytes at off, returning io.EOF with fewer bytes
// at the end of the file.
func (f *File) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	switch {
	case f.closed:
		return 0, f.err("read", fs.ErrClosed)
	case f.v.fs.unlocked(f.v.rec.ID) != nil:
		return 0, f.err("read", ErrVolumeLocked)
	case !f.read:
		return 0, f.err("read", fs.ErrPermission)
	case off < 0:
		return 0, f.err("read", fs.ErrInvalid)
	case off >= f.size:
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	n := min(int64(len(p)), f.size-off)
	if f.checked {
		if err := f.v.fs.filelocks.check(f.ino, f.protocol, off, off+n-1, false); err != nil {
			return 0, f.err("read", err)
		}
	}
	end, valid := off+n, f.validBase()
	for pos := off; pos < end; {
		start := pos / f.block * f.block
		hi := min(end, start+f.block)
		dst := p[pos-off : hi-off]
		if buf, ok := f.dirty[start/f.block]; ok {
			c := 0
			if pos-start < int64(len(buf)) {
				c = copy(dst, buf[pos-start:])
			}
			clear(dst[c:])
		} else {
			m := max(0, min(valid-pos, hi-pos))
			if m > 0 {
				if _, err := f.ahead.ReadAtContext(ctx, dst[:m], pos); err != nil && err != io.EOF {
					return int(pos - off), f.err("read", err)
				}
			}
			clear(dst[m:])
		}
		pos = hi
	}
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

// Read implements io.Reader.
func (f *File) Read(p []byte) (int, error) {
	f.pos.Lock()
	defer f.pos.Unlock()
	n, err := f.ReadAt(p, f.off)
	f.off += int64(n)
	if err == io.EOF && n > 0 {
		err = nil
	}
	return n, err
}

// Seek implements io.Seeker.
func (f *File) Seek(offset int64, whence int) (int64, error) {
	f.pos.Lock()
	defer f.pos.Unlock()
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		offset += f.Size()
	default:
		return 0, f.err("seek", fs.ErrInvalid)
	}
	if offset < 0 {
		return 0, f.err("seek", fs.ErrInvalid)
	}
	f.off = offset
	return offset, nil
}

// ---- Writing ----------------------------------------------------------------

// grow extends b to n bytes of zeros, never beyond limit's capacity.
func grow(b []byte, n, limit int64) []byte {
	if int64(len(b)) >= n {
		return b
	}
	if int64(cap(b)) >= n {
		old := len(b)
		b = b[:n]
		clear(b[old:])
		return b
	}
	nb := make([]byte, n, min(limit, max(n, 2*int64(cap(b)))))
	copy(nb, b)
	return nb
}

// buffer returns block i's buffer, creating it from the committed version
// when load is set and the block is not buffered yet. A new buffer's known
// bytes are those read. Not known, as a writer out of order may yet fill
// them: zeros past the committed version; a hole in it -- the gap such a
// writer leaves when it commits a block beyond -- and of a block the handle
// committed half written, the bytes it did not know then.
func (f *File) buffer(ctx context.Context, i int64, load bool) ([]byte, error) {
	if buf, ok := f.dirty[i]; ok {
		return buf, nil
	}
	start := i * f.block
	keep := max(0, min(f.block, f.size-start))
	buf := make([]byte, keep)
	f.filled[i] = nil
	delete(f.rewrites, i)
	n := max(0, min(keep, f.validBase()-start))
	switch {
	case !load || n == 0:
	case f.reader.IsHole(i):
		f.filled[i] = f.halves[i].clip(n) // zeros, as buf is
	default:
		if _, err := f.reader.ReadAtContext(ctx, buf[:n], start); err != nil && err != io.EOF {
			return nil, err
		}
		if s, ok := f.halves[i]; ok {
			f.filled[i] = s.clip(n)
		} else {
			f.filled[i] = spans{{0, n}}
			f.rewrites[i] = true
		}
		f.v.fs.writes.readBack.Add(1)
	}
	return buf, nil
}

// WriteAt implements io.WriterAt.
func (f *File) WriteAt(p []byte, off int64) (int, error) { return f.WriteAtContext(f.ctx, p, off) }

// WriteAtContext writes p at off, extending the file as needed.
func (f *File) WriteAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	// Others sharing the handle see the write at once (ADR-0043).
	done, err := f.v.fs.guard(ctx, f.ino)
	if err != nil {
		return 0, f.err("write", err)
	}
	defer done()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.closed:
		return 0, f.err("write", fs.ErrClosed)
	case f.v.fs.unlocked(f.v.rec.ID) != nil:
		return 0, f.err("write", ErrVolumeLocked)
	case !f.write:
		return 0, f.err("write", fs.ErrPermission)
	case off < 0:
		return 0, f.err("write", fs.ErrInvalid)
	case len(p) == 0:
		return 0, nil
	}
	end := off + int64(len(p))
	if f.checked {
		if err := f.v.fs.filelocks.check(f.ino, f.protocol, off, end-1, true); err != nil {
			return 0, f.err("write", err)
		}
	}
	for start := off / f.block * f.block; start < end; start += f.block {
		lo, hi := max(off, start), min(end, start+f.block)
		held := max(0, min(f.block, f.size-start))
		// Load committed content unless this write replaces all of it.
		buf, err := f.buffer(ctx, start/f.block, lo > start || hi < start+held)
		if err != nil {
			return int(lo - off), f.err("write", err)
		}
		buf = grow(buf, hi-start, f.block)
		copy(buf[lo-start:], p[lo-off:hi-off])
		f.dirty[start/f.block] = buf
		f.filled[start/f.block] = f.filled[start/f.block].add(lo-start, hi-start)
	}
	f.size = max(f.size, end)
	f.changed, f.mtime = true, f.v.fs.opts.Now()
	if len(f.dirty) > f.v.fs.opts.MaxDirtyBlocks {
		if err := f.commitFull(ctx); err != nil {
			return len(p), f.err("write", err)
		}
	}
	return len(p), nil
}

// complete reports whether the handle knows every byte of buffered block i.
func (f *File) complete(i int64) bool { return f.filled[i].covers(f.block) }

// commitFull commits for a full buffer: the complete blocks, keeping those
// still being written -- unless more of those are buffered than the handle
// keeps, when it commits everything. Called with f.mu held.
func (f *File) commitFull(ctx context.Context) error {
	n := 0
	for i := range f.dirty {
		if f.complete(i) {
			n++
		}
	}
	switch {
	case len(f.dirty)-n > max(f.keep, f.v.fs.opts.MaxDirtyBlocks):
		return f.commit(ctx, CauseFull, nil, f.synced)
	case n == 0:
		return nil // only blocks being written, as many as the handle keeps
	}
	return f.commit(ctx, CauseFull, f.complete, f.synced)
}

// KeepWriting lets a full buffer keep up to n blocks still being written,
// rather than MaxDirtyBlocks, before it commits them unfinished. A handle
// that several writers share at once, each filling blocks of its own --
// an S3 upload's staging file -- needs a few for each writer: committed
// half written, a block is stored again once it is complete.
func (f *File) KeepWriting(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keep = n
}

// SetModTime makes the handle's next commit record t as the file's
// modification time, as if its writes so far had been made then; a later
// write sets its own time, as on POSIX. It reports false, changing nothing,
// when the handle has nothing to commit: the caller sets the file's time
// itself. A mount uses it so that setting the time of a file still being
// written does not commit the blocks being written.
func (f *File) SetModTime(t time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || !f.changed {
		return false
	}
	f.mtime = t
	return true
}

// Write implements io.Writer. With O_APPEND every write goes to the end.
func (f *File) Write(p []byte) (int, error) {
	f.pos.Lock()
	defer f.pos.Unlock()
	if f.app {
		f.off = f.Size()
	}
	n, err := f.WriteAt(p, f.off)
	f.off += int64(n)
	return n, err
}

// Truncate changes the file's size.
func (f *File) Truncate(size int64) error {
	done, err := f.v.fs.guard(f.ctx, f.ino)
	if err != nil {
		return f.err("truncate", err)
	}
	defer done()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.closed:
		return f.err("truncate", fs.ErrClosed)
	case f.v.fs.unlocked(f.v.rec.ID) != nil:
		return f.err("truncate", ErrVolumeLocked)
	case !f.write:
		return f.err("truncate", fs.ErrPermission)
	case size < 0:
		return f.err("truncate", fs.ErrInvalid)
	}
	if f.checked && size != f.size {
		if err := f.v.fs.filelocks.check(f.ino, f.protocol, min(size, f.size), max(size, f.size)-1, true); err != nil {
			return f.err("truncate", err)
		}
	}
	if size < f.size {
		for i, s := range f.halves {
			if start := i * f.block; start >= size {
				delete(f.halves, i)
			} else {
				f.halves[i] = s.clip(size - start)
			}
		}
		for i, buf := range f.dirty {
			start := i * f.block
			if start >= size {
				delete(f.dirty, i)
				delete(f.filled, i)
				delete(f.rewrites, i)
			} else if start+int64(len(buf)) > size {
				f.dirty[i] = buf[:size-start]
				f.filled[i] = f.filled[i].clip(size - start)
			}
		}
		if f.truncTo < 0 || size < f.truncTo {
			f.truncTo = size
		}
	}
	f.size = size
	f.changed, f.mtime = true, f.v.fs.opts.Now()
	return nil
}

// Sync commits buffered writes.
func (f *File) Sync() error { return f.SyncContext(f.ctx) }

// SyncContext commits buffered writes. They are durable when it returns,
// but the blocks it stores may wait on the cache's disk for a few seconds
// before they go up (ADR-0035): a writer that syncs before it is done may
// replace them, and those it replaces never go up. Close and Flush store
// what is still waiting.
func (f *File) SyncContext(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return f.err("sync", fs.ErrClosed)
	}
	f.synced = true
	return f.err("sync", f.commit(ctx, causeOf(ctx, CauseSync), nil, true))
}

// SyncRangeContext is SyncContext for the bytes [off, off+n) alone: it
// commits the buffered blocks holding any of them, keeping the rest
// buffered. A writer sharing the handle with others makes its own writes
// durable without storing theirs half written.
func (f *File) SyncRangeContext(ctx context.Context, off, n int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return f.err("sync", fs.ErrClosed)
	}
	f.synced = true
	if n <= 0 {
		return nil
	}
	lo, hi := off/f.block, (off+n-1)/f.block
	in := func(i int64) bool { return i >= lo && i <= hi }
	for i := range f.dirty {
		if in(i) {
			return f.err("sync", f.commit(ctx, causeOf(ctx, CauseSync), in, true))
		}
	}
	if f.truncTo >= 0 {
		return f.err("sync", f.commit(ctx, causeOf(ctx, CauseSync), in, true))
	}
	return nil // committed already, by a full buffer
}

// FlushContext commits buffered writes and stores in the pool what the
// handle's syncs left waiting, as Close does, keeping the handle open: a
// mount flushes as each descriptor of a file closes.
func (f *File) FlushContext(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return f.err("flush", fs.ErrClosed)
	}
	err := f.commit(ctx, causeOf(ctx, CauseClose), nil, false)
	if err == nil {
		err = f.storeWaiting(ctx)
	}
	return f.err("flush", err)
}

// Close commits buffered writes and closes the handle. The handle is closed
// even if the commit fails.
func (f *File) Close() error { return f.CloseContext(f.ctx) }

// CloseContext is Close with a context for the final commit. What the
// handle's syncs left waiting is stored in the pool before it returns.
func (f *File) CloseContext(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return f.err("close", fs.ErrClosed)
	}
	err := f.commit(ctx, CauseClose, nil, false)
	if err == nil {
		err = f.storeWaiting(ctx)
	}
	f.closeAhead()
	f.closed, f.dirty, f.filled, f.reader, f.ahead = true, nil, nil, nil, nil
	return f.err("close", err)
}

// waiter returns the pool as a blockstore.Waiter, if it is one.
func (f *File) waiter() (blockstore.Waiter, bool) {
	w, ok := f.v.fs.blocks.(blockstore.Waiter)
	return w, ok
}

// referenced splits blocks into those something still refers to -- this
// file, another, a snapshot -- and those nothing does. A block whose count
// cannot be read counts as referenced.
func (f *File) referenced(ctx context.Context, ids []blockstore.BlockID) (kept, gone []blockstore.BlockID) {
	for _, id := range ids {
		if n, err := f.v.fs.meta.Refs(ctx, id); err == nil && n == 0 {
			gone = append(gone, id)
		} else {
			kept = append(kept, id)
		}
	}
	return kept, gone
}

// cancelReplaced tells the pool that blocks a sync stored and a later
// commit replaced need never go up, if nothing else refers to them.
// Called with f.mu held, after the commit that replaced them.
func (f *File) cancelReplaced(ctx context.Context, ids []blockstore.BlockID) {
	w, ok := f.waiter()
	if !ok || len(ids) == 0 {
		return
	}
	for _, id := range ids {
		delete(f.waits, id)
	}
	if _, gone := f.referenced(context.WithoutCancel(ctx), ids); len(gone) > 0 {
		w.Cancel(gone)
	}
}

// storeWaiting stores in the pool the blocks the handle's syncs left
// waiting that something still refers to, and lets the rest go. Called
// with f.mu held.
func (f *File) storeWaiting(ctx context.Context) error {
	w, ok := f.waiter()
	if !ok || len(f.waits) == 0 {
		clear(f.waits)
		return nil
	}
	ids := make([]blockstore.BlockID, 0, len(f.waits))
	for id := range f.waits {
		ids = append(ids, id)
	}
	clear(f.waits)
	up, gone := f.referenced(context.WithoutCancel(ctx), ids)
	if len(gone) > 0 {
		w.Cancel(gone)
	}
	// A failed upload goes on in the background; the error says the file
	// is not in the pool yet.
	return w.Upload(ctx, up)
}

// Abort closes the handle, discarding writes not yet committed.
func (f *File) Abort() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeAhead()
	f.closed, f.dirty, f.filled, f.reader, f.ahead = true, nil, nil, nil, nil
}

// closeAhead ends the reader of the committed version, which cancels its
// fetching ahead. Called with f.mu held.
func (f *File) closeAhead() {
	if f.ahead != nil {
		f.ahead.Close()
	}
}

// commit publishes the handle's changes as a new version: all of them, or,
// when only is set, the buffered blocks it picks, with any truncation, the
// rest staying buffered. Called with f.mu held. On failure the changes stay
// buffered. cause is for the counters.
func (f *File) commit(ctx context.Context, cause string, only func(int64) bool, wait bool) error {
	if !f.changed {
		return nil
	}
	fsys := f.v.fs
	// Buffered writes are not lost to a guard: it is waited for, and its
	// failing does not fail the commit.
	done, gerr := fsys.guard(context.WithoutCancel(ctx), f.ino)
	if gerr != nil {
		done = unguarded
	}
	defer done()
	unlock := fsys.locks.Lock(f.ino)
	defer unlock()

	n, err := fsys.meta.Get(ctx, f.ino)
	if errors.Is(err, fs.ErrNotExist) {
		// Deleted while open: like an unlinked POSIX file, the writes go
		// nowhere.
		f.dirty, f.filled, f.halves, f.truncTo, f.changed = map[int64][]byte{}, map[int64]spans{}, map[int64]spans{}, -1, false
		return nil
	}
	if err != nil {
		return err
	}
	// A private volume locked meanwhile keeps the writes buffered, and
	// refuses them (ADR-0045).
	if err := fsys.unlocked(f.v.rec.ID); err != nil {
		return err
	}
	var cur crypto.FileMeta
	if n.Content != nil {
		err = cur.UnmarshalBinary(n.Content)
	} else {
		cur, _, err = fsys.engine.Write(fsys.keyCtx(ctx, f.v.rec.ID), nil) // a new file key
	}
	if err != nil {
		return err
	}

	// Refuse early, before uploading anything, if the quota cannot take it.
	final := cur.Size
	if f.truncTo >= 0 {
		final = min(final, f.truncTo)
	}
	final = max(final, f.size)
	if grow := final - n.Size; grow > 0 {
		vol, err := fsys.meta.VolumeByID(ctx, f.v.rec.ID)
		if err != nil {
			return err
		}
		if vol.Quota > 0 && vol.Used+grow > vol.Quota {
			return fmt.Errorf("%w: volume %s quota of %d bytes", ErrNoSpace, vol.Name, vol.Quota)
		}
	}

	pctx := blockstore.WithProfile(ctx, f.v.rec.Profile)
	if _, ok := f.waiter(); !ok {
		wait = false
	}
	// What a sync stores may wait on the cache's disk before it goes up:
	// the blocks likely to change again -- one not yet complete, one read
	// back to change part of it. A complete block written afresh goes up at
	// once, so a fast writer that syncs is not held to the dirty budget
	// (ADR-0035).
	wctx := pctx
	if wait {
		wctx = blockstore.WithWait(pctx)
	}
	var added, removed []blockstore.BlockID
	step := func(up crypto.Update, err error) error {
		added = append(added, up.Added...)
		if err != nil {
			return err
		}
		removed = append(removed, up.Removed...)
		cur = up.Meta
		return nil
	}
	fail := func(err error) error {
		// Stored but unpublished: give them up (deleted after the grace).
		fsys.meta.Discard(context.WithoutCancel(ctx), added)
		if wait {
			f.cancelReplaced(ctx, added)
		}
		return mapErr(err)
	}
	if f.truncTo >= 0 && f.truncTo < cur.Size {
		if err := step(fsys.engine.Truncate(wctx, cur, f.truncTo)); err != nil {
			return fail(err)
		}
	}
	idx := make([]int64, 0, len(f.dirty))
	kinds := map[string]uint64{}
	last := (f.size - 1) / f.block // the block holding the handle's last byte
	for i, buf := range f.dirty {
		if only != nil && !only(i) {
			continue
		}
		switch start := i * f.block; {
		case f.complete(i):
			kinds[BlockFull]++
		case i == last && f.filled[i].covers(f.size-start):
			kinds[BlockTail]++
		default:
			kinds[BlockPartial]++
		}
		// In this handle's view a block holds zeros past its buffer up to
		// the file's size. Writing them with the block, rather than growing
		// the file afterwards, spares a second encryption of the block.
		f.dirty[i] = grow(buf, min(f.block, f.size-i*f.block), f.block)
		idx = append(idx, i)
	}
	slices.Sort(idx)
	for _, i := range idx {
		bctx := pctx
		if !f.complete(i) || f.rewrites[i] {
			bctx = wctx
		}
		if buf := f.dirty[i]; len(buf) > 0 {
			if err := step(fsys.engine.WriteAt(bctx, cur, buf, i*f.block)); err != nil {
				return fail(err)
			}
		}
	}
	// Blocks kept buffered lie past what this commit publishes, or in place
	// of the committed version's: the file grows to its size with them.
	partial := len(idx) < len(f.dirty)
	if f.size > cur.Size && !partial {
		if err := step(fsys.engine.Truncate(wctx, cur, f.size)); err != nil {
			return fail(err)
		}
	}

	// A block stored and replaced within this commit was never published.
	gone := make(map[blockstore.BlockID]bool, len(removed))
	for _, id := range removed {
		gone[id] = true
	}
	stored := make(map[blockstore.BlockID]bool, len(added))
	var publish, superseded, release []blockstore.BlockID
	for _, id := range added {
		stored[id] = true
		if gone[id] {
			superseded = append(superseded, id)
		} else {
			publish = append(publish, id)
		}
	}
	for _, id := range removed {
		if !stored[id] {
			release = append(release, id)
		}
	}
	// The file key goes out wrapped by the current master key, or the
	// private volume's key, whichever it was read with: a rotation's
	// switch waits for this (ADR-0044, ADR-0045), and so does locking.
	fsys.keyGate.RLock()
	if err = fsys.unlocked(f.v.rec.ID); err == nil {
		cur.Key, err = fsys.engine.Rewrap(fsys.keyCtx(ctx, f.v.rec.ID), cur.Key)
	}
	if err != nil {
		fsys.keyGate.RUnlock()
		return fail(err)
	}
	content, err := cur.MarshalBinary()
	if err != nil {
		fsys.keyGate.RUnlock()
		return fail(err)
	}
	err = fsys.meta.Apply(ctx, meta.Change{
		Volume:  f.v.rec.ID,
		Content: &meta.ContentUpdate{Inode: f.ino, Old: n.Content, Size: cur.Size, Content: content, MTime: f.mtime},
		Added:   publish, Removed: release,
	})
	fsys.keyGate.RUnlock()
	if errors.Is(err, fs.ErrNotExist) {
		fsys.meta.Discard(context.WithoutCancel(ctx), added)
		if wait {
			f.cancelReplaced(ctx, added)
		}
		f.dirty, f.filled, f.halves, f.truncTo, f.changed = map[int64][]byte{}, map[int64]spans{}, map[int64]spans{}, -1, false
		return nil
	}
	if err != nil {
		return fail(err)
	}
	// Best effort: if this fails the pins expire and Reconcile collects them.
	fsys.meta.Discard(context.WithoutCancel(ctx), superseded)
	fsys.writes.commit(cause, kinds)

	// What a sync stored may wait before it goes up; what this commit
	// replaced of it need never go up (ADR-0035).
	var replaced []blockstore.BlockID
	for _, id := range release {
		if f.waits[id] {
			replaced = append(replaced, id)
		}
	}
	if wait {
		replaced = append(replaced, superseded...)
		for _, id := range publish {
			f.waits[id] = true
		}
	}
	f.cancelReplaced(ctx, replaced)

	for _, i := range idx {
		if f.complete(i) {
			delete(f.halves, i)
		} else {
			f.halves[i] = f.filled[i]
		}
	}
	size := f.size
	if partial {
		for _, i := range idx {
			delete(f.dirty, i)
			delete(f.filled, i)
			delete(f.rewrites, i)
		}
	} else {
		f.dirty, f.filled, f.rewrites = map[int64][]byte{}, map[int64]spans{}, map[int64]bool{}
	}
	f.truncTo, f.changed = -1, partial
	fsys.tell(f.ctx, Change{Inode: f.ino, Content: true})
	if err := f.setBase(ctx, content); err != nil {
		return err
	}
	f.size = max(f.size, size) // the blocks kept buffered still count
	return nil
}
