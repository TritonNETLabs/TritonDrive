package crypto

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

var ctx = context.Background()

// Small geometry for most tests: 64-byte frames (48 bytes of plaintext), four
// frames a block -- 192 plaintext bytes per block -- so a few hundred bytes
// exercise many frames and blocks.
const (
	tFrame  = 64
	tPlain  = tFrame - TagOverhead // 48
	tFrames = 4
	tBlock  = tPlain * tFrames // 192
)

// memStore is Layer 1 for unit tests: a map with fault hooks. A Get with
// length -1 is the "whole block" read that real Layer 1 verifies; the hooks
// can corrupt range reads only (what an unverified Layer 1 range read could
// return) or whole reads too (corruption Layer 1 could not heal).
type memStore struct {
	mu             sync.Mutex
	data           map[blockstore.BlockID][]byte
	puts, deletes  int
	rangeGets      int
	wholeGets      int
	bytesRequested int64
	firstReads     int // requests marked as a reader's first (ADR-0034)
	profiles       []string

	failPutsAfter int // fail every Put once this many have succeeded; -1 = never
	putErr        error
	getErr        error
	deleteErr     error
	rangeTamper   func(id blockstore.BlockID, b []byte) []byte
	wholeTamper   func(id blockstore.BlockID, b []byte) []byte
}

func newMemStore() *memStore {
	return &memStore{data: map[blockstore.BlockID][]byte{}, failPutsAfter: -1}
}

func (s *memStore) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := blockstore.Verify(id, data); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPutsAfter >= 0 && s.puts >= s.failPutsAfter {
		return fmt.Errorf("memstore put: %w", s.putErr)
	}
	s.puts++
	name, _ := blockstore.ProfileFrom(ctx)
	s.profiles = append(s.profiles, name)
	s.data[id] = bytes.Clone(data)
	return nil
}

func (s *memStore) Get(ctx context.Context, id blockstore.BlockID, off, n int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	getErr, rt, wt := s.getErr, s.rangeTamper, s.wholeTamper
	if blockstore.IsFirstRead(ctx) {
		s.firstReads++
	}
	d, ok := s.data[id]
	whole := n == -1
	if whole {
		s.wholeGets++
	} else {
		s.rangeGets++
		s.bytesRequested += n
	}
	s.mu.Unlock()
	if getErr != nil {
		return nil, fmt.Errorf("memstore get: %w", getErr)
	}
	if !ok {
		return nil, fmt.Errorf("memstore get %s: %w", id, blockstore.ErrNotFound)
	}
	out, err := blockstore.Slice(d, off, n)
	if err != nil {
		return nil, err
	}
	if whole && wt != nil {
		out = wt(id, out)
	}
	if !whole && rt != nil {
		out = rt(id, out)
	}
	return out, nil
}

func (s *memStore) Delete(ctx context.Context, id blockstore.BlockID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deletes++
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

func (s *memStore) has(id blockstore.BlockID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.data[id]
	return ok
}

func (s *memStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data)
}

func (s *memStore) set(fn func(*memStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *memStore) resetCounts() {
	s.set(func(s *memStore) { s.puts, s.deletes, s.rangeGets, s.wholeGets, s.bytesRequested = 0, 0, 0, 0, 0 })
}

var _ blockstore.BlockStore = (*memStore)(nil)

// fixture is an Engine over a memStore with a mock KMS.
type fixture struct {
	t     testing.TB
	e     *Engine
	store *memStore
	kms   *keys.Mock
	ring  *keys.Ring
}

type fixOpt func(*Options)

func newFixture(t testing.TB, opts ...fixOpt) *fixture {
	t.Helper()
	f := &fixture{t: t, store: newMemStore(), kms: keys.NewMock("kek-1")}
	var err error
	if f.ring, err = keys.NewRing(f.kms); err != nil {
		t.Fatal(err)
	}
	o := Options{Store: f.store, Keys: f.ring, FrameSize: tFrame, BlockFrames: tFrames}
	for _, fn := range opts {
		fn(&o)
	}
	if f.e, err = New(o); err != nil {
		t.Fatal(err)
	}
	return f
}

// payload returns n reproducible bytes with no all-zero blocks.
func payload(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 17))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.IntN(255) + 1)
	}
	return b
}

func (f *fixture) write(data []byte) FileMeta {
	f.t.Helper()
	m, _, err := f.e.Write(ctx, data)
	if err != nil {
		f.t.Fatalf("Write(%d bytes): %v", len(data), err)
	}
	return m
}

func (f *fixture) readAll(m FileMeta) []byte {
	f.t.Helper()
	got, err := f.e.Read(ctx, m, 0, -1)
	if err != nil {
		f.t.Fatalf("Read: %v", err)
	}
	return got
}

func (f *fixture) mustEqual(m FileMeta, want []byte) {
	f.t.Helper()
	if got := f.readAll(m); !bytes.Equal(got, want) {
		f.t.Fatalf("file content differs (got %d bytes, want %d)", len(got), len(want))
	}
}

// flip returns a copy of b with one bit flipped at i.
func flip(b []byte, i int) []byte {
	c := bytes.Clone(b)
	c[i] ^= 0x01
	return c
}
