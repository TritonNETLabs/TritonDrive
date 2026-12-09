package redundancy

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

// Packs of small blocks (ADR-0022) through the redundancy layer.

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func withClock(c *testClock) fixtureOpt { return func(o *Options) { o.Now = c.now } }

// smallBlocks makes n blocks of assorted small sizes.
func smallBlocks(seed uint64, n int) []blockstore.Block {
	out := make([]blockstore.Block, n)
	for i := range out {
		id, data := blockstoretest.NewBlock(seed+uint64(i), 1+(i*997)%5000)
		out[i] = blockstore.Block{ID: id, Data: data}
	}
	return out
}

func objects(ms []*memory.Backend) int {
	n := 0
	for _, m := range ms {
		n += m.Len()
	}
	return n
}

func (f *fixture) mustRead(b blockstore.Block) {
	f.t.Helper()
	got, err := f.store.Get(ctx, b.ID, 0, -1)
	if err != nil || !bytes.Equal(got, b.Data) {
		f.t.Fatalf("Get(%s) = %d bytes, %v; want %d", b.ID, len(got), err, len(b.Data))
	}
}

func TestPutPackedStoresOneObjectPerShard(t *testing.T) {
	for _, prof := range []Profile{rs21, replica3} {
		t.Run(prof.Name, func(t *testing.T) {
			ms := mems(3)
			f := newFixture(t, ms, []Profile{prof})
			blocks := smallBlocks(1, 40)
			if err := f.store.PutPacked(ctx, blocks); err != nil {
				t.Fatal(err)
			}
			// One pack: one object per shard, not one per block per shard.
			if n := objects(ms); n != prof.TotalShards() {
				t.Fatalf("%d objects stored for 40 small blocks; want %d", n, prof.TotalShards())
			}
			for _, b := range blocks {
				f.mustRead(b)
				if info, err := f.store.Stat(ctx, b.ID); err != nil || info.Size != int64(len(b.Data)) {
					t.Fatalf("Stat = %+v, %v", info, err)
				}
			}
			// Ranges of a piece, including its last byte.
			b := blocks[7]
			n := int64(len(b.Data))
			for _, r := range [][2]int64{{0, 1}, {3, 5}, {n - 1, 1}, {n / 2, -1}} {
				got, err := f.store.Get(ctx, b.ID, r[0], r[1])
				end := n
				if r[1] >= 0 {
					end = r[0] + r[1]
				}
				if err != nil || !bytes.Equal(got, b.Data[r[0]:end]) {
					t.Fatalf("range %v: %d bytes, %v", r, len(got), err)
				}
			}
			if _, err := f.store.Get(ctx, b.ID, n, 1); !errors.Is(err, blockstore.ErrInvalidRange) {
				t.Fatalf("a range past the piece's end: %v", err)
			}
			// The layers above see the pieces, never the pack.
			ids, _ := f.store.ListBlocks(ctx, blockstore.BlockID{}, 0)
			if len(ids) != len(blocks) {
				t.Fatalf("ListBlocks lists %d, want %d pieces", len(ids), len(blocks))
			}
			st, _ := f.store.Status(ctx)
			if st.Packs != 1 || st.Pieces != 40 || st.Counters.PacksWritten != 1 || st.Counters.PiecesPacked != 40 {
				t.Fatalf("status = %+v", st)
			}
			// Stored already: nothing more is written, by PutPacked or Put.
			before := objects(ms)
			if err := f.store.PutPacked(ctx, blocks); err != nil {
				t.Fatal(err)
			}
			if err := f.store.Put(ctx, blocks[0].ID, blocks[0].Data); err != nil {
				t.Fatal(err)
			}
			if objects(ms) != before {
				t.Fatal("blocks stored again")
			}
		})
	}
}

func TestPutPackedOneBlockIsStoredPlainly(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	blocks := smallBlocks(100, 3)
	f.store.Put(ctx, blocks[0].ID, blocks[0].Data)
	f.store.PutPacked(ctx, blocks[1:2])
	// Two stored already, one new: stored on its own, no pack.
	if err := f.store.PutPacked(ctx, append(blocks, blocks[2])); err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if p := f.placement(b.ID); p.Pack {
			t.Fatalf("%s stored as a pack", b.ID)
		}
		f.mustRead(b)
	}
	if st, _ := f.store.Status(ctx); st.Packs != 0 {
		t.Fatalf("packs = %d", st.Packs)
	}
	bad := blocks[0]
	bad.Data = []byte("not this")
	if err := f.store.PutPacked(ctx, []blockstore.Block{bad}); !errors.Is(err, blockstore.ErrIDMismatch) {
		t.Fatalf("a block that does not match its id: %v", err)
	}
}

func TestPutPackedUsesTheProfileAndFailsCleanly(t *testing.T) {
	ms := mems(3)
	f := newFixture(t, ms, []Profile{rs21, replica3}, withDefault("standard"))
	blocks := smallBlocks(200, 5)
	if err := f.store.PutPacked(blockstore.WithProfile(ctx, "mirror"), blocks); err != nil {
		t.Fatal(err)
	}
	if _, pc, _ := f.pl.Locate(ctx, blocks[0].ID); pc == nil || f.placement(pc.Pack).Profile != "mirror" {
		t.Fatal("the pack ignored the context's profile")
	}
	// Two providers fail every write: nothing is recorded, nothing left.
	ms[0].FailNext(memory.OpPut, 100, errors.New("down"))
	ms[1].FailNext(memory.OpPut, 100, errors.New("down"))
	more := smallBlocks(300, 5)
	before := objects(ms)
	if err := f.store.PutPacked(ctx, more); !errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatalf("PutPacked with two providers down: %v", err)
	}
	for _, b := range more {
		if _, err := f.store.Get(ctx, b.ID, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("a failed pack's block is readable: %v", err)
		}
	}
	if objects(ms) != before {
		t.Fatalf("a failed pack left %d objects", objects(ms)-before)
	}
}

func TestPiecesSurviveDamageAndRepair(t *testing.T) {
	ms := mems(3)
	f := newFixture(t, ms, []Profile{rs21})
	blocks := smallBlocks(400, 30)
	f.store.PutPacked(ctx, blocks)
	_, pc, _ := f.pl.Locate(ctx, blocks[0].ID)
	pack := pc.Pack
	// A corrupt data shard: a whole-piece read checks the piece against
	// its id, finds it wrong, and rebuilds it from the verified pack.
	f.holder(pack, 0).Corrupt(f.placement(pack).Shards[0].ObjectID)
	for _, b := range blocks {
		f.mustRead(b)
	}
	if st := f.store.Stats(); st.CorruptShards == 0 {
		t.Fatal("corruption not noticed")
	}
	if err := f.store.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	// A provider offline: the pieces are read from the others.
	ms[1].SetOffline(true)
	for _, b := range blocks {
		f.mustRead(b)
	}
	ms[1].SetOffline(false)
	rep, err := f.store.Scrub(ctx, deep)
	if err != nil || rep.Blocks != 1 || len(rep.Lost) != 0 {
		t.Fatalf("deep scrub = %+v, %v; want the pack alone, intact", rep, err)
	}
}

func TestDeletedPiecesRetireTheirPack(t *testing.T) {
	ms := mems(3)
	clock := &testClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, ms, []Profile{rs21}, withClock(clock))
	blocks := smallBlocks(500, 4)
	f.store.PutPacked(ctx, blocks)
	_, pc, _ := f.pl.Locate(ctx, blocks[0].ID)
	if err := f.store.Delete(ctx, pc.Pack); err == nil {
		t.Fatal("deleted a pack directly")
	}
	for i, b := range blocks {
		if err := f.store.Delete(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Get(ctx, b.ID, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("deleted piece readable: %v", err)
		}
		if i < len(blocks)-1 {
			f.mustRead(blocks[len(blocks)-1])
		}
	}
	if err := f.store.Delete(ctx, blocks[0].ID); err != nil {
		t.Fatalf("deleting a deleted piece: %v", err)
	}
	// Retired, the pack waits out its grace.
	if n, err := f.store.PurgeRetired(ctx, time.Hour); err != nil || n != 0 || objects(ms) != 3 {
		t.Fatalf("purge before the grace: %d, %v, %d objects", n, err, objects(ms))
	}
	clock.advance(2 * time.Hour)
	if n, err := f.store.PurgeRetired(ctx, time.Hour); err != nil || n != 1 {
		t.Fatalf("purge after the grace: %d, %v", n, err)
	}
	if objects(ms) != 0 {
		t.Fatalf("%d objects left", objects(ms))
	}
	if st, _ := f.store.Status(ctx); st.Packs != 0 || st.Counters.PacksPurged != 1 {
		t.Fatalf("status = %+v", st)
	}
}

func TestCompactRewritesSparsePacks(t *testing.T) {
	ms := mems(3)
	clock := &testClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, ms, []Profile{rs21, replica3}, withClock(clock), withDefault("standard"))
	a := smallBlocks(600, 20)
	b := smallBlocks(700, 20)
	m := smallBlocks(800, 10)
	f.store.PutPacked(ctx, a)
	f.store.PutPacked(ctx, b)
	f.store.PutPacked(blockstore.WithProfile(ctx, "mirror"), m)
	_, pa, _ := f.pl.Locate(ctx, a[0].ID)
	_, pb, _ := f.pl.Locate(ctx, b[0].ID)
	// Keep 3 of a's and 2 of b's pieces: both packs end far below half full.
	var live []blockstore.Block
	for i, blk := range append(append([]blockstore.Block{}, a...), b...) {
		if i%8 == 0 {
			live = append(live, blk)
			continue
		}
		f.store.Delete(ctx, blk.ID)
	}
	rep, err := f.store.Compact(ctx, CompactOptions{})
	if err != nil || rep.Read != 2 || rep.Written != 1 || rep.Moved != len(live) {
		t.Fatalf("Compact = %+v, %v; want 2 packs read into 1, %d pieces moved", rep, err, len(live))
	}
	for _, blk := range live {
		f.mustRead(blk)
		if _, pc, _ := f.pl.Locate(ctx, blk.ID); pc == nil || pc.Pack == pa.Pack || pc.Pack == pb.Pack {
			t.Fatalf("piece not moved: %+v", pc)
		}
	}
	for _, blk := range m {
		f.mustRead(blk) // the full mirror pack was left alone
	}
	// The old packs wait out the grace, readable, then go.
	if _, err := f.store.Placement(ctx, pa.Pack); err != nil {
		t.Fatalf("old pack gone before the grace: %v", err)
	}
	clock.advance(2 * time.Hour)
	if n, _ := f.store.PurgeRetired(ctx, time.Hour); n != 2 {
		t.Fatalf("purged %d packs, want 2", n)
	}
	for _, blk := range live {
		f.mustRead(blk)
	}
	if rep, _ := f.store.Compact(ctx, CompactOptions{}); rep.Read != 0 {
		t.Fatalf("a second compaction found work: %+v", rep)
	}
	// Small targets split the work into several packs.
	more := smallBlocks(900, 30)
	f.store.PutPacked(ctx, more)
	for i, blk := range more {
		if i%3 != 0 {
			f.store.Delete(ctx, blk.ID)
		}
	}
	rep, err = f.store.Compact(ctx, CompactOptions{Target: 8000})
	if err != nil || rep.Written < 2 {
		t.Fatalf("Compact with a small target = %+v, %v", rep, err)
	}
	for i, blk := range more {
		if i%3 == 0 {
			f.mustRead(blk)
		}
	}
}

// TestCompactWhileDeleting deletes pieces while compactions run: nothing
// deleted comes back, nothing live is lost.
func TestCompactWhileDeleting(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	var all []blockstore.Block
	for i := range 6 {
		blocks := smallBlocks(uint64(1000+100*i), 20)
		f.store.PutPacked(ctx, blocks)
		all = append(all, blocks...)
	}
	deleted := map[blockstore.BlockID]bool{}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i, b := range all {
			if i%3 != 0 {
				if err := f.store.Delete(ctx, b.ID); err != nil {
					t.Errorf("Delete: %v", err)
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 5 {
			if _, err := f.store.Compact(ctx, CompactOptions{Below: 0.9}); err != nil {
				t.Errorf("Compact: %v", err)
			}
		}
	}()
	wg.Wait()
	for i, b := range all {
		if i%3 != 0 {
			deleted[b.ID] = true
		}
	}
	for _, b := range all {
		_, err := f.store.Get(ctx, b.ID, 0, -1)
		if deleted[b.ID] != errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("%s: deleted %v, Get %v", b.ID, deleted[b.ID], err)
		}
		if !deleted[b.ID] {
			f.mustRead(b)
		}
	}
}

func TestDrainMovesPacks(t *testing.T) {
	ms := mems(4)
	f := newFixture(t, ms, []Profile{rs21})
	blocks := smallBlocks(1100, 25)
	f.store.PutPacked(ctx, blocks)
	_, pc, _ := f.pl.Locate(ctx, blocks[0].ID)
	var from string
	for _, l := range f.placement(pc.Pack).Shards {
		from = l.BackendName
	}
	f.store.SetDraining(from, true)
	if _, err := f.store.Drain(ctx, from); err != nil {
		t.Fatal(err)
	}
	if f.byName[from].Len() != 0 {
		t.Fatalf("%s still holds %d objects", from, f.byName[from].Len())
	}
	for _, b := range blocks {
		f.mustRead(b)
	}
}

func TestPackedPiecesListedForReconcile(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	plain := smallBlocks(1200, 1)[0]
	f.store.Put(ctx, plain.ID, plain.Data)
	f.store.PutPacked(ctx, smallBlocks(1300, 9))
	var after blockstore.BlockID
	seen := 0
	for {
		page, err := f.store.ListBlocks(ctx, after, 4)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, id := range page {
			if p, err := f.store.Placement(ctx, id); err == nil && p.Pack {
				t.Fatal(fmt.Sprintf("ListBlocks listed the pack %s", id))
			}
		}
		seen += len(page)
		after = page[len(page)-1]
	}
	if seen != 10 {
		t.Fatalf("ListBlocks listed %d, want 10", seen)
	}
}
