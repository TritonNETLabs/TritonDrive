// Package vfstest provides an in-memory filesystem for the tests of the
// packages above Layer 3a: the protocol adapters, the server and the HTTP
// API. Layer 1 is a map; Layer 2 uses a small geometry so tests cover many
// blocks with little data.
package vfstest

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// BlockSize is the plaintext bytes per block of filesystems made by New.
const BlockSize = (64 - crypto.TagOverhead) * 4

// MemStore is an in-memory Layer 1.
type MemStore struct {
	mu   sync.Mutex
	data map[blockstore.BlockID][]byte
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore { return &MemStore{data: map[blockstore.BlockID][]byte{}} }

// Put implements blockstore.BlockStore.
func (s *MemStore) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	if err := blockstore.Verify(id, data); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[id] = bytes.Clone(data)
	return nil
}

// Get implements blockstore.BlockStore.
func (s *MemStore) Get(ctx context.Context, id blockstore.BlockID, off, n int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.data[id]
	if !ok {
		return nil, fmt.Errorf("block %s: %w", id, blockstore.ErrNotFound)
	}
	if n == -1 {
		n = int64(len(d)) - off
	}
	if off < 0 || n < 0 || off+n > int64(len(d)) {
		return nil, blockstore.ErrInvalidRange
	}
	return bytes.Clone(d[off : off+n]), nil
}

// Delete implements blockstore.BlockStore.
func (s *MemStore) Delete(ctx context.Context, id blockstore.BlockID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, id)
	return nil
}

// Stat implements blockstore.BlockStore.
func (s *MemStore) Stat(ctx context.Context, id blockstore.BlockID) (blockstore.Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.data[id]
	if !ok {
		return blockstore.Info{}, blockstore.ErrNotFound
	}
	return blockstore.Info{ID: id, Size: int64(len(d))}, nil
}

// Len reports how many blocks are stored.
func (s *MemStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data)
}

// Keys returns a key ring with one fixed local KEK.
func Keys(t testing.TB) *keys.Ring {
	t.Helper()
	k, err := keys.NewLocal("test", bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ring, err := keys.NewRing(k)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

// New returns a filesystem in a temporary directory over a MemStore, closed
// when the test ends. Volumes may use the profiles "standard" and "mirror".
// tweak changes the options it opens with.
func New(t testing.TB, tweak ...func(*vfs.Options)) (*vfs.FS, *MemStore) {
	t.Helper()
	store := NewMemStore()
	opts := vfs.Options{
		MetaPath: filepath.Join(t.TempDir(), "metadata.db"),
		Blocks:   store,
		Keys:     Keys(t),
		Crypto:   crypto.Options{FrameSize: 64, BlockFrames: 4},
		Profiles: []string{"standard", "mirror"},
	}
	for _, fn := range tweak {
		fn(&opts)
	}
	f, err := vfs.Open(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, store
}

// Volume creates a volume on f and returns it.
func Volume(t testing.TB, f *vfs.FS, name string) *vfs.Volume {
	t.Helper()
	ctx := context.Background()
	if _, err := f.CreateVolume(ctx, name, "standard", 0); err != nil {
		t.Fatal(err)
	}
	v, err := f.Volume(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
