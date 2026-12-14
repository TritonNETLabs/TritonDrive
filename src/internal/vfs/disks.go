package vfs

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"
)

// Disks (ADR-0056). A disk is a run of sectors that a machine uses over
// NVMe/TCP as a plain disk, putting its own filesystem on it. The volume
// keeps it in the disk area, a hidden folder at its top, as a folder of
// pieces: piece i holds the disk's bytes [i*piece, (i+1)*piece), as an
// ordinary file of the piece's size, made when first written. A piece
// never written reads as zeros.
//
// Pieces keep every commit small whatever the disk's size -- a file's
// whole list of blocks is written with each commit -- and writes to
// different pieces take different files' locks. Snapshots, protection, the
// write log and the rest treat pieces as they do any file.

// DiskArea names the hidden folder at the top of every volume that holds
// its disks, a folder each. No path reaches it, over any protocol, as with
// UploadArea; the Disk methods are the only way in.
const DiskArea = ".tritondrive-disks"

// SectorSize is a disk's logical block: what it reads and writes in.
const SectorSize = 4096

// pieceBlocks is how many blocks a piece holds at least: 16 makes 64 MiB
// pieces of 4 MiB blocks, whose lists of blocks take about 1 KB. A disk's
// pieces have small blocks (WithSmallBlocks): written a sector at a time,
// a 16 MiB block would go up again for each write.
const pieceBlocks = 16

// maxOpenPieces is how many of a disk's pieces stay open; past it, the
// least recently used close, which commits what they buffer.
var maxOpenPieces = 256

// diskAttr is the disk folder's attribute holding its geometry: "1 size
// piece", the format's version and the two sizes in bytes. The piece size
// stays what the disk was made with, whatever block size the node writes
// later. user.tritondrive.* is reserved (links.go); no one else reaches
// the folder to set this one.
const diskAttr = "user.disk"

// ErrNotDisk means a disk's folder lacks its geometry: it was never made
// whole, or is not a disk's.
var ErrNotDisk = errors.New("not a disk")

// diskCtx is ctx acting in the disk area: the server's own area, used by
// no one's grant.
func diskCtx(ctx context.Context) context.Context {
	return WithSmallBlocks(WithActor(ctx, Actor{System: true, Protocol: "nvme"}))
}

// diskPieceSize is the size of a new disk's pieces: the smallest number
// of blocks, at least pieceBlocks, that is a whole number of sectors, so
// no sector is split across two pieces.
func (v *Volume) diskPieceSize() int64 {
	b := v.fs.engine.SmallBlockPlainSize()
	n := int64(pieceBlocks)
	for n*b%SectorSize != 0 {
		n++
	}
	return n * b
}

// CreateDisk makes the disk key -- a name of the caller's, lasting, such
// as an id -- of size bytes, a whole number of sectors. It takes no space
// until written. A disk of that key already there fails it with
// fs.ErrExist.
func (v *Volume) CreateDisk(ctx context.Context, key string, size int64) error {
	ctx = diskCtx(ctx)
	if !validName(key) || size <= 0 || size%SectorSize != 0 {
		return pathErr("create disk", key, fs.ErrInvalid)
	}
	if err := v.unlocked(); err != nil {
		return pathErr("create disk", key, err)
	}
	area, err := v.areaView(ctx, DiskArea)
	if err != nil {
		return pathErr("create disk", key, err)
	}
	p := "/" + key
	if err := area.Mkdir(ctx, p, 0o700); err != nil {
		return err
	}
	geo := fmt.Sprintf("1 %d %d", size, v.diskPieceSize())
	if err := area.SetXattr(ctx, p, diskAttr, []byte(geo), XattrCreate); err != nil {
		area.RemoveAll(ctx, p)
		return err
	}
	return nil
}

// DeleteDisk deletes the disk key and every piece of it. No Disk of it
// may be open.
func (v *Volume) DeleteDisk(ctx context.Context, key string) error {
	ctx = diskCtx(ctx)
	if !validName(key) {
		return pathErr("delete disk", key, fs.ErrInvalid)
	}
	if err := v.unlocked(); err != nil {
		return pathErr("delete disk", key, err)
	}
	area, err := v.areaView(ctx, DiskArea)
	if err != nil {
		return pathErr("delete disk", key, err)
	}
	if _, err := area.Stat(ctx, "/"+key); err != nil {
		return err
	}
	return area.RemoveAll(ctx, "/"+key)
}

// OpenDisk opens the disk key. Only one Disk of a disk may be open at a
// time: each keeps its pieces' handles, and what they buffer. A locked
// private volume's disks do not open; one open fails its reads and writes
// while the volume is locked.
func (v *Volume) OpenDisk(ctx context.Context, key string) (*Disk, error) {
	ctx = diskCtx(ctx)
	if !validName(key) {
		return nil, pathErr("open disk", key, fs.ErrInvalid)
	}
	if err := v.unlocked(); err != nil {
		return nil, pathErr("open disk", key, err)
	}
	area, err := v.areaView(ctx, DiskArea)
	if err != nil {
		return nil, pathErr("open disk", key, err)
	}
	p := "/" + key
	raw, err := area.GetXattr(ctx, p, diskAttr)
	if errors.Is(err, ErrNoAttr) {
		err = pathErr("open disk", key, ErrNotDisk)
	}
	if err != nil {
		return nil, err
	}
	var ver int
	var size, piece int64
	if _, err := fmt.Sscanf(string(raw), "%d %d %d", &ver, &size, &piece); err != nil || ver != 1 || size <= 0 || piece <= 0 || piece%SectorSize != 0 {
		return nil, pathErr("open disk", key, fmt.Errorf("%w: geometry %q", ErrNotDisk, raw))
	}
	return &Disk{
		v: area, dir: p, size: size, piece: piece, ctx: context.WithoutCancel(ctx),
		open: map[int64]*diskPiece{}, lru: list.New(), dirty: map[int64]bool{}, closing: map[int64]chan struct{}{},
	}, nil
}

// Disk is an open disk. Its methods may be called concurrently, as a
// machine's queues do.
//
// Writes are buffered as a file's are, like a disk's write cache: Flush,
// or a write with fua, makes them durable -- on the local disk, through
// the write log for small ones (ADR-0054) -- and every flush of the disk's
// pieces shares the log's fsyncs.
type Disk struct {
	v           *Volume // the disk area's view
	dir         string  // the disk's folder in it
	size, piece int64
	ctx         context.Context // for closing pieces in the background

	mu      sync.Mutex
	open    map[int64]*diskPiece
	lru     *list.List // of *diskPiece, the most recently used first
	dirty   map[int64]bool
	closing map[int64]chan struct{} // pieces closing, done when closed
	failed  error                   // a piece closed in the background lost its writes
	closed  bool
}

// diskPiece is one piece's entry: its handle once opened, nil while the
// piece does not exist.
type diskPiece struct {
	i     int64
	elem  *list.Element
	users int // reads and writes using it: it is not closed meanwhile

	mu     sync.Mutex // held opening the piece
	f      *File
	looked bool // whether the piece was looked for: f nil means there is none
}

// Size is the disk's size in bytes.
func (d *Disk) Size() int64 { return d.size }

// PieceSize is the size of the disk's pieces in bytes.
func (d *Disk) PieceSize() int64 { return d.piece }

// span calls fn for each piece [off, off+n) touches: the piece, where in
// it, and the part of the range in it, as offsets from off.
func (d *Disk) span(off, n int64, fn func(i, at, lo, hi int64) error) error {
	if off < 0 || n < 0 || off+n > d.size {
		return fmt.Errorf("vfs: disk range %d+%d past its size %d: %w", off, n, d.size, fs.ErrInvalid)
	}
	for pos := off; pos < off+n; {
		i := pos / d.piece
		at := pos - i*d.piece
		end := min(off+n, (i+1)*d.piece)
		if err := fn(i, at, pos-off, end-off); err != nil {
			return err
		}
		pos = end
	}
	return nil
}

func (d *Disk) path(i int64) string { return fmt.Sprintf("%s/%08x", d.dir, i) }

// get returns piece i's entry, in use until put. With create, a piece that
// does not exist is made: its whole size, every block a hole, committed
// so writes to parts of its blocks are patches (ADR-0054).
func (d *Disk) get(ctx context.Context, i int64, create bool) (*diskPiece, error) {
	var pc *diskPiece
	for {
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			return nil, fs.ErrClosed
		}
		if ch := d.closing[i]; ch != nil {
			d.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		pc = d.open[i]
		if pc == nil {
			pc = &diskPiece{i: i}
			d.open[i] = pc
			pc.elem = d.lru.PushFront(pc)
		} else {
			d.lru.MoveToFront(pc.elem)
		}
		pc.users++
		d.mu.Unlock()
		break
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.f != nil || (pc.looked && !create) {
		return pc, nil
	}
	f, err := d.v.OpenFile(ctx, d.path(i), os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) && create {
		f, err = d.v.OpenFile(ctx, d.path(i), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			// Durable on the node: the disk's next flush saves it, with
			// what is written to it (ADR-0067).
			if err = f.Truncate(d.piece); err == nil {
				err = f.CommitContext(ctx)
			}
			if err != nil {
				f.CloseContext(ctx)
				d.v.Remove(ctx, d.path(i))
			}
		}
	}
	switch {
	case errors.Is(err, fs.ErrNotExist) && !create:
		pc.looked = true
		return pc, nil
	case err != nil:
		d.put(pc)
		return nil, err
	}
	pc.f, pc.looked = f, true
	return pc, nil
}

// put ends a use of pc, and closes the least recently used pieces past
// maxOpenPieces.
func (d *Disk) put(pc *diskPiece) {
	d.mu.Lock()
	defer d.mu.Unlock()
	pc.users--
	for e := d.lru.Back(); e != nil && len(d.open) > maxOpenPieces; {
		prev := e.Prev()
		if old := e.Value.(*diskPiece); old.users == 0 {
			d.lru.Remove(e)
			delete(d.open, old.i)
			if old.f != nil {
				d.closeLater(old)
			}
		}
		e = prev
	}
}

// closeLater closes pc's handle in the background, committing what it
// buffers; a get of the piece waits for it. Called with d.mu held.
func (d *Disk) closeLater(pc *diskPiece) {
	ch := make(chan struct{})
	d.closing[pc.i] = ch
	go func() {
		err := pc.f.CloseContext(d.ctx)
		d.mu.Lock()
		delete(d.closing, pc.i)
		if err == nil {
			delete(d.dirty, pc.i)
		} else if d.failed == nil {
			d.failed = err
		}
		d.mu.Unlock()
		close(ch)
	}()
}

// ReadAt reads len(p) bytes at off, which must lie within the disk.
func (d *Disk) ReadAt(ctx context.Context, p []byte, off int64) error {
	ctx = diskCtx(ctx)
	return d.span(off, int64(len(p)), func(i, at, lo, hi int64) error {
		pc, err := d.get(ctx, i, false)
		if err != nil {
			return err
		}
		defer d.put(pc)
		if pc.f == nil {
			clear(p[lo:hi])
			return nil
		}
		n, err := pc.f.ReadAtContext(ctx, p[lo:hi], at)
		if err == io.EOF && int64(n) == hi-lo {
			err = nil
		}
		return err
	})
}

// WriteAt writes p at off, which must lie within the disk. With fua, it
// returns once the write is durable, as Flush makes it.
func (d *Disk) WriteAt(ctx context.Context, p []byte, off int64, fua bool) error {
	ctx = diskCtx(ctx)
	var used []*diskPiece
	defer func() {
		for _, pc := range used {
			d.put(pc)
		}
	}()
	err := d.span(off, int64(len(p)), func(i, at, lo, hi int64) error {
		pc, err := d.get(ctx, i, true)
		if err != nil {
			return err
		}
		used = append(used, pc)
		if _, err := pc.f.WriteAtContext(ctx, p[lo:hi], at); err != nil {
			return err
		}
		d.written(i)
		return nil
	})
	if err != nil || !fua {
		return err
	}
	return d.sync(ctx, used)
}

// written marks piece i for the next flush. It is marked once its write
// is buffered: a flush that takes the marks before then leaves the mark
// for the next.
func (d *Disk) written(i int64) {
	d.mu.Lock()
	d.dirty[i] = true
	d.mu.Unlock()
}

// sync makes what the pieces buffer durable, their syncs sharing the write
// log's fsyncs.
func (d *Disk) sync(ctx context.Context, pcs []*diskPiece) error {
	var waits []func() error
	var first error
	for _, pc := range pcs {
		wait, err := pc.f.SyncLater(ctx)
		if err != nil {
			first = cmpErr(first, err)
			continue
		}
		waits = append(waits, wait)
	}
	for _, wait := range waits {
		first = cmpErr(first, wait())
	}
	return first
}

func cmpErr(first, err error) error {
	if first != nil {
		return first
	}
	return err
}

// Flush makes every write that ended before it durable.
func (d *Disk) Flush(ctx context.Context) error {
	ctx = diskCtx(ctx)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fs.ErrClosed
	}
	var pcs []*diskPiece
	var closing []chan struct{}
	for i := range d.dirty {
		if ch := d.closing[i]; ch != nil {
			closing = append(closing, ch)
			continue
		}
		if pc := d.open[i]; pc != nil && pc.f != nil {
			pc.users++
			pcs = append(pcs, pc)
			delete(d.dirty, i)
		}
	}
	d.mu.Unlock()
	err := d.sync(ctx, pcs)
	for _, pc := range pcs {
		if err != nil {
			d.written(pc.i) // flushed again next time
		}
		d.put(pc)
	}
	for _, ch := range closing {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d.mu.Lock()
	failed := d.failed
	d.failed = nil
	d.mu.Unlock()
	return cmpErr(err, failed)
}

// zeros is what Zero writes, in pieces of at most its length.
var zeros = make([]byte, 1<<20)

// Zero makes [off, off+n) read as zeros, giving back the space it held: a
// whole piece is emptied, every block a hole; the rest is written with
// zeros, and whole blocks of zeros are stored as holes. A piece never
// written is left alone.
func (d *Disk) Zero(ctx context.Context, off, n int64) error {
	ctx = diskCtx(ctx)
	return d.span(off, n, func(i, at, lo, hi int64) error {
		pc, err := d.get(ctx, i, false)
		if err != nil {
			return err
		}
		defer d.put(pc)
		if pc.f == nil {
			return nil
		}
		if at == 0 && hi-lo == d.piece {
			if err := pc.f.Truncate(0); err != nil {
				return err
			}
			if err := pc.f.Truncate(d.piece); err != nil {
				return err
			}
			d.written(i)
			return nil
		}
		for pos := at; pos < at+hi-lo; {
			k := min(int64(len(zeros)), at+hi-lo-pos)
			if _, err := pc.f.WriteAtContext(ctx, zeros[:k], pos); err != nil {
				return err
			}
			pos += k
		}
		d.written(i)
		return nil
	})
}

// Close commits what the disk's pieces buffer and closes them. The Disk
// is closed even if a commit fails.
func (d *Disk) Close(ctx context.Context) error {
	ctx = diskCtx(ctx)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fs.ErrClosed
	}
	d.closed = true
	var pcs []*diskPiece
	for _, pc := range d.open {
		pcs = append(pcs, pc)
	}
	var closing []chan struct{}
	for _, ch := range d.closing {
		closing = append(closing, ch)
	}
	d.open, d.lru = map[int64]*diskPiece{}, list.New()
	d.mu.Unlock()
	var first error
	for _, pc := range pcs {
		pc.mu.Lock()
		if pc.f != nil {
			first = cmpErr(first, pc.f.CloseContext(ctx))
		}
		pc.mu.Unlock()
	}
	for _, ch := range closing {
		<-ch
	}
	d.mu.Lock()
	failed := d.failed
	d.mu.Unlock()
	return cmpErr(first, failed)
}
