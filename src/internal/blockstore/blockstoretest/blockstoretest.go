// Package blockstoretest is the contract test suite for blockstore.BlockStore.
//
// Every implementation in Layer 1 -- the redundancy layer under each scheme,
// the cache under each write policy, and the assembled stack -- runs this same
// suite, so "implements BlockStore" means the same thing everywhere.
package blockstoretest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// NewBlock returns a pseudo-random block of size bytes and its id, from a
// generator seeded with seed so failures are reproducible.
func NewBlock(seed uint64, size int) (blockstore.BlockID, []byte) {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	return blockstore.Sum(data), data
}

// Factory builds a fresh, empty store for one subtest. It registers any
// cleanup with t.
type Factory func(t *testing.T) blockstore.BlockStore

// Run runs the contract suite against stores built by newStore.
func Run(t *testing.T, newStore Factory) {
	t.Helper()
	ctx := context.Background()

	t.Run("PutGetRoundTrip", func(t *testing.T) {
		s := newStore(t)
		for i, size := range []int{1, 7, 1000, 256*1024 + 3, 1 << 20} {
			id, data := NewBlock(uint64(i+1), size)
			mustPut(t, s, id, data)
			got, err := s.Get(ctx, id, 0, -1)
			if err != nil {
				t.Fatalf("size %d: Get: %v", size, err)
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("size %d: Get returned different bytes", size)
			}
		}
	})

	t.Run("PutIsIdempotent", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(10, 4096)
		mustPut(t, s, id, data)
		mustPut(t, s, id, data)
		mustGetEqual(t, s, id, data)
	})

	t.Run("PutRejectsIDMismatch", func(t *testing.T) {
		s := newStore(t)
		id, _ := NewBlock(11, 100)
		_, other := NewBlock(12, 100)
		if err := s.Put(ctx, id, other); !errors.Is(err, blockstore.ErrIDMismatch) {
			t.Fatalf("Put with wrong id: err = %v, want ErrIDMismatch", err)
		}
		if _, err := s.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("rejected Put left a block behind: Stat err = %v", err)
		}
	})

	t.Run("PutRejectsEmpty", func(t *testing.T) {
		s := newStore(t)
		if err := s.Put(ctx, blockstore.Sum(nil), nil); !errors.Is(err, blockstore.ErrEmptyBlock) {
			t.Fatalf("Put(empty): err = %v, want ErrEmptyBlock", err)
		}
	})

	t.Run("PutRejectsTooLarge", func(t *testing.T) {
		s := newStore(t)
		data := make([]byte, blockstore.MaxBlockSize+1)
		if err := s.Put(ctx, blockstore.Sum(data), data); !errors.Is(err, blockstore.ErrTooLarge) {
			t.Fatalf("Put(too large): err = %v, want ErrTooLarge", err)
		}
	})

	t.Run("PutDoesNotRetainCallerBuffer", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(13, 5000)
		want := bytes.Clone(data)
		mustPut(t, s, id, data)
		for i := range data {
			data[i] ^= 0xff
		}
		mustGetEqual(t, s, id, want)
	})

	t.Run("GetResultIsCallerOwned", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(14, 5000)
		mustPut(t, s, id, data)
		got, err := s.Get(ctx, id, 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		for i := range got {
			got[i] = 0
		}
		mustGetEqual(t, s, id, data)
	})

	t.Run("GetRanges", func(t *testing.T) {
		s := newStore(t)
		const size = 300_001
		id, data := NewBlock(15, size)
		mustPut(t, s, id, data)
		for _, r := range []struct{ off, n int64 }{
			{0, -1}, {0, size}, {0, 0}, {size, 0}, {size, -1},
			{1, 10}, {size - 5, 5}, {size / 2, -1}, {12345, 200_000},
			{size - 1, 1}, {65536, 65536},
		} {
			got, err := s.Get(ctx, id, r.off, r.n)
			if err != nil {
				t.Fatalf("Get(%d, %d): %v", r.off, r.n, err)
			}
			end := int64(size)
			if r.n >= 0 {
				end = r.off + r.n
			}
			if !bytes.Equal(got, data[r.off:end]) {
				t.Fatalf("Get(%d, %d): wrong bytes (len %d, want %d)", r.off, r.n, len(got), end-r.off)
			}
		}
	})

	t.Run("GetRejectsInvalidRanges", func(t *testing.T) {
		s := newStore(t)
		const size = 1000
		id, data := NewBlock(16, size)
		mustPut(t, s, id, data)
		for _, r := range []struct{ off, n int64 }{
			{-1, 1}, {size + 1, 0}, {size + 1, -1}, {0, size + 1}, {size - 1, 2}, {0, -2},
		} {
			if _, err := s.Get(ctx, id, r.off, r.n); !errors.Is(err, blockstore.ErrInvalidRange) {
				t.Fatalf("Get(%d, %d): err = %v, want ErrInvalidRange", r.off, r.n, err)
			}
		}
	})

	t.Run("MissingBlock", func(t *testing.T) {
		s := newStore(t)
		id, _ := NewBlock(17, 100)
		if _, err := s.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Get(missing): err = %v, want ErrNotFound", err)
		}
		if _, err := s.Get(ctx, id, 5, 10); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Get(missing, range): err = %v, want ErrNotFound", err)
		}
		if _, err := s.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Stat(missing): err = %v, want ErrNotFound", err)
		}
	})

	t.Run("Stat", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(18, 12345)
		mustPut(t, s, id, data)
		info, err := s.Stat(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if info.ID != id || info.Size != int64(len(data)) {
			t.Fatalf("Stat = %+v, want id %s size %d", info, id, len(data))
		}
	})

	t.Run("Delete", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(19, 2048)
		keepID, keep := NewBlock(20, 2048)
		mustPut(t, s, id, data)
		mustPut(t, s, keepID, keep)
		if err := s.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, err := s.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Get after Delete: err = %v, want ErrNotFound", err)
		}
		if _, err := s.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Stat after Delete: err = %v, want ErrNotFound", err)
		}
		mustGetEqual(t, s, keepID, keep)
	})

	t.Run("DeleteIsIdempotent", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(21, 64)
		if err := s.Delete(ctx, id); err != nil {
			t.Fatalf("Delete(never stored): %v", err)
		}
		mustPut(t, s, id, data)
		if err := s.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, id); err != nil {
			t.Fatalf("second Delete: %v", err)
		}
	})

	t.Run("PutAfterDelete", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(22, 4096)
		mustPut(t, s, id, data)
		if err := s.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
		mustPut(t, s, id, data)
		mustGetEqual(t, s, id, data)
	})

	t.Run("CancelledContext", func(t *testing.T) {
		s := newStore(t)
		id, data := NewBlock(23, 4096)
		mustPut(t, s, id, data)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		newID, newData := NewBlock(24, 4096)
		if err := s.Put(cctx, newID, newData); !errors.Is(err, context.Canceled) {
			t.Fatalf("Put(cancelled): err = %v, want context.Canceled", err)
		}
		if _, err := s.Get(cctx, id, 0, -1); !errors.Is(err, context.Canceled) {
			t.Fatalf("Get(cancelled): err = %v, want context.Canceled", err)
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		s := newStore(t)
		const workers, perWorker = 8, 12
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					// Half the ids are shared between workers, half private.
					seed := uint64(1000 + w*perWorker + i)
					if i%2 == 0 {
						seed = uint64(5000 + i)
					}
					id, data := NewBlock(seed, 3000+i*97)
					if err := s.Put(ctx, id, data); err != nil {
						errs <- fmt.Errorf("worker %d Put: %w", w, err)
						return
					}
					got, err := s.Get(ctx, id, 0, -1)
					if err != nil {
						errs <- fmt.Errorf("worker %d Get: %w", w, err)
						return
					}
					if !bytes.Equal(got, data) {
						errs <- fmt.Errorf("worker %d: wrong bytes for %s", w, id)
						return
					}
					if _, err := s.Stat(ctx, id); err != nil {
						errs <- fmt.Errorf("worker %d Stat: %w", w, err)
						return
					}
				}
			}(w)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})
}

func mustPut(t *testing.T, s blockstore.BlockStore, id blockstore.BlockID, data []byte) {
	t.Helper()
	if err := s.Put(context.Background(), id, data); err != nil {
		t.Fatalf("Put(%s): %v", id, err)
	}
}

func mustGetEqual(t *testing.T, s blockstore.BlockStore, id blockstore.BlockID, want []byte) {
	t.Helper()
	got, err := s.Get(context.Background(), id, 0, -1)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get(%s): wrong bytes", id)
	}
}
