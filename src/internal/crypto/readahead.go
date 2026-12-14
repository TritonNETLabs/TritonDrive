package crypto

import (
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// ReadAhead reads a file for one reader, such as an open file handle,
// fetching ahead while the reader moves forward.
//
// Programs read files in small pieces -- 32 KiB is typical of HTTP servers,
// io.Copy and SFTP clients -- but a frame holds 256 KiB, and a block 4 or
// 16 MiB.
// Reading each piece on its own fetched and decrypted a whole frame for it,
// eight times over, with one request to the pool each. ReadAhead keeps the
// plaintext of the frames it fetched: while reads stay sequential each fetch
// takes twice as many frames as the one before, up to the rest of the block,
// so a file read from start to end costs about one request per block. A read
// far from the last one is random access: it is read on its own, as File
// reads it, and the window starts small again.
//
// It keeps the latest two fetches, so reads that arrive a little out of
// order -- an SFTP client keeps many outstanding -- are still served when
// the others have moved into the next block: up to two blocks of plaintext.
// It is safe for concurrent use; sequential reads take turns, which also
// stops two of them fetching the same frames.
//
// Once the window has grown to a whole block -- the reader has read about a
// block in order -- it also asks the store to fetch the next blocks in the
// background (ADR-0023), so that over a slow provider the next block is
// usually cached before the reader reaches it. Close cancels those fetches.
type ReadAhead struct {
	f *File

	mu     sync.Mutex
	spans  [2]span // the latest fetch first
	next   int64   // where a sequential reader is expected next
	window int64   // plaintext bytes the last fetch aimed for
	asked  int64   // blocks before this one were asked for ahead already
	closed bool

	ctx    context.Context // fetches ahead; nil until the first
	cancel context.CancelFunc
}

// span is fetched plaintext: whole frames of one block, from start.
type span struct {
	start int64
	buf   []byte
}

func (s *span) end() int64 { return s.start + int64(len(s.buf)) }

// ReadAhead returns a reader of the file for one sequential reader.
func (f *File) ReadAhead() *ReadAhead { return &ReadAhead{f: f} }

// File returns the file read.
func (r *ReadAhead) File() *File { return r.f }

// Close ends the reader: it cancels fetching ahead and lets go of the
// plaintext kept. Reads after Close still work, without fetching ahead.
func (r *ReadAhead) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.spans = [2]span{}
	if r.cancel != nil {
		r.cancel()
	}
}

// ReadAtContext reads len(p) bytes at off, with io.ReaderAt semantics: fewer
// bytes and io.EOF when the file ends first.
func (r *ReadAhead) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	f := r.f
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidRange, off)
	}
	if off >= f.meta.Size {
		return 0, io.EOF
	}
	end := min(f.meta.Size, off+int64(len(p)))
	r.mu.Lock()
	if !r.holds(off, end) && !r.near(off) {
		// Random access: just what was asked, without holding up other
		// reads of this file.
		r.window, r.next, r.asked = 0, end, 0
		r.mu.Unlock()
		return f.ReadAtContext(ctx, p, off)
	}
	defer r.mu.Unlock()
	for pos := off; pos < end; {
		if s := r.find(pos); s != nil {
			pos += int64(copy(p[pos-off:end-off], s.buf[pos-s.start:]))
			continue
		}
		r.next = max(r.next, pos)
		if err := r.fill(ctx, pos, end); err != nil {
			return int(pos - off), err
		}
	}
	r.next = max(r.next, end)
	if end-off < int64(len(p)) {
		return int(end - off), io.EOF
	}
	return len(p), nil
}

// find returns the fetched span holding pos, or nil.
func (r *ReadAhead) find(pos int64) *span {
	for i := range r.spans {
		if s := &r.spans[i]; pos >= s.start && pos < s.end() {
			return s
		}
	}
	return nil
}

// holds reports whether fetched spans have all of [off, end).
func (r *ReadAhead) holds(off, end int64) bool {
	for pos := off; pos < end; {
		s := r.find(pos)
		if s == nil {
			return false
		}
		pos = s.end()
	}
	return true
}

// near reports whether a read at off continues a sequential read: within a
// block of where the reader was expected, which allows for reads that
// arrive out of order.
func (r *ReadAhead) near(off int64) bool {
	return off >= r.next-r.f.geom.block && off <= r.next+r.f.geom.block
}

// fill fetches the plaintext of whole frames of pos's block: from pos -- or
// from where the reader is expected, when that is a little before pos, so
// that reads arriving out of order are covered too -- to at least end and
// as far ahead as the window, which doubles with each fill up to a whole
// block. Frames within one block come in one request. The new span replaces
// the older of the two kept.
func (r *ReadAhead) fill(ctx context.Context, pos, end int64) error {
	g, size := r.f.geom, r.f.meta.Size
	i := pos / g.block
	bStart := i * g.block
	bEnd := bStart + g.blockPlain(size, i)
	from := pos
	if r.next < pos && r.next >= bStart && pos-r.next <= r.window {
		from = r.next
	}
	from = bStart + (from-bStart)/g.plain*g.plain
	if r.window == 0 {
		// The reader's first fetch, perhaps its only one -- a file's
		// head, read for a thumbnail: a cache may fetch just these frames
		// (ADR-0034). If the reader goes on, the next fetch takes the
		// rest of the block as before.
		ctx = blockstore.WithFirstRead(ctx)
	}
	r.window = min(max(2*r.window, g.plain), g.block)
	to := max(min(end, bEnd), from+r.window)
	to = min(bEnd, bStart+(to-bStart+g.plain-1)/g.plain*g.plain)

	buf := r.spans[1].buf
	r.spans[1] = span{}
	if int64(cap(buf)) < to-from {
		buf = make([]byte, 0, to-from)
	}
	buf = buf[:to-from]
	if err := r.f.read(ctx, buf, from); err != nil {
		return err
	}
	r.spans[0], r.spans[1] = span{start: from, buf: buf}, r.spans[0]
	if r.window == g.block {
		r.fetchAhead(ctx, i)
	}
	return nil
}

// fetchAhead asks the store to fetch, in the background, the blocks after
// block i up to the engine's PrefetchBlocks -- as many bytes, in a file of
// bigger blocks (ADR-0071) -- skipping holes and blocks asked for already. The fetches outlive the read that asked -- they carry
// its values but not its deadline -- and end when the reader is closed.
func (r *ReadAhead) fetchAhead(ctx context.Context, i int64) {
	f := r.f
	p, ok := f.e.store.(blockstore.Prefetcher)
	if !ok || f.e.prefetch == 0 || r.closed {
		return
	}
	first := max(i+1, r.asked)
	ahead := max(1, f.e.prefetch*f.e.small.block/f.geom.block)
	last := min(i+ahead, f.geom.blocks(f.meta.Size)-1)
	if first > last {
		return
	}
	r.asked = last + 1
	ids := make([]blockstore.BlockID, 0, last-first+1)
	for j := first; j <= last; j++ {
		if ref := f.meta.Blocks[j]; !ref.IsHole() {
			ids = append(ids, ref.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if r.ctx == nil {
		r.ctx, r.cancel = context.WithCancel(context.WithoutCancel(ctx))
	}
	f.e.stats.blocksAhead.Add(uint64(len(ids)))
	p.Prefetch(r.ctx, ids)
}
