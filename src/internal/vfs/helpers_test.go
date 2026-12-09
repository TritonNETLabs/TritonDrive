package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

var (
	ctx = context.Background()
	// sysCtx acts as the server itself, which restores.
	sysCtx = WithActor(context.Background(), System)
)

// Test geometry: 64-byte frames (48 bytes of plaintext), four frames a block,
// so 192 plaintext bytes per block and a few hundred bytes span many blocks.
const tBlock = (64 - crypto.TagOverhead) * 4

// memStore is Layer 1 for unit tests.
type memStore struct {
	mu        sync.Mutex
	data      map[blockstore.BlockID][]byte
	puts      int
	gets      int
	profiles  map[string]int
	putErr    error // returned by every Put while set
	putsLeft  int   // with putErr: this many Puts succeed first
	deleteErr error
	listErr   error
	onPut     func() // runs at the start of every Put
}

func newMemStore() *memStore {
	return &memStore{data: map[blockstore.BlockID][]byte{}, profiles: map[string]int{}}
}

func (s *memStore) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	if err := blockstore.Verify(id, data); err != nil {
		return err
	}
	if s.onPut != nil {
		s.onPut()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.putErr != nil {
		if s.putsLeft == 0 {
			return s.putErr
		}
		s.putsLeft--
	}
	s.puts++
	p, _ := blockstore.ProfileFrom(ctx)
	s.profiles[p]++
	s.data[id] = bytes.Clone(data)
	return nil
}

func (s *memStore) Get(ctx context.Context, id blockstore.BlockID, off, n int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	d, ok := s.data[id]
	if !ok {
		return nil, fmt.Errorf("get %s: %w", id, blockstore.ErrNotFound)
	}
	if n == -1 {
		n = int64(len(d)) - off
	}
	if off < 0 || n < 0 || off+n > int64(len(d)) {
		return nil, blockstore.ErrInvalidRange
	}
	return bytes.Clone(d[off : off+n]), nil
}

func (s *memStore) Delete(ctx context.Context, id blockstore.BlockID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.data, id)
	return nil
}

func (s *memStore) Stat(ctx context.Context, id blockstore.BlockID) (blockstore.Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.data[id]
	if !ok {
		return blockstore.Info{}, blockstore.ErrNotFound
	}
	return blockstore.Info{ID: id, Size: int64(len(d))}, nil
}

func (s *memStore) ids() []blockstore.BlockID {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []blockstore.BlockID
	for id := range s.data {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b blockstore.BlockID) int { return bytes.Compare(a[:], b[:]) })
	return ids
}

func (s *memStore) has(id blockstore.BlockID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.data[id]
	return ok
}

func (s *memStore) putCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts
}

// takeGets returns the Gets since the last call.
func (s *memStore) takeGets() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.gets
	s.gets = 0
	return n
}

func (s *memStore) failPuts(err error, after int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putErr, s.putsLeft = err, after
}

// list pages through the store's blocks, as stack.ListBlocks does.
func (s *memStore) list(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []blockstore.BlockID
	for _, id := range s.ids() {
		if bytes.Compare(id[:], after[:]) > 0 && len(out) < limit {
			out = append(out, id)
		}
	}
	return out, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	t     *testing.T
	fs    *FS
	store *memStore
	clock *clock
	opts  Options
}

func newFixture(t *testing.T, tweak ...func(*Options)) *fixture {
	t.Helper()
	k, _ := keys.NewLocal("test", bytes.Repeat([]byte{7}, 32))
	ring, _ := keys.NewRing(k)
	x := &fixture{t: t, store: newMemStore(), clock: &clock{t: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)}}
	x.opts = Options{
		MetaPath: filepath.Join(t.TempDir(), "metadata.db"),
		Blocks:   x.store,
		Keys:     ring,
		Crypto:   crypto.Options{FrameSize: 64, BlockFrames: 4},
		Now:      x.clock.now,
	}
	// TD_TEST_WRITELOG=1 runs every test with the write log (ADR-0054).
	if os.Getenv("TD_TEST_WRITELOG") != "" {
		x.opts.WriteLog = &LogOptions{Dir: t.TempDir(), Tick: time.Hour}
	}
	for _, fn := range tweak {
		fn(&x.opts)
	}
	f, err := Open(ctx, x.opts)
	if err != nil {
		t.Fatal(err)
	}
	x.fs = f
	t.Cleanup(func() {
		x.checkInvariants()
		x.fs.Close() // the filesystem open at the end, if a test reopened it
	})
	return x
}

func (x *fixture) volume(name string, quota int64) *Volume {
	x.t.Helper()
	if _, err := x.fs.CreateVolume(ctx, name, "standard", quota); err != nil {
		x.t.Fatal(err)
	}
	v, err := x.fs.Volume(ctx, name)
	if err != nil {
		x.t.Fatal(err)
	}
	return v
}

// checkInvariants verifies block lifetime bookkeeping against reality: every
// block a file references -- live or kept for a snapshot -- is stored and
// counted exactly once per reference, and every stored block is known to
// the namespace.
func (x *fixture) checkInvariants() {
	t := x.t
	t.Helper()
	want := map[blockstore.BlockID]int64{}
	vols, err := x.fs.meta.Volumes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vols {
		files, err := x.fs.meta.VolumeFiles(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		kept, err := x.fs.meta.HistoryFiles(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		var used int64
		for i, n := range append(files, kept...) {
			ids, err := blocksOf(n.Content)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				want[id]++
			}
			if i < len(files) {
				used += n.Size
			}
		}
		if used != v.Used {
			t.Errorf("volume %s: used %d, files add up to %d", v.Name, v.Used, used)
		}
	}
	for id, n := range want {
		if got, _ := x.fs.meta.Refs(ctx, id); got != n {
			t.Errorf("block %s: %d refs, %d references", id, got, n)
		}
		if !x.store.has(id) {
			t.Errorf("block %s referenced but not stored", id)
		}
	}
	for _, id := range x.store.ids() {
		if known, _ := x.fs.meta.Known(ctx, id); !known {
			t.Errorf("block %s stored but unknown to the namespace", id)
		}
	}
}

func (x *fixture) counts() (referenced, pinned, released int64) {
	c, err := x.fs.BlockCounts(ctx)
	if err != nil {
		x.t.Fatal(err)
	}
	return c.Referenced, c.Pinned, c.Released
}

func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = seed + byte(i*7)
	}
	return b
}

var errInjected = errors.New("injected")
