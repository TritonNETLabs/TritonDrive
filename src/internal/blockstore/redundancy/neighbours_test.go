package redundancy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Reading a pack's neighbours (ADR-0023).

func neighbourIDs(bs []blockstore.Block) map[blockstore.BlockID][]byte {
	out := map[blockstore.BlockID][]byte{}
	for _, b := range bs {
		out[b.ID] = b.Data
	}
	return out
}

func (f *fixture) getWithNeighbours(b blockstore.Block) []blockstore.Block {
	f.t.Helper()
	data, nb, err := f.store.GetWithNeighbours(ctx, b.ID)
	if err != nil || !bytes.Equal(data, b.Data) {
		f.t.Fatalf("GetWithNeighbours(%s) = %d bytes, %v; want %d", b.ID, len(data), err, len(b.Data))
	}
	return nb
}

func TestSecondMissReadsThePackWhole(t *testing.T) {
	ms := mems(3)
	clock := &testClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, ms, []Profile{rs21}, withClock(clock))
	blocks := smallBlocks(600, 20)
	if err := f.store.PutPacked(ctx, blocks); err != nil {
		t.Fatal(err)
	}

	// The first piece read alone: no neighbours, and no more than it.
	f.resetStats()
	if nb := f.getWithNeighbours(blocks[0]); len(nb) != 0 {
		t.Fatalf("first miss handed up %d neighbours", len(nb))
	}
	firstBytes := f.totalBytesRead()
	if firstBytes > int64(len(blocks[0].Data))+1024 {
		t.Fatalf("first miss read %d bytes for a %d-byte piece", firstBytes, len(blocks[0].Data))
	}

	// The second within the window: the whole pack, the other pieces with it.
	clock.advance(29 * time.Second)
	nb := f.getWithNeighbours(blocks[5])
	got := neighbourIDs(nb)
	if len(got) != len(blocks)-1 {
		t.Fatalf("second miss handed up %d neighbours, want %d", len(got), len(blocks)-1)
	}
	for i, b := range blocks {
		d, ok := got[b.ID]
		if i == 5 {
			if ok {
				t.Fatal("the piece read was handed up as its own neighbour")
			}
			continue
		}
		if !ok || !bytes.Equal(d, b.Data) {
			t.Fatalf("neighbour %d missing or wrong", i)
		}
	}
	if st := f.store.Stats(); st.PacksReadWhole != 1 {
		t.Fatalf("PacksReadWhole = %d, want 1", st.PacksReadWhole)
	}

	// The window starts again: the next miss is read alone.
	if nb := f.getWithNeighbours(blocks[6]); len(nb) != 0 {
		t.Fatalf("third miss handed up %d neighbours", len(nb))
	}
}

func TestMissesFarApartReadPiecesAlone(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, mems(3), []Profile{rs21}, withClock(clock))
	blocks := smallBlocks(700, 10)
	f.store.PutPacked(ctx, blocks)
	for _, b := range blocks[:4] {
		if nb := f.getWithNeighbours(b); len(nb) != 0 {
			t.Fatalf("a miss %v after the last handed up %d neighbours", 31*time.Second, len(nb))
		}
		clock.advance(31 * time.Second)
	}
	if st := f.store.Stats(); st.PacksReadWhole != 0 {
		t.Fatalf("PacksReadWhole = %d, want 0", st.PacksReadWhole)
	}
}

func TestNegativeWindowNeverReadsPacksWhole(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21}, func(o *Options) { o.NeighbourWindow = -1 })
	blocks := smallBlocks(800, 10)
	f.store.PutPacked(ctx, blocks)
	for _, b := range blocks {
		if nb := f.getWithNeighbours(b); len(nb) != 0 {
			t.Fatalf("handed up %d neighbours with the window off", len(nb))
		}
	}
}

func TestPlainBlocksHaveNoNeighbours(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, data := f.put(900, 3000)
	for range 2 {
		got, nb, err := f.store.GetWithNeighbours(ctx, id)
		if err != nil || !bytes.Equal(got, data) || len(nb) != 0 {
			t.Fatalf("= %d bytes, %d neighbours, %v", len(got), len(nb), err)
		}
	}
	if _, _, err := f.store.GetWithNeighbours(ctx, blockstore.BlockID{1}); err == nil {
		t.Fatal("read a block never stored")
	}
}

func TestDeletedPiecesAreNotNeighbours(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	blocks := smallBlocks(1000, 6)
	f.store.PutPacked(ctx, blocks)
	if err := f.store.Delete(ctx, blocks[3].ID); err != nil {
		t.Fatal(err)
	}
	f.getWithNeighbours(blocks[0])
	got := neighbourIDs(f.getWithNeighbours(blocks[1]))
	if len(got) != 4 {
		t.Fatalf("%d neighbours, want the 4 other live pieces", len(got))
	}
	if _, ok := got[blocks[3].ID]; ok {
		t.Fatal("a deleted piece was handed up")
	}
}

func TestDamagedPackIsRebuiltForNeighbours(t *testing.T) {
	ms := mems(3)
	f := newFixture(t, ms, []Profile{rs21})
	blocks := smallBlocks(1100, 12)
	f.store.PutPacked(ctx, blocks)
	_, pc, _ := f.pl.Locate(ctx, blocks[0].ID)
	f.holder(pc.Pack, 1).Corrupt(f.placement(pc.Pack).Shards[1].ObjectID)

	f.getWithNeighbours(blocks[0])
	got := neighbourIDs(f.getWithNeighbours(blocks[1]))
	for _, b := range blocks[2:] {
		if !bytes.Equal(got[b.ID], b.Data) {
			t.Fatal("a neighbour from a damaged pack is wrong")
		}
	}
	if st := f.store.Stats(); st.CorruptShards == 0 {
		t.Fatal("the damage was not noticed")
	}

	// Beyond what redundancy can rebuild, both kinds of read fail, and
	// nothing is handed up.
	ms[0].SetOffline(true)
	ms[2].SetOffline(true)
	for _, b := range blocks[2:4] { // a first miss, then a second
		if data, nb, err := f.store.GetWithNeighbours(ctx, b.ID); err == nil || data != nil || nb != nil {
			t.Fatalf("= %d bytes, %d neighbours, %v; want an error", len(data), len(nb), err)
		}
	}
}

func TestRecentPacksAreBounded(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	s := newFixture(t, mems(3), []Profile{rs21}, withClock(clock)).store
	pack := func(i, tag int) blockstore.BlockID { return blockstore.BlockID{byte(i), byte(i >> 8), byte(tag)} }
	for i := range maxRecentPacks {
		s.turn(pack(i, 1))
	}
	// Full: packs seen longer ago than the window go first.
	clock.advance(31 * time.Second)
	s.turn(pack(0, 2))
	if n := len(s.recent.packs); n != 1 {
		t.Fatalf("%d packs remembered, want only the new one", n)
	}
	// Full of recent ones: room is made anyhow, but never by forgetting a
	// pack being read whole.
	for i := 1; i < maxRecentPacks; i++ {
		s.turn(pack(i, 2))
	}
	if turn, _ := s.turn(pack(0, 2)); turn != readWhole {
		t.Fatalf("a second miss got turn %d, want a whole read", turn)
	}
	s.turn(pack(0, 3))
	if n := len(s.recent.packs); n != maxRecentPacks {
		t.Fatalf("%d packs remembered, want %d", n, maxRecentPacks)
	}
	if _, ok := s.recent.packs[pack(0, 3)]; !ok {
		t.Fatal("the newest pack was not remembered")
	}
	if st := s.recent.packs[pack(0, 2)]; st == nil || st.flight == nil {
		t.Fatal("a pack being read whole was forgotten")
	}
}

// Parallel misses on one pack share one whole read of it: a client fetching
// many small files at once must not fetch their pack once per file.
func TestParallelMissesShareOneWholeRead(t *testing.T) {
	ms := mems(3)
	f := newFixture(t, ms, []Profile{rs21})
	blocks := smallBlocks(1200, 40)
	if err := f.store.PutPacked(ctx, blocks); err != nil {
		t.Fatal(err)
	}
	var packBytes int64
	for _, b := range blocks {
		packBytes += int64(len(b.Data))
	}
	f.getWithNeighbours(blocks[0]) // the first miss, read alone
	for _, m := range ms {
		m.SetLatency(50 * time.Millisecond)
	}
	f.resetStats()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for _, b := range blocks[1:17] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, _, err := f.store.GetWithNeighbours(ctx, b.ID)
			if err == nil && !bytes.Equal(data, b.Data) {
				err = fmt.Errorf("%s: wrong content", b.ID)
			}
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	st := f.store.Stats()
	if st.PacksReadWhole != 1 {
		t.Fatalf("PacksReadWhole = %d, want 1", st.PacksReadWhole)
	}
	if st.PackReadsShared == 0 {
		t.Fatal("no miss took its piece from the shared read")
	}
	// One pack's worth, with parity and some slack -- not one per miss.
	if got := f.totalBytesRead(); got > 2*packBytes {
		t.Fatalf("read %d bytes for a pack of %d", got, packBytes)
	}

	// Within the window after the whole read, a miss is a piece the cache
	// let go: it is read alone, not the pack again.
	for _, m := range ms {
		m.SetLatency(0)
	}
	if nb := f.getWithNeighbours(blocks[30]); len(nb) != 0 {
		t.Fatalf("a miss just after a whole read handed up %d neighbours", len(nb))
	}
	if st := f.store.Stats(); st.PacksReadWhole != 1 {
		t.Fatalf("PacksReadWhole = %d after a later miss, want 1", st.PacksReadWhole)
	}
}

// A miss waiting on a shared read gives up when its context ends.
func TestWaitingOnASharedReadHonoursItsContext(t *testing.T) {
	ms := mems(3)
	f := newFixture(t, ms, []Profile{rs21})
	blocks := smallBlocks(1300, 8)
	f.store.PutPacked(ctx, blocks)
	f.getWithNeighbours(blocks[0])
	_, pc, _ := f.pl.Locate(ctx, blocks[0].ID)
	turn, rd := f.store.turn(pc.Pack) // a whole read that never finishes
	if turn != readWhole {
		t.Fatalf("turn %d, want a whole read", turn)
	}
	c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, _, err := f.store.GetWithNeighbours(c, blocks[1].ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("= %v, want the deadline", err)
	}
	// A failed shared read sends its waiters to read their pieces alone.
	go f.store.finish(pc.Pack, rd, nil, errors.New("lost"))
	if data, _, err := f.store.GetWithNeighbours(ctx, blocks[2].ID); err != nil || !bytes.Equal(data, blocks[2].Data) {
		t.Fatalf("after a failed shared read: %d bytes, %v", len(data), err)
	}
}
