package crypto

import (
	"container/list"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// Options configures an Engine.
type Options struct {
	// Store is Layer 1. It may be nil for an engine that only seals blobs and
	// secrets, such as one used before a pool exists.
	Store blockstore.BlockStore

	// Keys holds the KEKs. Required.
	Keys *keys.Ring

	// BlockFrames is how many frames make a new file's block. Default
	// DefaultBlockFrames (16 MiB blocks, ADR-0071).
	BlockFrames int

	// SmallBlockFrames is how many make a small block: of files written in
	// small scattered pieces, or by several writers at once, where a big
	// block would be stored again for each piece -- a disk's, an S3
	// upload's staging file (NewFile). Default DefaultSmallBlockFrames (4
	// MiB blocks), or BlockFrames if that is fewer.
	SmallBlockFrames int

	// FrameSize defaults to FrameSize. Smaller values exist for tests and
	// must not be used in production.
	FrameSize int

	// BeforePut, if set, runs before every block is stored, with the block's
	// id. Layer 3 pins the id here (ADR-0009); an error stops the write.
	BeforePut func(ctx context.Context, id blockstore.BlockID) error

	// DEKCacheSize bounds how many unwrapped data keys are kept in memory.
	// Default 1024; negative disables the cache.
	DEKCacheSize int

	// DEKCacheTTL is how long an unwrapped data key stays cached. Default
	// 10 minutes.
	DEKCacheTTL time.Duration

	// ParallelPuts is how many blocks one write stores at once (ADR-0069):
	// a file's blocks go up together rather than one after another, which
	// is what distant accounts need. Default 8; 1 stores them one at a
	// time.
	ParallelPuts int

	// PrefetchBlocks is how many blocks ahead a file read from start to end
	// asks the store to fetch in the background, when the store is a
	// blockstore.Prefetcher (ADR-0023), counted in small blocks: a file of
	// bigger ones fetches as many bytes ahead, at least a block (ADR-0071).
	// Default 4 (16 MiB); negative disables.
	PrefetchBlocks int

	// Rand and Now replace crypto/rand and time.Now, for tests.
	Rand io.Reader
	Now  func() time.Time
}

// Engine is Layer 2. It is safe for concurrent use.
type Engine struct {
	store     blockstore.BlockStore
	ring      *keys.Ring
	geom      geometry // a new file's
	small     geometry // a new file's of small blocks
	frameSize int
	beforePut func(context.Context, blockstore.BlockID) error
	rand      io.Reader
	cache     *dekCache
	prefetch  int64 // blocks to fetch ahead; 0 when off
	parallel  int   // blocks one write stores at once
	stats     counters
}

// New validates the options and returns an Engine.
func New(opts Options) (*Engine, error) {
	if opts.Keys == nil {
		return nil, fmt.Errorf("crypto: no key ring")
	}
	if opts.FrameSize == 0 {
		opts.FrameSize = FrameSize
	}
	if opts.BlockFrames == 0 {
		opts.BlockFrames = DefaultBlockFrames
	}
	g, err := newGeometry(opts.FrameSize, opts.BlockFrames)
	if err != nil {
		return nil, fmt.Errorf("crypto: %w", err)
	}
	if opts.SmallBlockFrames == 0 {
		opts.SmallBlockFrames = min(DefaultSmallBlockFrames, opts.BlockFrames)
	}
	small, err := newGeometry(opts.FrameSize, opts.SmallBlockFrames)
	if err != nil {
		return nil, fmt.Errorf("crypto: small blocks: %w", err)
	}
	if opts.Rand == nil {
		opts.Rand = rand.Reader
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.DEKCacheSize == 0 {
		opts.DEKCacheSize = 1024
	}
	if opts.DEKCacheTTL == 0 {
		opts.DEKCacheTTL = 10 * time.Minute
	}
	if opts.PrefetchBlocks == 0 {
		opts.PrefetchBlocks = 4
	}
	if opts.ParallelPuts <= 0 {
		opts.ParallelPuts = defaultParallelPuts
	}
	e := &Engine{
		store: opts.Store, ring: opts.Keys, geom: g, small: small, frameSize: opts.FrameSize,
		beforePut: opts.BeforePut, rand: opts.Rand, parallel: opts.ParallelPuts,
	}
	if _, ok := opts.Store.(blockstore.Prefetcher); ok && opts.PrefetchBlocks > 0 {
		e.prefetch = int64(opts.PrefetchBlocks)
	}
	if opts.DEKCacheSize > 0 {
		e.cache = newDEKCache(opts.DEKCacheSize, opts.DEKCacheTTL, opts.Now)
	}
	return e, nil
}

func (e *Engine) random(b []byte) error {
	if _, err := io.ReadFull(e.rand, b); err != nil {
		return fmt.Errorf("crypto: randomness: %w", err)
	}
	return nil
}

// kekKey carries WithKEK's choice in a context.
type kekKey struct{}

// WithKEK makes the file keys made or re-wrapped under ctx wrapped by the
// KEK named id rather than the ring's current one: a private volume's own
// key (ADR-0045). The ring must hold it.
func WithKEK(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, kekKey{}, id)
}

// target is the KEK file keys made or re-wrapped under ctx are wrapped by.
func (e *Engine) target(ctx context.Context) string {
	if id, _ := ctx.Value(kekKey{}).(string); id != "" {
		return id
	}
	return e.ring.Current()
}

// wrap wraps dek for file key id by the KEK ctx names (WithKEK), or the
// current one.
func (e *Engine) wrap(ctx context.Context, dek []byte, id [KeyIDSize]byte) (string, []byte, error) {
	if kek, _ := ctx.Value(kekKey{}).(string); kek != "" {
		wrapped, err := e.ring.WrapWith(ctx, kek, dek, dekAAD(id))
		return kek, wrapped, err
	}
	return e.ring.Wrap(ctx, dek, dekAAD(id))
}

// newFileKey makes a fresh data key and wraps it with the current KEK, or
// the one ctx names (WithKEK).
func (e *Engine) newFileKey(ctx context.Context) (FileKey, []byte, error) {
	var fk FileKey
	dek := make([]byte, DEKSize)
	if err := e.random(fk.ID[:]); err != nil {
		return FileKey{}, nil, err
	}
	if err := e.random(dek); err != nil {
		return FileKey{}, nil, err
	}
	kek, wrapped, err := e.wrap(ctx, dek, fk.ID)
	if err != nil {
		return FileKey{}, nil, fmt.Errorf("crypto: new file key: %w", err)
	}
	fk.KEK, fk.Wrapped = kek, wrapped
	if e.cache != nil {
		e.cache.put(fk.ID, dek)
	}
	return fk, dek, nil
}

// dek returns the unwrapped data key of fk, from the cache when possible.
// The slice belongs to the caller.
func (e *Engine) dek(ctx context.Context, fk FileKey) ([]byte, error) {
	if err := fk.validate(); err != nil {
		return nil, err
	}
	if e.cache != nil {
		if d, ok := e.cache.get(fk.ID); ok {
			return d, nil
		}
	}
	e.stats.keyUnwraps.Add(1)
	d, err := e.ring.Unwrap(ctx, fk.KEK, fk.Wrapped, dekAAD(fk.ID))
	if err != nil {
		return nil, fmt.Errorf("crypto: unwrap file key: %w", err)
	}
	if len(d) != DEKSize {
		return nil, fmt.Errorf("crypto: unwrapped data key is %d bytes", len(d))
	}
	if e.cache != nil {
		e.cache.put(fk.ID, d)
	}
	return d, nil
}

// CurrentKEK is the id of the KEK new file keys are wrapped by.
func (e *Engine) CurrentKEK() string { return e.ring.Current() }

// Rewrap re-wraps a file key with the ring's current KEK, or the one ctx
// names (WithKEK), for KEK rotation. The data key, and therefore every
// stored block, is unchanged: rotation is a metadata update. A key already
// wrapped by that KEK is returned as is.
func (e *Engine) Rewrap(ctx context.Context, fk FileKey) (FileKey, error) {
	if err := fk.validate(); err != nil {
		return FileKey{}, err
	}
	if fk.KEK == e.target(ctx) {
		return fk, nil
	}
	e.stats.keyUnwraps.Add(1)
	d, err := e.ring.Unwrap(ctx, fk.KEK, fk.Wrapped, dekAAD(fk.ID))
	if err != nil {
		return FileKey{}, fmt.Errorf("crypto: rewrap: %w", err)
	}
	defer clear(d)
	kek, wrapped, err := e.wrap(ctx, d, fk.ID)
	if err != nil {
		return FileKey{}, fmt.Errorf("crypto: rewrap: %w", err)
	}
	return FileKey{ID: fk.ID, KEK: kek, Wrapped: wrapped}, nil
}

// ForgetKeys empties the data-key cache, for example after a KEK is revoked.
func (e *Engine) ForgetKeys() {
	if e.cache != nil {
		e.cache.clear()
	}
}

// storeBlock encrypts block index i of a file with geometry g under a fresh
// salt and stores it, or returns a hole for an all-zero block.
func (e *Engine) storeBlock(ctx context.Context, g geometry, fk FileKey, dek []byte, i int64, plain []byte) (BlockRef, error) {
	ref, hole, err := e.salted(ctx, plain)
	if err != nil || hole {
		return BlockRef{}, err
	}
	return e.sealAndPut(ctx, g, fk, dek, i, plain, ref)
}

// salted readies block plain for storing: a fresh salt, or a hole for an
// all-zero block. One at a time: the randomness may be a test's.
func (e *Engine) salted(ctx context.Context, plain []byte) (ref BlockRef, hole bool, err error) {
	if err := ctx.Err(); err != nil {
		return BlockRef{}, false, err
	}
	if e.store == nil {
		return BlockRef{}, false, ErrNoStore
	}
	if allZero(plain) {
		e.stats.holes.Add(1)
		return BlockRef{}, true, nil
	}
	if err := e.random(ref.Salt[:]); err != nil {
		return BlockRef{}, false, err
	}
	return ref, false, nil
}

// sealAndPut encrypts block index i under ref's salt and stores it. Safe
// to run for several blocks at once.
func (e *Engine) sealAndPut(ctx context.Context, g geometry, fk FileKey, dek []byte, i int64, plain []byte, ref BlockRef) (BlockRef, error) {
	if err := ctx.Err(); err != nil {
		return BlockRef{}, err
	}
	aead, err := deriveAEAD(dek, ref.Salt, blockKeyInfo, fk.ID)
	if err != nil {
		return BlockRef{}, err
	}
	ct := sealBlock(aead, g, fk.ID, uint64(i*g.frames), plain)
	ref.ID = blockstore.Sum(ct)
	if e.beforePut != nil {
		if err := e.beforePut(ctx, ref.ID); err != nil {
			return BlockRef{}, fmt.Errorf("crypto: before storing block %d: %w", i, err)
		}
	}
	if err := e.store.Put(ctx, ref.ID, ct); err != nil {
		return BlockRef{}, fmt.Errorf("crypto: store block %d: %w", i, err)
	}
	e.stats.blocksWritten.Add(1)
	return ref, nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func (e *Engine) newMeta(fk FileKey) FileMeta {
	return FileMeta{Format: FormatVersion, FrameSize: e.frameSize, BlockFrames: int(e.geom.frames), Key: fk}
}

// ---- Data-key cache -----------------------------------------------------------

// dekCache keeps unwrapped data keys, least recently used evicted first, each
// for at most ttl. Evicted keys are zeroed; callers always get copies.
type dekCache struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	now   func() time.Time
	order *list.List
	byID  map[[KeyIDSize]byte]*list.Element
}

type dekEntry struct {
	id      [KeyIDSize]byte
	dek     []byte
	expires time.Time
}

func newDEKCache(max int, ttl time.Duration, now func() time.Time) *dekCache {
	return &dekCache{max: max, ttl: ttl, now: now, order: list.New(), byID: map[[KeyIDSize]byte]*list.Element{}}
}

func (c *dekCache) get(id [KeyIDSize]byte) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.byID[id]
	if !ok {
		return nil, false
	}
	ent := el.Value.(*dekEntry)
	if !c.now().Before(ent.expires) {
		c.removeLocked(el)
		return nil, false
	}
	c.order.MoveToFront(el)
	return append([]byte(nil), ent.dek...), true
}

func (c *dekCache) put(id [KeyIDSize]byte, dek []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byID[id]; ok {
		c.removeLocked(el)
	}
	ent := &dekEntry{id: id, dek: append([]byte(nil), dek...), expires: c.now().Add(c.ttl)}
	c.byID[id] = c.order.PushFront(ent)
	for c.order.Len() > c.max {
		c.removeLocked(c.order.Back())
	}
}

func (c *dekCache) removeLocked(el *list.Element) {
	ent := el.Value.(*dekEntry)
	clear(ent.dek)
	delete(c.byID, ent.id)
	c.order.Remove(el)
}

func (c *dekCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.order.Len() > 0 {
		c.removeLocked(c.order.Back())
	}
}

func (c *dekCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// ---- Stats -------------------------------------------------------------------

type counters struct {
	blocksWritten, holes, blocksRead atomic.Uint64
	rangeFallbacks, authFailures     atomic.Uint64
	keyUnwraps, blocksAhead          atomic.Uint64
}

// Stats counts Layer 2 events since the engine was created.
type Stats struct {
	BlocksWritten uint64 // blocks encrypted and stored
	Holes         uint64 // all-zero blocks recorded as holes instead
	BlocksRead    uint64 // block reads from Layer 1 (range or whole)
	// RangeFallbacks counts range reads that failed authentication and were
	// retried as verified whole-block reads (ADR-0007).
	RangeFallbacks uint64
	// AuthFailures counts reads that failed even after the fallback.
	AuthFailures uint64
	// KeyUnwraps counts calls to a KEK to unwrap a data key (cache misses).
	KeyUnwraps uint64
	// BlocksAhead counts blocks asked to be fetched ahead for files read
	// in order (ADR-0023); the store may skip some.
	BlocksAhead uint64
}

// Stats returns a snapshot of the counters.
func (e *Engine) Stats() Stats {
	return Stats{
		BlocksWritten:  e.stats.blocksWritten.Load(),
		Holes:          e.stats.holes.Load(),
		BlocksRead:     e.stats.blocksRead.Load(),
		RangeFallbacks: e.stats.rangeFallbacks.Load(),
		AuthFailures:   e.stats.authFailures.Load(),
		KeyUnwraps:     e.stats.keyUnwraps.Load(),
		BlocksAhead:    e.stats.blocksAhead.Load(),
	}
}
