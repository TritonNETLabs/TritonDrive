package vfs

import (
	"bytes"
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

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/writelog"
)

// File is an open file. ReadAt and WriteAt may be called concurrently;
// Read, Write and Seek share one offset. Methods without a context use the
// one the file was opened with, minus its cancellation.
//
// Writes are buffered per block and become visible to other handles when
// committed: on Sync, on Close, and whenever more than the handle buffers
// (Options.MaxDirtyBlocks) are. A file larger than that is therefore published in stages. A
// commit for a full buffer takes only the blocks whose every byte the handle
// knows, keeping the ones still being written: a block stored before it is
// complete is stored again once it is.
//
// With the write log (ADR-0054), a write to part of a block within the
// file is kept as a patch, the rest of the block not loaded, and a sync of
// patches alone logs them rather than commit: every handle reads them at
// once, over the latest committed version.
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
	smallNew bool                        // a new file gets small blocks (WithSmallBlocks)
	size     int64                       // this handle's size, including buffered writes
	truncTo  int64                       // smallest size truncated to since the last commit; -1 none
	dirty    map[int64][]byte            // buffered blocks by index, each from the block's start
	filled   map[int64]spans             // the bytes of each buffered block read or written
	waits    map[blockstore.BlockID]bool // blocks a sync stored, perhaps still waiting to go up (ADR-0035)
	rewrites map[int64]bool              // buffered blocks read back to change part of them
	halves   map[int64]spans             // blocks committed half written: the bytes the handle knew of each
	synced   bool                        // the handle has synced: its commits may let blocks wait
	keep     int                         // blocks still being written a full buffer keeps; 0 as many as it buffers
	mtime    time.Time
	changed  bool
	closed   bool

	// The write log's (ADR-0054). node is the file's, nil for a snapshot's;
	// a handle that has seen logged writes follows the latest version, pver
	// being the node's count of commits its own version is at.
	node       *node
	pver       uint64
	follows    bool
	logged     bool             // the handle logged writes: Close and Flush merge them
	small      map[int64]*patch // parts of blocks written, not buffered
	smallBytes int64

	// Saves (ADR-0067): commits counts the handle's commits, saved those
	// a save has seen into the clouds; toSave are the blocks they
	// published and did not release since.
	commits, saved uint64
	toSave         map[blockstore.BlockID]bool

	pos sync.Mutex
	off int64
}

// maxSmall is how many bytes of patches a handle keeps before it commits
// them.
const maxSmall = 16 << 20

func (v *Volume) newFile(ctx context.Context, n meta.Inode, p string, flag int) (*File, error) {
	acc := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	f := &File{
		v: v, ino: n.ID, path: p, mode: fs.FileMode(n.Mode) & fs.ModePerm,
		read: acc != os.O_WRONLY, write: acc != os.O_RDONLY, app: flag&os.O_APPEND != 0,
		ctx: context.WithoutCancel(ctx), truncTo: -1, dirty: map[int64][]byte{}, filled: map[int64]spans{}, waits: map[blockstore.BlockID]bool{}, rewrites: map[int64]bool{}, halves: map[int64]spans{}, mtime: n.MTime,
		protocol: ActorOf(ctx).Protocol, checked: v.at == nil, small: map[int64]*patch{},
		smallNew: smallBlocks(ctx),
	}
	if err := f.setBase(ctx, n.Content); err != nil {
		return nil, err
	}
	if v.at == nil && v.fs.wlog != nil {
		f.node = v.fs.nodes.ensure(n.ID, v.rec.ID, true)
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
	f.block = f.v.fs.engine.BlockPlainSize() // a new file's (ADR-0071)
	if f.smallNew {
		f.block = f.v.fs.engine.SmallBlockPlainSize()
	}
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

// current reports whether the handle's committed version is the one the
// file's logged writes lie over: while any are logged, or once it has seen
// some, a handle reads the latest version (ADR-0054). Called with f.mu held.
func (f *File) current() bool {
	n := f.node
	if n == nil {
		return true
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return !(f.follows || n.logged()) || n.ver == f.pver
}

// catchUp makes the handle read the latest version. Called with f.mu held
// for writing.
func (f *File) catchUp(ctx context.Context) error {
	n := f.node
	n.mu.RLock()
	ver := n.ver
	n.mu.RUnlock()
	in, err := f.v.fs.meta.Get(ctx, f.ino)
	if errors.Is(err, fs.ErrNotExist) {
		f.pver, f.follows = ver, true // deleted: what the handle has stays
		return nil
	}
	if err != nil {
		return err
	}
	if err := f.rebase(ctx, in.Content); err != nil {
		return err
	}
	f.pver, f.follows = ver, true
	return nil
}

// rebase makes content the committed version the handle reads, keeping
// what it buffered: its own size stands if it changed it.
func (f *File) rebase(ctx context.Context, content []byte) error {
	if bytes.Equal(content, f.content) {
		return nil
	}
	old, size := f.baseSize, f.size
	if err := f.setBase(ctx, content); err != nil {
		return err
	}
	switch {
	case f.truncTo >= 0:
		f.size = size
	case size != old:
		f.size = max(size, f.baseSize)
	}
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
	for {
		f.mu.RLock()
		n, err, again := f.readAt(ctx, p, off)
		f.mu.RUnlock()
		if !again {
			return n, err
		}
		f.mu.Lock()
		if !f.closed && !f.current() {
			err = f.catchUp(ctx)
		}
		f.mu.Unlock()
		if err != nil {
			return 0, f.err("read", err)
		}
	}
}

// readAt is ReadAtContext with f.mu held. again says the handle must catch
// up with the latest version first.
func (f *File) readAt(ctx context.Context, p []byte, off int64) (_ int, _ error, again bool) {
	locked := f.v.unlocked()
	switch {
	case f.closed:
		return 0, f.err("read", fs.ErrClosed), false
	case locked != nil:
		return 0, f.err("read", locked), false
	case !f.read:
		return 0, f.err("read", fs.ErrPermission), false
	case off < 0:
		return 0, f.err("read", fs.ErrInvalid), false
	case off >= f.size:
		if len(p) == 0 {
			return 0, nil, false
		}
		return 0, io.EOF, false
	case !f.current():
		return 0, nil, true
	}
	n := min(int64(len(p)), f.size-off)
	if f.checked {
		if err := f.v.fs.filelocks.check(f.ino, f.protocol, off, off+n-1, false); err != nil {
			return 0, f.err("read", err), false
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
					return int(pos - off), f.err("read", err), false
				}
				if !f.overlay(dst[:m], start/f.block, pos-start) {
					return 0, nil, true // a merge moved the version meanwhile
				}
			}
			clear(dst[m:])
		}
		pos = hi
	}
	if n < int64(len(p)) {
		return int(n), io.EOF, false
	}
	return int(n), nil, false
}

// overlay copies the file's logged writes and the handle's patches of
// block i in [off, off+len(dst)) of the block over dst, read from the
// committed version. It reports false if that is no longer the version the
// logged writes lie over. Called with f.mu held.
func (f *File) overlay(dst []byte, i, off int64) bool {
	if n := f.node; n != nil {
		n.mu.RLock()
		if (f.follows || n.logged()) && n.ver != f.pver {
			n.mu.RUnlock()
			return false
		}
		n.overlay(dst, i, off)
		n.mu.RUnlock()
	}
	if p := f.small[i]; p != nil {
		p.read(dst, off)
	}
	return true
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
	if load && n > 0 && !f.current() {
		if err := f.catchUp(ctx); err != nil {
			return nil, err
		}
		n = max(0, min(keep, f.validBase()-start))
	}
	switch {
	case !load || n == 0:
	case f.reader.IsHole(i):
		f.filled[i] = f.halves[i].clip(n) // zeros, as buf is
		if nd := f.node; nd != nil {
			nd.mu.RLock()
			for _, l := range []*layer{nd.merging, nd.active} {
				if p := l.patchOf(i); p != nil {
					p.read(buf[:n], 0)
					for _, x := range p.spans() {
						f.filled[i] = f.filled[i].add(x.lo, min(x.hi, n))
					}
				}
			}
			nd.mu.RUnlock()
		}
	default:
		for {
			if _, err := f.reader.ReadAtContext(ctx, buf[:n], start); err != nil && err != io.EOF {
				return nil, err
			}
			if f.overlayLogged(buf[:n], i) {
				break
			}
			if err := f.catchUp(ctx); err != nil {
				return nil, err
			}
		}
		if s, ok := f.halves[i]; ok {
			f.filled[i] = s.clip(n)
		} else {
			f.filled[i] = spans{{0, n}}
			f.rewrites[i] = true
		}
		f.v.fs.writes.readBack.Add(1)
	}
	// The handle's patch of the block is newer than what was loaded; a
	// write over all of the block replaces it.
	if p := f.small[i]; p != nil {
		if load {
			p.read(buf[:n], 0)
			for _, x := range p.spans() {
				f.filled[i] = f.filled[i].add(x.lo, x.hi)
			}
		}
		f.smallBytes -= p.bytes
		delete(f.small, i)
	}
	return buf, nil
}

// overlayLogged copies the file's logged writes of block i over buf, block
// i as the committed version has it. It reports false if that is no longer
// the version they lie over. Called with f.mu held.
func (f *File) overlayLogged(buf []byte, i int64) bool {
	n := f.node
	if n == nil {
		return true
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	if (f.follows || n.logged()) && n.ver != f.pver {
		return false
	}
	n.overlay(buf, i, 0)
	return true
}

// patching reports whether the handle keeps writes to parts of blocks as
// patches: with the write log, in a volume that is not private (ADR-0054).
func (f *File) patching() bool {
	return f.node != nil && f.v.fs.keyOf(f.v.rec.ID) == ""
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
	locked := f.v.unlocked()
	switch {
	case f.closed:
		return 0, f.err("write", fs.ErrClosed)
	case locked != nil:
		return 0, f.err("write", locked)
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
	patching := f.patching()
	for start := off / f.block * f.block; start < end; start += f.block {
		lo, hi := max(off, start), min(end, start+f.block)
		held := max(0, min(f.block, f.size-start))
		i := start / f.block
		if _, ok := f.dirty[i]; !ok && patching && hi <= f.validBase() && (lo > start || hi < start+held) {
			// Part of a block within the committed version: a patch, the
			// rest of the block not loaded (ADR-0054).
			pt := f.small[i]
			if pt == nil {
				pt = &patch{}
				f.small[i] = pt
			}
			before := pt.bytes
			pt.put(lo-start, p[lo-off:hi-off])
			f.smallBytes += pt.bytes - before
			if pt.covers(held) { // the whole block: buffered, nothing to load
				buf := make([]byte, held)
				pt.read(buf, 0)
				f.dirty[i], f.filled[i] = buf, spans{{0, held}}
				delete(f.rewrites, i)
				f.smallBytes -= pt.bytes
				delete(f.small, i)
			}
			continue
		}
		// Load committed content unless this write replaces all of it.
		buf, err := f.buffer(ctx, i, lo > start || hi < start+held)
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
	if f.smallBytes > maxSmall {
		if err := f.commit(ctx, CauseFull, nil, f.synced); err != nil {
			return len(p), f.err("write", err)
		}
	}
	if len(f.dirty) > f.buffers() {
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
	case len(f.dirty)-n > max(f.keep, f.buffers()):
		return f.commit(ctx, CauseFull, nil, f.synced)
	case n == 0:
		return nil // only blocks being written, as many as the handle keeps
	}
	return f.commit(ctx, CauseFull, f.complete, f.synced)
}

type smallBlocksKey struct{}

// WithSmallBlocks returns ctx making a file opened with it, if new, a file
// of the engine's small blocks (crypto.Options.SmallBlockFrames): one
// written in small scattered pieces, or by several writers at once, where a
// big block would be stored again for each -- a disk's, an S3 upload's
// staging file (ADR-0071). A file keeps the blocks it was made with.
func WithSmallBlocks(ctx context.Context) context.Context {
	return context.WithValue(ctx, smallBlocksKey{}, true)
}

func smallBlocks(ctx context.Context) bool {
	small, _ := ctx.Value(smallBlocksKey{}).(bool)
	return small
}

// buffers is how many of its blocks the handle buffers before it commits:
// Options.MaxDirtyBlocks of the engine's small blocks, as many bytes in its
// own, at least one (ADR-0071).
func (f *File) buffers() int {
	small := f.v.fs.engine.SmallBlockPlainSize()
	return int(max(1, int64(f.v.fs.opts.MaxDirtyBlocks)*small/f.block))
}

// KeepWriting lets a full buffer keep up to n blocks still being written,
// rather than as many as it buffers, before it commits them unfinished. A handle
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
	locked := f.v.unlocked()
	switch {
	case f.closed:
		return f.err("truncate", fs.ErrClosed)
	case locked != nil:
		return f.err("truncate", locked)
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
		for i, p := range f.small {
			before := p.bytes
			if start := i * f.block; start >= size {
				delete(f.small, i)
				f.smallBytes -= before
			} else {
				p.clip(size - start)
				f.smallBytes -= before - p.bytes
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

// SyncContext commits buffered writes, and returns once they are in the
// clouds with the records naming them (ADR-0067); it fails with
// ErrNotSaved if they are not within Options.SaveWait.
//
// On a volume with faster saves, they are durable when it returns, but the
// blocks it stores may wait on the cache's disk for a few seconds before
// they go up (ADR-0035): a writer that syncs before it is done may replace
// them, and those it replaces never go up. Close and Flush store what is
// still waiting. With the write log, a sync of patches alone -- writes to
// parts of blocks within the file -- logs them instead (ADR-0054): they
// are durable once the log's next fsync is done, which syncs on other
// files share.
func (f *File) SyncContext(ctx context.Context) error {
	wait, err := f.SyncLater(ctx)
	if err != nil {
		return err
	}
	return wait()
}

// SyncLater is SyncContext in two halves: it commits or logs, holding the
// handle, and returns wait, which waits for the save to be in the clouds,
// or a logged sync to be durable, holding nothing. A caller that shares
// the handle lets others use it while it waits.
func (f *File) SyncLater(ctx context.Context) (wait func() error, err error) {
	return f.syncLater(ctx, true)
}

// CommitContext commits buffered writes as SyncContext does, but is no
// save: they are durable on the node when it returns, and the handle's
// next save waits for them to reach the clouds (ADR-0067). A mount commits
// a file whose writer pauses this way.
func (f *File) CommitContext(ctx context.Context) error {
	wait, err := f.syncLater(ctx, false)
	if err != nil {
		return err
	}
	return wait()
}

func (f *File) syncLater(ctx context.Context, save bool) (wait func() error, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, f.err("sync", fs.ErrClosed)
	}
	f.synced = true
	if s, ok := f.v.saver(); ok && save {
		// A save's blocks go up now -- waiting would only delay it -- and
		// so does what earlier syncs left on the node.
		if err := f.commit(ctx, causeOf(ctx, CauseSync), nil, false); err != nil {
			return nil, f.err("sync", err)
		}
		if err := f.storeLeft(ctx); err != nil {
			return nil, f.err("sync", err)
		}
		return f.startSave(ctx, s, "sync"), nil
	}
	seq, logged, err := f.logSmall(ctx)
	if err != nil {
		return nil, f.err("sync", err)
	}
	if logged {
		l := f.v.fs.wlog
		return func() error { return f.err("sync", l.Wait(seq)) }, nil
	}
	if err := f.commit(ctx, causeOf(ctx, CauseSync), nil, true); err != nil {
		return nil, f.err("sync", err)
	}
	return func() error { return nil }, nil
}

// logSmall logs the handle's patches, if they are all it has to commit and
// the log takes them: sealed by the file's key, appended to the log, and
// added to the file's logged writes, which every handle reads. It returns
// the log's seq, durable once the log has synced through it. Called with
// f.mu held.
func (f *File) logSmall(ctx context.Context) (seq uint64, logged bool, err error) {
	fsys := f.v.fs
	if !f.changed || len(f.small) == 0 || len(f.dirty) > 0 || f.truncTo >= 0 || f.reader == nil || !f.patching() ||
		fsys.wlog.Broken() != nil || fsys.nodes.total.Load() >= fsys.logOpts.MaxTotal {
		return 0, false, nil
	}
	done, gerr := fsys.guard(context.WithoutCancel(ctx), f.ino)
	if gerr != nil {
		done = unguarded
	}
	defer done()
	if err := f.v.unlocked(); err != nil {
		return 0, false, err
	}
	idx := make([]int64, 0, len(f.small))
	for i := range f.small {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	var recs []writelog.Record
	for _, i := range idx {
		for _, e := range f.small[i].ext {
			off := i*f.block + e.off
			sealed, err := f.reader.SealRecord(e.data, recordAAD(f.ino, off))
			if err != nil {
				return 0, false, err
			}
			recs = append(recs, writelog.Record{Kind: writelog.KindData, Ino: f.ino, Off: off, Time: f.mtime.UnixNano(), Data: sealed})
		}
	}
	n := f.node
	now := fsys.opts.Now()
	// Appended and added under the node's lock: the log's order is the
	// order the writes lie in, after a crash too.
	n.mu.Lock()
	if f.v.keepsFiles() && n.retention.Active(now) {
		n.mu.Unlock()
		return 0, false, ErrRetained
	}
	seq, err = fsys.wlog.Append(recs...)
	if err != nil {
		n.mu.Unlock()
		return 0, false, nil // the log is broken: commit instead
	}
	a := n.active
	before := a.bytes
	for _, i := range idx {
		for _, e := range f.small[i].ext {
			a.put(i, e.off, e.data)
		}
	}
	a.hi = seq
	if a.first.IsZero() {
		a.first = now
	}
	a.last = now
	if f.mtime.After(n.mtime) {
		n.mtime = f.mtime
	}
	grown, big := a.bytes-before, a.bytes >= fsys.logOpts.MaxBytes
	n.mu.Unlock()
	if fsys.nodes.total.Add(grown) > fsys.logOpts.MaxTotal/2 || big {
		fsys.kickMerge()
	}
	fsys.logCount.syncs.Add(1)
	fsys.logCount.written.Add(uint64(f.smallBytes))
	f.small, f.smallBytes, f.changed, f.follows, f.logged = map[int64]*patch{}, 0, false, true, true
	f.commits++ // the handle's next save merges and stores them
	fsys.tell(f.ctx, Change{Inode: f.ino, Content: true})
	return seq, true, nil
}

// settleLogged merges what the handle logged, and stores in the pool what
// the merge left waiting, as Close and Flush do for the handle's own syncs.
// Called with f.mu held.
func (f *File) settleLogged(ctx context.Context) error {
	if !f.logged {
		return nil
	}
	f.logged = false
	fsys := f.v.fs
	if err := fsys.mergeNode(ctx, f.node); err != nil {
		return err
	}
	return fsys.storeMerged(ctx, f.node)
}

// SyncRangeContext is SyncContext for the bytes [off, off+n) alone: it
// commits the buffered blocks holding any of them, keeping the rest
// buffered. A writer sharing the handle with others makes its own writes
// durable without storing theirs half written. It is a save: it returns
// once the handle's commits are in the clouds (ADR-0067).
func (f *File) SyncRangeContext(ctx context.Context, off, n int64) error {
	wait, err := f.syncRange(ctx, off, n)
	if err != nil {
		return err
	}
	return wait()
}

func (f *File) syncRange(ctx context.Context, off, n int64) (wait func() error, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, f.err("sync", fs.ErrClosed)
	}
	f.synced = true
	s, saves := f.v.saver()
	if n > 0 {
		lo, hi := off/f.block, (off+n-1)/f.block
		in := func(i int64) bool { return i >= lo && i <= hi }
		commit := f.truncTo >= 0 // else committed already, by a full buffer
		for i := range f.dirty {
			commit = commit || in(i)
		}
		if commit {
			if err := f.commit(ctx, causeOf(ctx, CauseSync), in, !saves); err != nil {
				return nil, f.err("sync", err)
			}
		}
	}
	if !saves {
		return noWait, nil
	}
	return f.startSave(ctx, s, "sync"), nil
}

// FlushContext commits buffered writes and stores in the pool what the
// handle's syncs left waiting, as Close does, keeping the handle open: a
// mount flushes as each descriptor of a file closes. It returns once the
// handle's commits are in the clouds (ADR-0067).
func (f *File) FlushContext(ctx context.Context) error {
	wait, err := f.flush(ctx)
	if err != nil {
		return err
	}
	return wait()
}

func (f *File) flush(ctx context.Context) (wait func() error, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, f.err("flush", fs.ErrClosed)
	}
	err = f.commit(ctx, causeOf(ctx, CauseClose), nil, false)
	if err == nil {
		err = f.storeLeft(ctx)
	}
	if err != nil {
		return nil, f.err("flush", err)
	}
	if s, ok := f.v.saver(); ok {
		return f.startSave(ctx, s, "flush"), nil
	}
	return noWait, nil
}

// Close commits buffered writes and closes the handle. The handle is closed
// even if the commit fails.
func (f *File) Close() error { return f.CloseContext(f.ctx) }

// CloseContext is Close with a context for the final commit. What the
// handle's syncs left waiting is stored in the pool before it returns, and
// on a volume without faster saves, it returns once the handle's commits
// are in the clouds with the records naming them (ADR-0067).
func (f *File) CloseContext(ctx context.Context) error {
	wait, err := f.close(ctx, true)
	if err != nil {
		return err
	}
	return wait()
}

// CloseUnsaved is CloseContext without the save: it returns once the
// handle's writes are committed, not once they are in the clouds. It is
// for a file a later save covers -- one written aside and put in place,
// such as an upload (Volume.SaveFile) -- so the two don't each wait for
// the clouds (ADR-0067).
func (f *File) CloseUnsaved(ctx context.Context) error {
	_, err := f.close(ctx, false)
	return err
}

func (f *File) close(ctx context.Context, save bool) (wait func() error, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, f.err("close", fs.ErrClosed)
	}
	err = f.commit(ctx, CauseClose, nil, false)
	if err == nil {
		err = f.storeLeft(ctx)
	}
	wait = noWait
	if s, ok := f.v.saver(); ok && save && err == nil {
		wait = f.startSave(ctx, s, "close")
	}
	f.closeAhead()
	f.closed, f.dirty, f.filled, f.reader, f.ahead, f.small = true, nil, nil, nil, nil, nil
	f.release()
	if err != nil {
		return nil, f.err("close", err)
	}
	return wait, nil
}

// release gives up the handle's hold of the file's node. Called with f.mu
// held, once.
func (f *File) release() {
	if f.node != nil {
		f.v.fs.nodes.release(f.node)
	}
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
	return f.v.fs.referenced(ctx, ids)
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
	if !f.closed {
		f.release()
	}
	f.closeAhead()
	f.closed, f.dirty, f.filled, f.reader, f.ahead, f.small = true, nil, nil, nil, nil, nil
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
	// The file's logged writes go into its blocks first: what the handle
	// commits is newer (ADR-0054).
	if f.node != nil {
		if err := fsys.mergeLocked(ctx, f.node); err != nil {
			return err
		}
	}

	n, err := fsys.meta.Get(ctx, f.ino)
	if errors.Is(err, fs.ErrNotExist) {
		// Deleted while open: like an unlinked POSIX file, the writes go
		// nowhere.
		f.dirty, f.filled, f.halves, f.truncTo, f.changed = map[int64][]byte{}, map[int64]spans{}, map[int64]spans{}, -1, false
		f.small, f.smallBytes = map[int64]*patch{}, 0
		return nil
	}
	if err != nil {
		return err
	}
	// A private volume locked meanwhile keeps the writes buffered, and
	// refuses them (ADR-0045); so does a file retained meanwhile
	// (ADR-0074).
	if err := f.v.unlocked(); err != nil {
		return err
	}
	if err := f.v.mayChange(n); err != nil {
		return err
	}
	var cur crypto.FileMeta
	if n.Content != nil {
		err = cur.UnmarshalBinary(n.Content)
	} else {
		cur, err = fsys.engine.NewFile(fsys.keyCtx(ctx, f.v.rec.ID), f.block) // a new file key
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

	pctx := blockstore.WithProfile(ctx, f.v.Profile())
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
	// Stored at once (ADR-0069): a distant account takes a round trip a
	// block.
	writes := make([]crypto.BlockWrite, 0, len(idx))
	for _, i := range idx {
		bctx := pctx
		if !f.complete(i) || f.rewrites[i] {
			bctx = wctx
		}
		if buf := f.dirty[i]; len(buf) > 0 {
			writes = append(writes, crypto.BlockWrite{Ctx: bctx, Off: i * f.block, Data: buf})
		}
	}
	if err := step(fsys.engine.WriteBlocks(wctx, cur, writes)); err != nil {
		return fail(err)
	}
	// The handle's patches, each over its block as the latest version has
	// it: a block another handle changed keeps the change (ADR-0054).
	patched := make([]int64, 0, len(f.small))
	for i := range f.small {
		if only == nil || only(i) {
			patched = append(patched, i)
		}
	}
	slices.Sort(patched)
	// Read and stored a handle's buffer at a time, the blocks of each
	// group at once (ADR-0069).
	for group := range slices.Chunk(patched, f.buffers()) {
		writes := make([]crypto.BlockWrite, 0, len(group))
		for _, i := range group {
			start := i * f.block
			bn := min(f.block, cur.Size-start)
			if bn <= 0 {
				continue
			}
			buf := make([]byte, bn)
			if _, err := fsys.engine.ReadAt(ctx, cur, buf, start); err != nil && err != io.EOF {
				return fail(err)
			}
			f.small[i].read(buf, 0)
			kinds[BlockPatched]++
			writes = append(writes, crypto.BlockWrite{Off: start, Data: buf})
		}
		if err := step(fsys.engine.WriteBlocks(wctx, cur, writes)); err != nil {
			return fail(err)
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
	publish, superseded, release := settleBlocks(added, removed)
	// The file key goes out wrapped by the current master key, or the
	// private volume's key, whichever it was read with: a rotation's
	// switch waits for this (ADR-0044, ADR-0045), and so does locking.
	fsys.keyGate.RLock()
	if err = f.v.unlocked(); err == nil {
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
	f.committed(publish, release)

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
	for _, i := range patched {
		f.smallBytes -= f.small[i].bytes
		delete(f.small, i)
	}
	f.truncTo, f.changed = -1, partial || len(f.small) > 0
	if nd := f.node; nd != nil {
		nd.mu.Lock()
		nd.ver++
		f.pver = nd.ver
		nd.mu.Unlock()
	}
	fsys.tell(f.ctx, Change{Inode: f.ino, Content: true})
	if err := f.setBase(ctx, content); err != nil {
		return err
	}
	f.size = max(f.size, size) // the blocks kept buffered still count
	return nil
}
