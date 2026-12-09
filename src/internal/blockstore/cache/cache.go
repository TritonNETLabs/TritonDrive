package cache

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/keylock"
)

// WritePolicy selects when a Put is acknowledged.
type WritePolicy string

const (
	// WriteThrough acknowledges a Put once the layer below has stored it.
	WriteThrough WritePolicy = "write-through"

	// WriteBack acknowledges a Put once it is fsync'd to local disk and
	// journalled, and uploads it in the background.
	WriteBack WritePolicy = "write-back"
)

// ErrClosed is returned by operations on a closed cache.
var ErrClosed = errors.New("cache: closed")

// Options configures a Cache.
type Options struct {
	// Dir holds the cache: block files and index.db. Required.
	Dir string

	// MaxBytes caps the bytes of block data on disk. Required.
	MaxBytes int64

	// WritePolicy defaults to WriteThrough.
	WritePolicy WritePolicy

	// MaxDirtyBytes caps unflushed write-back data. A Put that would exceed
	// it waits for uploads to drain. A block larger than the cap is written
	// through instead. Default MaxBytes/4; at most MaxBytes.
	MaxDirtyBytes int64

	// FlushWorkers is how many uploads run at once. Default 4.
	FlushWorkers int

	// WaitFor is how long a block stored by a writer's sync
	// (blockstore.WithWait) waits on local disk before it goes up, so that
	// one replaced meanwhile never does (ADR-0035). Whatever the write
	// policy, such a block is acknowledged once journalled. Default 10s;
	// negative uploads them as any other.
	WaitFor time.Duration

	// MaxHeldBytes caps the blocks Cancel kept from going up, which stay
	// on local disk until they are deleted. Beyond it the oldest go up
	// after all. Default MaxDirtyBytes/2.
	MaxHeldBytes int64

	// FlushRetryBase and FlushRetryMax bound the exponential backoff between
	// attempts to upload a block that failed. Defaults 1s and 1m.
	FlushRetryBase time.Duration
	FlushRetryMax  time.Duration

	// ProtectedFraction is the share of MaxBytes the protected (re-used)
	// segment may hold before demoting to probation. Default 0.8.
	ProtectedFraction float64

	// PrefetchLimit bounds the blocks Prefetch fetches at once across the
	// cache; more are skipped. Default 16.
	PrefetchLimit int

	// FirstReadWindow: a reader's first read that misses
	// (blockstore.WithFirstRead) fetches just its range, uncached, unless
	// another first read missed the same block within this long -- then
	// the whole block is fetched and cached, as for any other miss
	// (ADR-0034). A small block of a pack is fetched whole all the same.
	// Default 10m; negative fetches whole blocks always.
	FirstReadWindow time.Duration

	// Pack, if set, packs small blocks (ADR-0022): whatever the write
	// policy, a block smaller than Pack.Below is acknowledged once it is
	// journalled, like a write-back block, and uploaded with other small
	// blocks of its profile as one pack. The layer below must be a
	// blockstore.Packer.
	Pack *PackOptions
}

// PackOptions tunes packing.
type PackOptions struct {
	// Below: blocks smaller than this are packed. Default 1 MiB.
	Below int64
	// Target: a profile's small blocks are uploaded once this many bytes
	// have gathered, in packs of about this size. Default 4 MiB.
	Target int64
	// Linger: a small block waits at most this long for others to share
	// its pack. Default 5s.
	Linger time.Duration
}

type segment int

const (
	probation segment = iota
	protected
)

type entry struct {
	id        blockstore.BlockID
	size      int64
	dirty     bool
	flushing  bool
	flushDone chan struct{} // closed when the upload in flight finishes
	attempts  int
	profile   string
	seg       segment
	elem      *list.Element
	// For a small dirty block waiting for a pack: when it was journalled,
	// and when a failed upload may be tried again.
	since, retryAt time.Time
	// ahead marks a block fetched before anyone asked for it -- by
	// Prefetch, or as a neighbour of one that was -- and not read since.
	ahead bool
	// A block stored by a writer's sync (ADR-0035) waits until due before
	// it goes up. Cancel holds one nothing refers to any more: dirty, but
	// out of the dirty budget, and not uploaded unless too many are held.
	// claimed marks one another Put stored too, which Cancel leaves alone.
	wait, held, claimed bool
	due                 time.Time
}

// Cache is Layer 1c. It implements blockstore.BlockStore over the layer
// below, normally the redundancy store.
//
// Locking: an operation on one block id holds that id's lock (c.locks) for
// its duration, so the cache never fetches, writes or deletes the same block
// twice at once. c.mu guards the in-memory index and is never held across
// network I/O.
type Cache struct {
	next      blockstore.BlockStore
	packer    blockstore.Packer // next, when packing small blocks
	opts      Options
	blocksDir string
	tmpDir    string
	idx       *index
	locks     keylock.Map[blockstore.BlockID]

	mu           sync.Mutex
	entries      map[blockstore.BlockID]*entry
	lists        [2]*list.List // front = most recently used
	segBytes     [2]int64
	protectedCap int64
	used         int64
	dirtyBytes   int64 // dirty entries plus reservations in progress
	dirtyCount   int
	dirtyFreed   chan struct{} // closed and replaced whenever dirty bytes drop
	flushPending map[blockstore.BlockID]bool
	closed       bool
	// small holds the dirty blocks waiting to be packed, smallBytes their
	// size; packForce asks the packer to upload them all now (Flush).
	small      map[blockstore.BlockID]*entry
	smallBytes int64
	packForce  bool
	packSignal chan struct{}
	// prefetching holds the blocks Prefetch is fetching.
	prefetching map[blockstore.BlockID]bool
	// firstReads holds the blocks a first read fetched part of, and when.
	firstReads map[blockstore.BlockID]time.Time
	// waiting holds the blocks a sync stored, until they are due (ADR-0035);
	// held, the order Cancel held blocks in, oldest first, some since gone;
	// heldBytes and heldCount, those still held. While holds > 0, Cancel
	// queues its blocks in cancels.
	waiting    map[blockstore.BlockID]*entry
	heldOrder  []blockstore.BlockID
	heldBytes  int64
	heldCount  int
	holds      int
	cancels    []blockstore.BlockID
	waitSignal chan struct{}
	// discards are evicted entries whose file and index row are still to
	// be deleted; the discard worker does it off the hot path.
	discards []blockstore.BlockID

	discardMu     sync.Mutex // one discard pass at a time
	discardSignal chan struct{}
	flushSignal   chan struct{}
	stop          chan struct{}
	runCtx        context.Context
	cancelRun     context.CancelFunc
	wg            sync.WaitGroup

	stats counters
}

var _ blockstore.BlockStore = (*Cache)(nil)

// New opens the cache in opts.Dir, recovering its state from a previous run:
// dirty blocks are queued for upload again, index rows whose file is missing
// or the wrong size are dropped, and block files with no index row are
// adopted as clean.
func New(opts Options, next blockstore.BlockStore) (*Cache, error) {
	if next == nil {
		return nil, fmt.Errorf("cache: no layer below")
	}
	if err := opts.normalise(); err != nil {
		return nil, err
	}
	c := &Cache{
		next:          next,
		opts:          opts,
		blocksDir:     filepath.Join(opts.Dir, "blocks"),
		tmpDir:        filepath.Join(opts.Dir, "tmp"),
		entries:       map[blockstore.BlockID]*entry{},
		lists:         [2]*list.List{list.New(), list.New()},
		protectedCap:  int64(float64(opts.MaxBytes) * opts.ProtectedFraction),
		dirtyFreed:    make(chan struct{}),
		flushPending:  map[blockstore.BlockID]bool{},
		flushSignal:   make(chan struct{}, 1),
		discardSignal: make(chan struct{}, 1),
		stop:          make(chan struct{}),
		small:         map[blockstore.BlockID]*entry{},
		packSignal:    make(chan struct{}, 1),
		prefetching:   map[blockstore.BlockID]bool{},
		firstReads:    map[blockstore.BlockID]time.Time{},
		waiting:       map[blockstore.BlockID]*entry{},
		waitSignal:    make(chan struct{}, 1),
	}
	if opts.Pack != nil {
		p, ok := next.(blockstore.Packer)
		if !ok {
			return nil, fmt.Errorf("cache: packing small blocks needs a layer below that packs them")
		}
		c.packer = p
	}
	for _, d := range []string{c.blocksDir, c.tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("cache: %w", err)
		}
	}
	// Leftover temporary files are writes that never completed.
	if tmps, err := os.ReadDir(c.tmpDir); err == nil {
		for _, t := range tmps {
			os.Remove(filepath.Join(c.tmpDir, t.Name()))
		}
	}

	ctx := context.Background()
	idx, err := openIndex(ctx, filepath.Join(opts.Dir, "index.db"))
	if err != nil {
		return nil, fmt.Errorf("cache: %w", err)
	}
	c.idx = idx
	if err := c.load(ctx); err != nil {
		idx.close()
		return nil, fmt.Errorf("cache: recover state: %w", err)
	}
	c.discardPending() // whatever loading evicted, before anyone else runs

	c.runCtx, c.cancelRun = context.WithCancel(context.Background())
	for i := 0; i < opts.FlushWorkers; i++ {
		c.wg.Add(1)
		go c.flushWorker()
	}
	c.wg.Add(1)
	go c.discardWorker()
	if c.packer != nil {
		c.wg.Add(1)
		go c.packWorker()
	}
	c.wg.Add(1)
	go c.waitWorker()
	c.signalFlush()
	return c, nil
}

func (o *Options) normalise() error {
	if o.Dir == "" {
		return fmt.Errorf("cache: no directory")
	}
	if o.MaxBytes <= 0 {
		return fmt.Errorf("cache: max_bytes must be positive")
	}
	switch o.WritePolicy {
	case "":
		o.WritePolicy = WriteThrough
	case WriteThrough, WriteBack:
	default:
		return fmt.Errorf("cache: unknown write_policy %q (want %q or %q)", o.WritePolicy, WriteThrough, WriteBack)
	}
	if o.MaxDirtyBytes == 0 {
		o.MaxDirtyBytes = o.MaxBytes / 4
	}
	if o.MaxDirtyBytes <= 0 || o.MaxDirtyBytes > o.MaxBytes {
		return fmt.Errorf("cache: max_dirty_bytes %d must be between 1 and max_bytes %d", o.MaxDirtyBytes, o.MaxBytes)
	}
	if o.FlushWorkers == 0 {
		o.FlushWorkers = 4
	}
	if o.FlushWorkers < 0 {
		return fmt.Errorf("cache: flush workers must be positive")
	}
	if o.WaitFor == 0 {
		o.WaitFor = 10 * time.Second
	}
	if o.MaxHeldBytes == 0 {
		o.MaxHeldBytes = o.MaxDirtyBytes / 2
	}
	if o.MaxHeldBytes < 0 {
		return fmt.Errorf("cache: max held bytes must be positive")
	}
	if o.PrefetchLimit == 0 {
		o.PrefetchLimit = 16
	}
	if o.PrefetchLimit < 0 {
		return fmt.Errorf("cache: prefetch limit must be positive")
	}
	if o.FirstReadWindow == 0 {
		o.FirstReadWindow = 10 * time.Minute
	}
	if o.FlushRetryBase == 0 {
		o.FlushRetryBase = time.Second
	}
	if o.FlushRetryMax == 0 {
		o.FlushRetryMax = time.Minute
	}
	if o.ProtectedFraction == 0 {
		o.ProtectedFraction = 0.8
	}
	if o.ProtectedFraction <= 0 || o.ProtectedFraction >= 1 {
		return fmt.Errorf("cache: protected fraction %v must be between 0 and 1", o.ProtectedFraction)
	}
	if p := o.Pack; p != nil {
		q := *p // the caller's options stay as given
		if q.Below == 0 {
			q.Below = 1 << 20
		}
		if q.Target == 0 {
			q.Target = 4 << 20
		}
		if q.Linger == 0 {
			q.Linger = 5 * time.Second
		}
		if q.Below <= 0 || q.Target < q.Below || q.Linger < 0 || q.Target > o.MaxDirtyBytes {
			return fmt.Errorf("cache: packing blocks below %d bytes into %d-byte packs needs 0 < below <= target <= max_dirty_bytes (%d)",
				q.Below, q.Target, o.MaxDirtyBytes)
		}
		o.Pack = &q
	}
	return nil
}

// isSmall reports whether a block of size bytes is packed.
func (c *Cache) isSmall(size int64) bool { return c.packer != nil && size < c.opts.Pack.Below }

// load rebuilds the in-memory index from index.db and the block files.
func (c *Cache) load(ctx context.Context) error {
	rows, err := c.idx.all(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		info, err := os.Stat(c.blockPath(r.id))
		if err != nil || info.Size() != r.size {
			if r.dirty {
				c.stats.lostDirty.Add(1)
			}
			c.idx.remove(ctx, r.id)
			c.removeBlock(r.id)
			continue
		}
		seg := probation
		if r.protected {
			seg = protected
		}
		e := &entry{id: r.id, size: r.size, dirty: r.dirty, profile: r.profile, seg: seg}
		e.elem = c.lists[seg].PushFront(e) // rows arrive least recent first
		c.entries[r.id] = e
		c.used += r.size
		c.segBytes[seg] += r.size
		if r.dirty {
			c.dirtyBytes += r.size
			c.dirtyCount++
			if c.isSmall(r.size) {
				c.small[r.id] = e // journalled before a restart: due at once
				c.smallBytes += r.size
			} else {
				c.flushPending[r.id] = true
			}
		}
	}

	// Block files with no row: written by a Put that crashed before it was
	// journalled (so never acknowledged), or a clean fill whose row was lost.
	// Either way the content is what its name says or the read check catches
	// it, so adopt them as clean.
	err = filepath.WalkDir(c.blocksDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		id, perr := blockstore.ParseID(d.Name())
		if perr != nil {
			return os.Remove(path)
		}
		if _, known := c.entries[id]; known {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if err := c.idx.insert(ctx, indexRow{id: id, size: info.Size()}); err != nil {
			return err
		}
		e := &entry{id: id, size: info.Size(), seg: probation}
		e.elem = c.lists[probation].PushBack(e)
		c.entries[id] = e
		c.used += e.size
		c.segBytes[probation] += e.size
		return nil
	})
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.evictLocked()
	c.mu.Unlock()
	return nil
}

func (c *Cache) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// ---- BlockStore ------------------------------------------------------------

// Get implements blockstore.BlockStore. A whole-block hit is served from
// disk after verifying it against the block id; a hit for part of a block
// reads only that part and is not verified, like any range read (ADR-0007):
// Layer 2 authenticates every frame and re-reads the whole block when one
// fails, and that read is verified. A miss, or a hit that fails
// verification, fetches the whole block from below, verifies it, and caches
// it.
func (c *Cache) Get(ctx context.Context, id blockstore.BlockID, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.isClosed() {
		return nil, ErrClosed
	}
	unlock := c.locks.Lock(id)
	defer unlock()

	if part, ok, err := c.rangeHit(id, offset, length); err != nil || ok {
		return part, err
	}
	data, ok, err := c.hit(id)
	if err != nil {
		return nil, err
	}
	if ok {
		return sliceOwned(data, offset, length)
	}

	c.stats.misses.Add(1)
	nr, neighbourly := c.next.(blockstore.NeighbourReader)
	if length >= 0 && blockstore.IsFirstRead(ctx) && !(neighbourly && nr.Packed(ctx, id)) && c.firstMiss(id) {
		// A reader's first read, perhaps its only one: just the range,
		// uncached, and unverified like any range read (ADR-0007); Layer 2
		// authenticates its frames. A whole block is checked and kept. A
		// small block of a pack is fetched whole, as any read of it is: it
		// costs about what its range would, and a pack read whole for its
		// second piece read serves the rest of its pieces (ADR-0023).
		part, err := c.next.Get(ctx, id, offset, length)
		if err != nil {
			return nil, err
		}
		if offset == 0 && blockstore.Sum(part) == id {
			if err := c.admit(context.WithoutCancel(ctx), id, part, false, ""); err != nil {
				c.stats.admitErrors.Add(1)
			}
		} else {
			c.stats.rangeFetched.Add(1)
		}
		return part, nil
	}
	var neighbours []blockstore.Block
	if neighbourly {
		data, neighbours, err = nr.GetWithNeighbours(ctx, id)
	} else {
		data, err = c.next.Get(ctx, id, 0, -1)
	}
	if err != nil {
		return nil, err
	}
	if blockstore.Sum(data) != id {
		return nil, fmt.Errorf("cache: get %s: %w: layer below returned the wrong block", id, blockstore.ErrCorrupt)
	}
	if err := c.admit(context.WithoutCancel(ctx), id, data, false, ""); err != nil {
		c.stats.admitErrors.Add(1)
	}
	if len(neighbours) > 0 {
		c.keep(neighbours)
	}
	return sliceOwned(data, offset, length)
}

// sliceOwned applies a range to a block buffer the caller may keep: the
// whole buffer is returned as is, a part of it is copied so the rest can be
// freed.
func sliceOwned(data []byte, offset, length int64) ([]byte, error) {
	start, end, err := blockstore.ResolveRange(int64(len(data)), offset, length)
	if err != nil {
		return nil, err
	}
	if blockstore.IsWhole(int64(len(data)), start, end) {
		return data, nil
	}
	return append([]byte(nil), data[start:end]...), nil
}

// rangeHit serves part of a cached block straight from its file, without
// verifying the block: hashing a 4 MiB block for every small read made the
// cache slower than the disks behind it. ok is false when the block is not
// cached, the range is the whole block, or the file cannot be read; the
// caller then goes on as for a whole-block read, which verifies the copy
// and drops it if it is damaged. The caller holds id's lock.
func (c *Cache) rangeHit(id blockstore.BlockID, offset, length int64) (part []byte, ok bool, err error) {
	c.mu.Lock()
	e := c.entries[id]
	c.mu.Unlock()
	if e == nil {
		return nil, false, nil
	}
	start, end, err := blockstore.ResolveRange(e.size, offset, length)
	if err != nil {
		return nil, false, err
	}
	if blockstore.IsWhole(e.size, start, end) {
		return nil, false, nil
	}
	part, rerr := c.readRange(id, start, end-start)
	if rerr != nil {
		return nil, false, nil
	}
	c.touch(e)
	c.stats.hits.Add(1)
	c.stats.readBytes.Add(uint64(len(part)))
	return part, true, nil
}

// hit returns the cached, verified contents of id. ok is false on a miss,
// including when the cached copy failed verification and was dropped. The
// caller holds id's lock.
func (c *Cache) hit(id blockstore.BlockID) (data []byte, ok bool, err error) {
	c.mu.Lock()
	e := c.entries[id]
	c.mu.Unlock()
	if e == nil {
		return nil, false, nil
	}
	data, rerr := c.readBlock(id)
	c.stats.readBytes.Add(uint64(len(data)))
	if rerr == nil && int64(len(data)) == e.size && blockstore.Sum(data) == id {
		c.touch(e)
		c.stats.hits.Add(1)
		return data, true, nil
	}

	c.mu.Lock()
	still, dirty := c.entries[id] == e, e.dirty
	c.mu.Unlock()
	if !still {
		return nil, false, nil // evicted while we read it
	}
	c.stats.corruptDropped.Add(1)
	c.drop(e)
	if dirty {
		// The only copy of an acknowledged write is damaged. Say so rather
		// than let the layer below answer "not found".
		c.stats.lostDirty.Add(1)
		return nil, false, fmt.Errorf("cache: get %s: %w: unflushed block failed verification", id, blockstore.ErrCorrupt)
	}
	return nil, false, nil
}

// Put implements blockstore.BlockStore.
func (c *Cache) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := blockstore.Verify(id, data); err != nil {
		return err
	}
	if c.isClosed() {
		return ErrClosed
	}
	unlock := c.locks.Lock(id)
	defer unlock()

	// A writer's sync: the block may be replaced within seconds (ADR-0035).
	wait := blockstore.IsWait(ctx) && c.opts.WaitFor > 0
	c.mu.Lock()
	_, present := c.entries[id]
	c.mu.Unlock()
	if present {
		// Content-addressed: cached means stored, or being stored.
		return c.putPresent(ctx, id, wait)
	}

	size := int64(len(data))
	small := c.isSmall(size)
	if !small && (size > c.opts.MaxDirtyBytes || !wait && c.opts.WritePolicy == WriteThrough) {
		if err := c.next.Put(ctx, id, data); err != nil {
			return err
		}
		if err := c.admit(context.WithoutCancel(ctx), id, data, false, ""); err != nil {
			c.stats.admitErrors.Add(1)
		}
		return nil
	}

	if err := c.reserveDirty(ctx, size); err != nil {
		return err
	}
	profile, _ := blockstore.ProfileFrom(ctx)
	if err := c.admit(ctx, id, data, true, profile); err != nil {
		c.mu.Lock()
		c.releaseDirtyLocked(size)
		c.mu.Unlock()
		return fmt.Errorf("cache: put %s: %w", id, err)
	}
	if small {
		// The packer uploads it with others; wake it once a pack's worth
		// has gathered, rather than for every block.
		c.mu.Lock()
		full := c.smallBytes >= c.opts.Pack.Target
		c.mu.Unlock()
		if full {
			c.signalPack()
		}
		return nil
	}
	if wait {
		c.startWait(id)
		return nil
	}
	c.enqueueFlush(id)
	return nil
}

// Delete implements blockstore.BlockStore. A dirty block deleted before its
// upload is never uploaded; one deleted mid-upload is deleted again below
// once the upload finishes.
func (c *Cache) Delete(ctx context.Context, id blockstore.BlockID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.isClosed() {
		return ErrClosed
	}
	unlock := c.locks.Lock(id)
	defer unlock()
	c.mu.Lock()
	e := c.entries[id]
	var uploading chan struct{}
	if e != nil && e.flushing {
		uploading = e.flushDone
	}
	c.mu.Unlock()
	if e != nil {
		c.drop(e)
	}
	// An upload already in flight would otherwise land after the delete
	// below and bring the block back.
	if uploading != nil {
		select {
		case <-uploading:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.next.Delete(ctx, id)
}

// Stat implements blockstore.BlockStore.
func (c *Cache) Stat(ctx context.Context, id blockstore.BlockID) (blockstore.Info, error) {
	if err := ctx.Err(); err != nil {
		return blockstore.Info{}, err
	}
	if c.isClosed() {
		return blockstore.Info{}, ErrClosed
	}
	c.mu.Lock()
	e := c.entries[id]
	c.mu.Unlock()
	if e != nil {
		return blockstore.Info{ID: id, Size: e.size}, nil
	}
	return c.next.Stat(ctx, id)
}

// ---- Index maintenance -------------------------------------------------------

// admit stores data as a new cache entry. The caller holds id's lock and has
// checked the entry is absent; for a dirty entry it has reserved the dirty
// bytes. A clean entry is written without fsync -- if it is torn by a crash,
// the read check drops it -- but a dirty one is durable before admit returns.
func (c *Cache) admit(ctx context.Context, id blockstore.BlockID, data []byte, dirty bool, profile string) error {
	size := int64(len(data))
	if size > c.opts.MaxBytes {
		return nil
	}
	if err := c.writeBlock(id, data, dirty); err != nil {
		return err
	}
	if err := c.idx.insert(ctx, indexRow{id: id, size: size, dirty: dirty, profile: profile}); err != nil {
		c.removeBlock(id)
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := &entry{id: id, size: size, dirty: dirty, profile: profile, seg: probation, since: time.Now()}
	e.elem = c.lists[probation].PushFront(e)
	c.entries[id] = e
	c.used += size
	c.segBytes[probation] += size
	if dirty {
		c.dirtyCount++
		if c.isSmall(size) {
			c.small[id] = e
			c.smallBytes += size
		}
	}
	c.evictLocked()
	return nil
}

// touch records a hit: a probationary entry is promoted to the protected
// segment, which in turn demotes its least recent entries back to probation
// once it outgrows its share.
func (c *Cache) touch(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[e.id] != e {
		return
	}
	if e.ahead {
		e.ahead = false
		c.stats.aheadUsed.Add(1)
	}
	if e.seg == protected {
		c.lists[protected].MoveToFront(e.elem)
		return
	}
	c.move(e, protected)
	for c.segBytes[protected] > c.protectedCap && c.lists[protected].Len() > 1 {
		c.move(c.lists[protected].Back().Value.(*entry), probation)
	}
}

func (c *Cache) move(e *entry, to segment) {
	c.lists[e.seg].Remove(e.elem)
	c.segBytes[e.seg] -= e.size
	e.seg = to
	e.elem = c.lists[to].PushFront(e)
	c.segBytes[to] += e.size
}

// evictLocked removes clean entries, least recently used probationary ones
// first, until the cache fits. Dirty entries are pinned.
//
// It only updates the in-memory index, under c.mu. Deleting the file and
// the index row -- disk work and a synced commit -- is left to the discard
// worker, so hits and misses on other blocks never wait behind it
// (ADR-0016).
func (c *Cache) evictLocked() {
	evicted := false
	for c.used > c.opts.MaxBytes {
		victim := c.oldestClean(probation)
		if victim == nil {
			victim = c.oldestClean(protected)
		}
		if victim == nil {
			break // only dirty blocks left; the dirty cap bounds this
		}
		c.removeLocked(victim)
		c.discards = append(c.discards, victim.id)
		c.stats.evictions.Add(1)
		if victim.ahead {
			c.stats.aheadUnused.Add(1) // fetched ahead, never read
		}
		evicted = true
	}
	if evicted {
		select {
		case c.discardSignal <- struct{}{}:
		default:
		}
	}
}

func (c *Cache) discardWorker() {
	defer c.wg.Done()
	for {
		select {
		case <-c.discardSignal:
			c.discardPending()
		case <-c.stop:
			return
		}
	}
}

// discardPending deletes the files and index rows of evicted entries. Each
// is deleted under the block's own lock, and skipped if the block was
// admitted again meanwhile, so a newer copy -- possibly an unflushed write
// -- is never deleted. It returns once every eviction so far is done.
func (c *Cache) discardPending() {
	c.discardMu.Lock()
	defer c.discardMu.Unlock()
	c.mu.Lock()
	ids := c.discards
	c.discards = nil
	c.mu.Unlock()
	for _, id := range ids {
		unlock := c.locks.Lock(id)
		c.mu.Lock()
		back := c.entries[id] != nil
		c.mu.Unlock()
		if !back {
			c.removeBlock(id)
			c.idx.remove(context.Background(), id)
		}
		unlock()
	}
}

func (c *Cache) oldestClean(seg segment) *entry {
	for el := c.lists[seg].Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*entry); !e.dirty {
			return e
		}
	}
	return nil
}

// removeLocked takes e out of the in-memory index.
func (c *Cache) removeLocked(e *entry) {
	c.lists[e.seg].Remove(e.elem)
	delete(c.entries, e.id)
	delete(c.flushPending, e.id)
	c.used -= e.size
	c.segBytes[e.seg] -= e.size
	c.unwaitLocked(e)
	switch {
	case e.held: // out of the dirty budget already
		e.held = false
		c.heldBytes -= e.size
		c.heldCount--
	case e.dirty:
		c.dirtyCount--
		c.releaseDirtyLocked(e.size)
		c.unsmallLocked(e)
	}
}

// unsmallLocked takes e off the list of blocks waiting for a pack.
func (c *Cache) unsmallLocked(e *entry) {
	if c.small[e.id] == e {
		delete(c.small, e.id)
		c.smallBytes -= e.size
	}
}

// drop removes an entry and its file and row. The caller holds e.id's lock.
func (c *Cache) drop(e *entry) {
	c.mu.Lock()
	if c.entries[e.id] != e {
		c.mu.Unlock()
		return
	}
	c.removeLocked(e)
	c.mu.Unlock()
	c.removeBlock(e.id)
	c.idx.remove(context.Background(), e.id)
}

// ---- Write-back ------------------------------------------------------------

// reserveDirty claims size bytes of the dirty budget, waiting for uploads to
// free space if necessary. A block is always admitted when nothing else is
// dirty, so one block larger than the remaining budget cannot deadlock.
func (c *Cache) reserveDirty(ctx context.Context, size int64) error {
	waited := false
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return ErrClosed
		}
		if c.dirtyBytes+size <= c.opts.MaxDirtyBytes || c.dirtyBytes == 0 {
			c.dirtyBytes += size
			c.mu.Unlock()
			return nil
		}
		freed := c.dirtyFreed
		// Blocks waiting after a sync give way: the budget is for writes
		// (ADR-0035).
		hurried := c.hurryLocked()
		c.mu.Unlock()
		if hurried {
			c.signalFlush()
			c.signalPack()
		}
		if !waited {
			waited = true
			c.stats.backpressureWaits.Add(1)
		}
		select {
		case <-freed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *Cache) releaseDirtyLocked(size int64) {
	c.dirtyBytes -= size
	close(c.dirtyFreed)
	c.dirtyFreed = make(chan struct{})
}

func (c *Cache) enqueueFlush(id blockstore.BlockID) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.flushPending[id] = true
	c.mu.Unlock()
	c.signalFlush()
}

func (c *Cache) signalFlush() {
	select {
	case c.flushSignal <- struct{}{}:
	default:
	}
}

func (c *Cache) nextFlush() (blockstore.BlockID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.flushPending {
		delete(c.flushPending, id)
		if len(c.flushPending) > 0 {
			c.signalFlush() // wake another worker for the rest
		}
		return id, true
	}
	return blockstore.BlockID{}, false
}

func (c *Cache) flushWorker() {
	defer c.wg.Done()
	for {
		select {
		case <-c.stop:
			return
		default:
		}
		id, ok := c.nextFlush()
		if !ok {
			select {
			case <-c.flushSignal:
				continue
			case <-c.stop:
				return
			}
		}
		c.flushOne(id)
	}
}

// flushOne uploads one dirty block. The upload runs without the block's lock,
// so reads of a block being uploaded are not held up behind the network. A
// Delete that arrives meanwhile drops the entry and waits on flushDone before
// deleting below, so the upload can never resurrect a deleted block. Blocks
// still waiting or held (ADR-0035) are left for when they are due.
func (c *Cache) flushOne(id blockstore.BlockID) {
	c.mu.Lock()
	e := c.entries[id]
	if e == nil || !e.dirty || e.flushing || e.wait || e.held || c.isSmall(e.size) {
		c.mu.Unlock()
		return // small blocks go up in packs (packRound)
	}
	e.flushing = true
	e.flushDone = make(chan struct{})
	c.mu.Unlock()
	c.upload(c.runCtx, e, false)
}

// finishFlush ends the upload in flight for e and wakes a waiting Delete.
func (c *Cache) finishFlush(e *entry) {
	c.mu.Lock()
	e.flushing = false
	done := e.flushDone
	e.flushDone = nil
	c.mu.Unlock()
	if done != nil {
		close(done)
	}
}

func (c *Cache) backoff(attempts int) time.Duration {
	d := c.opts.FlushRetryBase
	for i := 1; i < attempts && d < c.opts.FlushRetryMax; i++ {
		d *= 2
	}
	return min(d, c.opts.FlushRetryMax)
}

// Flush uploads every dirty block now, retrying failures, and returns once
// none remain or ctx is done. Blocks waiting after a sync go too; held ones
// -- nothing refers to them (ADR-0035) -- do not.
func (c *Cache) Flush(ctx context.Context) error {
	kick := func() {
		c.mu.Lock()
		for id, e := range c.entries {
			if e.dirty && !e.held && !e.flushing && !c.isSmall(e.size) {
				c.unwaitLocked(e)
				c.flushPending[id] = true
			}
		}
		if len(c.small) > 0 {
			c.packForce = true
		}
		c.mu.Unlock()
		c.signalFlush()
		c.signalPack()
	}
	kick()
	retry := time.NewTicker(c.opts.FlushRetryBase)
	defer retry.Stop()
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return ErrClosed
		}
		if c.dirtyCount == 0 {
			c.mu.Unlock()
			return nil
		}
		freed := c.dirtyFreed
		c.mu.Unlock()
		select {
		case <-freed:
		case <-retry.C:
			kick()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close stops the upload workers and saves recency order. It does not wait
// for dirty blocks to upload -- call Flush first for that -- but they are
// safe on disk and upload when the cache next opens.
func (c *Cache) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.dirtyFreed) // wake writers waiting for budget
	c.dirtyFreed = make(chan struct{})
	c.mu.Unlock()

	close(c.stop)
	c.cancelRun()
	c.wg.Wait()
	c.discardPending()

	c.mu.Lock()
	var rows []indexRow
	for _, seg := range []segment{probation, protected} {
		rank := int64(0)
		for el := c.lists[seg].Back(); el != nil; el = el.Prev() {
			e := el.Value.(*entry)
			rows = append(rows, indexRow{id: e.id, protected: seg == protected, rank: rank})
			rank++
		}
	}
	c.mu.Unlock()
	err := c.idx.saveOrder(context.Background(), rows)
	return errors.Join(err, c.idx.close())
}

// ---- Stats -----------------------------------------------------------------

type counters struct {
	hits, misses, evictions atomic.Uint64
	corruptDropped          atomic.Uint64
	flushed, flushErrors    atomic.Uint64
	backpressureWaits       atomic.Uint64
	lostDirty, admitErrors  atomic.Uint64
	readBytes               atomic.Uint64
	packs, packed           atomic.Uint64
	prefetched, kept        atomic.Uint64
	aheadUsed, aheadUnused  atomic.Uint64
	prefetchSkipped         atomic.Uint64
	rangeFetched            atomic.Uint64
	canceled, heldUploaded  atomic.Uint64
}

// Stats is a snapshot of the cache's counters and occupancy.
type Stats struct {
	Hits, Misses, Evictions uint64

	// CorruptDropped counts cached copies that failed verification and were
	// discarded.
	CorruptDropped uint64

	// Flushed and FlushErrors count write-back upload successes and failed
	// attempts.
	Flushed, FlushErrors uint64

	// BackpressureWaits counts Puts that had to wait for the dirty budget.
	BackpressureWaits uint64

	// LostDirty counts acknowledged write-back blocks lost before upload. It
	// should always be zero; anything else is an incident.
	LostDirty uint64

	// AdmitErrors counts blocks that could not be written into the cache.
	// The operation itself still succeeded.
	AdmitErrors uint64

	// ReadBytes counts bytes read from cached block files to answer hits.
	// Against the bytes the hits returned, it shows how much reading the
	// cache does per byte served.
	ReadBytes uint64

	// Packs counts packs uploaded, Packed the small blocks in them
	// (ADR-0022). Both are also counted in Flushed's blocks.
	Packs, Packed uint64

	// Fetching ahead (ADR-0023): blocks Prefetch fetched, a pack's
	// neighbours kept, and of both, how many were then read and how many
	// were evicted unread. PrefetchSkipped counts blocks not fetched ahead
	// because PrefetchLimit fetches were already running.
	Prefetched, Kept, AheadUsed, AheadUnused, PrefetchSkipped uint64

	// RangeFetched counts first reads that fetched just their range,
	// uncached (ADR-0034).
	RangeFetched uint64

	// Blocks a sync stored (ADR-0035): Canceled counts those held back
	// because nothing referred to them any more, HeldUploaded those held
	// that went up after all, too many being held. SyncWaiting are waiting
	// to go up; HeldBlocks and HeldBytes are held, on this disk only.
	Canceled, HeldUploaded uint64
	SyncWaiting            int
	HeldBlocks             int
	HeldBytes              int64

	Blocks, DirtyBlocks   int
	UsedBytes, DirtyBytes int64
	// WaitingBlocks and WaitingBytes are the small blocks journalled and
	// waiting to go up in a pack: on this disk only, until they do.
	WaitingBlocks int
	WaitingBytes  int64
}

// Stats returns a snapshot.
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	blocks, dirty, used, dirtyBytes := len(c.entries), c.dirtyCount, c.used, c.dirtyBytes
	waiting, waitingBytes := len(c.small), c.smallBytes
	syncWaiting, heldBlocks, heldBytes := len(c.waiting), c.heldCount, c.heldBytes
	c.mu.Unlock()
	return Stats{
		Hits:              c.stats.hits.Load(),
		Misses:            c.stats.misses.Load(),
		Evictions:         c.stats.evictions.Load(),
		CorruptDropped:    c.stats.corruptDropped.Load(),
		Flushed:           c.stats.flushed.Load(),
		FlushErrors:       c.stats.flushErrors.Load(),
		BackpressureWaits: c.stats.backpressureWaits.Load(),
		LostDirty:         c.stats.lostDirty.Load(),
		AdmitErrors:       c.stats.admitErrors.Load(),
		ReadBytes:         c.stats.readBytes.Load(),
		Packs:             c.stats.packs.Load(),
		Packed:            c.stats.packed.Load(),
		Prefetched:        c.stats.prefetched.Load(),
		Kept:              c.stats.kept.Load(),
		AheadUsed:         c.stats.aheadUsed.Load(),
		AheadUnused:       c.stats.aheadUnused.Load(),
		PrefetchSkipped:   c.stats.prefetchSkipped.Load(),
		RangeFetched:      c.stats.rangeFetched.Load(),
		Canceled:          c.stats.canceled.Load(),
		HeldUploaded:      c.stats.heldUploaded.Load(),
		SyncWaiting:       syncWaiting,
		HeldBlocks:        heldBlocks,
		HeldBytes:         heldBytes,
		Blocks:            blocks,
		DirtyBlocks:       dirty,
		UsedBytes:         used,
		DirtyBytes:        dirtyBytes,
		WaitingBlocks:     waiting,
		WaitingBytes:      waitingBytes,
	}
}

// Contains reports whether id is cached, and whether it is dirty.
func (c *Cache) Contains(id blockstore.BlockID) (cached, dirty bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	return ok, ok && e.dirty
}
