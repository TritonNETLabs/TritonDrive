package crypto

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Blocks stored at once (ADR-0069).

// gatedStore is a memStore whose Puts each wait until want of them are in
// flight, or a while: how many a write stores at once shows in peak.
type gatedStore struct {
	*memStore
	want int

	mu      sync.Mutex
	now     int
	peak    int
	arrived chan struct{} // closed once want are in flight
	opened  bool
}

func newGatedStore(want int) *gatedStore {
	return &gatedStore{memStore: newMemStore(), want: want, arrived: make(chan struct{})}
}

func (g *gatedStore) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	g.mu.Lock()
	g.now++
	g.peak = max(g.peak, g.now)
	if g.now == g.want && !g.opened {
		close(g.arrived)
		g.opened = true
	}
	arrived := g.arrived
	g.mu.Unlock()
	select {
	case <-arrived:
	case <-time.After(200 * time.Millisecond):
	}
	err := g.memStore.Put(ctx, id, data)
	g.mu.Lock()
	g.now--
	g.mu.Unlock()
	return err
}

func (g *gatedStore) peakPuts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peak
}

// TestWriteBlocksStoresAtOnce: a write's blocks are stored together, up to
// ParallelPuts; with 1, one after another.
func TestWriteBlocksStoresAtOnce(t *testing.T) {
	for _, c := range []struct{ parallel, want int }{{0, 8}, {3, 3}, {1, 1}} {
		gs := newGatedStore(c.want)
		f := newFixture(t, func(o *Options) { o.Store, o.ParallelPuts = gs, c.parallel })
		data := payload(21, 10*tBlock)
		up, err := f.e.WriteAt(ctx, f.write(nil), data, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.mustEqual(up.Meta, data)
		if got := gs.peakPuts(); got != c.want {
			t.Errorf("ParallelPuts %d: %d blocks stored at once, want %d", c.parallel, got, c.want)
		}
	}
}

// TestWriteBlocksAsOneAfterAnother: WriteBlocks makes the same file as
// WriteAt one write after another, whatever the order -- blocks in the
// middle, past the end, the old partial last block grown -- and each block
// goes under its write's context; a block no write touches, under the
// call's.
func TestWriteBlocksAsOneAfterAnother(t *testing.T) {
	f := newFixture(t)
	base := payload(22, 2*tBlock+tBlock/2) // its last block partial
	m := f.write(base)
	writes := []BlockWrite{
		{Ctx: blockstore.WithProfile(ctx, "far"), Off: 5 * tBlock, Data: payload(23, tBlock/3)},
		{Ctx: blockstore.WithProfile(ctx, "near"), Off: 0, Data: payload(24, tBlock)},
		{Off: 3*tBlock + 7, Data: payload(25, 20)}, // the call's own context
	}
	one := m
	for _, w := range writes {
		up, err := f.e.WriteAt(ctx, one, w.Data, w.Off)
		if err != nil {
			t.Fatal(err)
		}
		one = up.Meta
	}
	want := f.readAll(one)

	f.store.set(func(s *memStore) { s.profiles = nil })
	up, err := f.e.WriteBlocks(blockstore.WithProfile(ctx, "main"), m, writes)
	if err != nil {
		t.Fatal(err)
	}
	f.mustEqual(up.Meta, want)
	if up.Meta.Size != one.Size || len(up.Meta.Blocks) != len(one.Blocks) {
		t.Fatalf("size %d in %d blocks, want %d in %d", up.Meta.Size, len(up.Meta.Blocks), one.Size, len(one.Blocks))
	}
	// Stored: block 0 (near), block 2 grown (main), block 3 (main, the
	// write without a context), block 5 (far); blocks 1 untouched, 4 a hole.
	var profiles []string
	f.store.set(func(s *memStore) { profiles = slices.Clone(s.profiles) })
	slices.Sort(profiles)
	if want := []string{"far", "main", "main", "near"}; !slices.Equal(profiles, want) {
		t.Errorf("blocks stored under %v, want %v", profiles, want)
	}
	if len(up.Added) != 4 || len(up.Removed) != 2 {
		t.Errorf("%d added, %d removed; want 4 and 2 (blocks 0 and 2 replaced)", len(up.Added), len(up.Removed))
	}
	if up.Meta.Blocks[1] != m.Blocks[1] || !up.Meta.Blocks[4].IsHole() {
		t.Error("an untouched block was stored again, or the gap is not a hole")
	}
}

// TestWriteBlocksRefusesOverlaps: two writes may not touch one block.
func TestWriteBlocksRefusesOverlaps(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(26, 3*tBlock))
	_, err := f.e.WriteBlocks(ctx, m, []BlockWrite{{Off: 10, Data: []byte("a")}, {Off: 20, Data: []byte("b")}})
	if !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("two writes in block 0: %v", err)
	}
	if f.store.len() != 3 {
		t.Error("a refused write stored blocks")
	}
	if _, err := f.e.WriteBlocks(ctx, m, []BlockWrite{{Off: -1, Data: []byte("a")}}); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("a negative offset: %v", err)
	}
	up, err := f.e.WriteBlocks(ctx, m, []BlockWrite{{Off: 4, Data: nil}})
	if err != nil || up.Meta.Size != m.Size || len(up.Added) != 0 {
		t.Fatalf("an empty write: %+v, %v", up, err)
	}
}

// TestWriteBlocksFailureReports: when a block fails, the blocks stored are
// reported, for the caller to release.
func TestWriteBlocksFailureReports(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.ParallelPuts = 1 })
	m := f.write(nil)
	f.store.set(func(s *memStore) { s.failPutsAfter, s.puts, s.putErr = 3, 0, blockstore.ErrUnavailable })
	up, err := f.e.WriteAt(ctx, m, payload(27, 8*tBlock), 0)
	if !errors.Is(err, blockstore.ErrUnavailable) || len(up.Added) != 3 || len(up.Meta.Blocks) != 0 {
		t.Fatalf("failed write: %d added, %v", len(up.Added), err)
	}
	for _, id := range up.Added {
		if !f.store.has(id) {
			t.Errorf("block %s reported stored is not", id)
		}
	}
}
