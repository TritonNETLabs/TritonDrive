package redundancy

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// A pack lost but for one data shard (ADR-0040): the pieces in that shard
// still read, and a repair rescues them into a new pack.

// halfLostPack stores blocks as one rs 2+1 pack and deletes its second data
// shard and its parity. It returns the pack and the blocks whose bytes lie
// wholly in the first data shard, which is left, and the rest.
func halfLostPack(t *testing.T, f *fixture, blocks []blockstore.Block) (pack blockstore.BlockID, intact, lost []blockstore.Block) {
	t.Helper()
	if err := f.store.PutPacked(ctx, blocks); err != nil {
		t.Fatal(err)
	}
	_, pc, err := f.pl.Locate(ctx, blocks[0].ID)
	if err != nil || pc == nil {
		t.Fatalf("Locate: %v, %v; want a piece", pc, err)
	}
	pack = pc.Pack
	p := f.placement(pack)
	for _, i := range []int{1, 2} {
		f.holder(pack, i).Remove(p.Shards[i].ObjectID)
	}
	for _, b := range blocks {
		_, pc, _ := f.pl.Locate(ctx, b.ID)
		if pc.Offset+pc.Size <= p.ShardSize {
			intact = append(intact, b)
		} else {
			lost = append(lost, b)
		}
	}
	if len(intact) < 3 || len(lost) < 3 {
		t.Fatalf("%d pieces in the shard left and %d not; want several of each", len(intact), len(lost))
	}
	return pack, intact, lost
}

func TestLostPackPiecesReadAfterAFailedWholeRead(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, mems(3), []Profile{rs21}, withClock(clock))
	_, intact, lost := halfLostPack(t, f, smallBlocks(700, 30))

	// The first miss reads its piece alone. The second, within the window,
	// reads the pack whole, which fails: it reads its piece alone instead.
	for _, b := range intact[:3] {
		if nb := f.getWithNeighbours(b); len(nb) != 0 {
			t.Fatalf("a lost pack handed up %d neighbours", len(nb))
		}
		clock.advance(time.Second)
	}
	// Misses in parallel, some sharing a whole read that fails.
	errs := make(chan error, len(intact))
	for _, b := range intact {
		go func(b blockstore.Block) {
			data, _, err := f.store.GetWithNeighbours(ctx, b.ID)
			if err == nil && !bytes.Equal(data, b.Data) {
				err = errors.New("wrong bytes")
			}
			errs <- err
		}(b)
	}
	for range intact {
		if err := <-errs; err != nil {
			t.Fatalf("a piece in the shard left: %v", err)
		}
	}
	for _, b := range lost[:3] {
		if _, _, err := f.store.GetWithNeighbours(ctx, b.ID); !errors.Is(err, blockstore.ErrLost) {
			t.Fatalf("a piece in the shards gone: %v; want lost", err)
		}
	}
}

func TestRepairRescuesTheIntactPiecesOfALostPack(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21}, withPlacements(sqlitePlacements(t)))
	blocks := smallBlocks(800, 30)
	pack, intact, lost := halfLostPack(t, f, blocks)
	// A piece deleted is not rescued.
	if err := f.store.Delete(ctx, intact[0].ID); err != nil {
		t.Fatal(err)
	}
	intact = intact[1:]

	res, err := f.store.Repair(ctx, pack)
	if !errors.Is(err, blockstore.ErrLost) || res.Rescued != len(intact) {
		t.Fatalf("Repair = %+v, %v; want lost, %d rescued", res, err, len(intact))
	}
	if st := f.store.Stats(); st.PiecesRescued != uint64(len(intact)) {
		t.Fatalf("PiecesRescued = %d, want %d", st.PiecesRescued, len(intact))
	}
	listed := func() {
		t.Helper()
		got, err := f.store.LostBlocks(ctx)
		if err != nil || len(got) != len(lost) {
			t.Fatalf("LostBlocks = %d, %v; want the %d pieces in the shards gone", len(got), err, len(lost))
		}
		want := map[blockstore.BlockID]bool{}
		for _, b := range lost {
			want[b.ID] = true
		}
		for _, id := range got {
			if !want[id] {
				t.Fatalf("LostBlocks lists %s, a piece that reads", id)
			}
		}
	}
	listed()

	// The rescued pieces are in a new pack, with all its shards, and read.
	var moved blockstore.BlockID
	for _, b := range intact {
		_, pc, err := f.pl.Locate(ctx, b.ID)
		if err != nil || pc == nil || pc.Pack == pack {
			t.Fatalf("a rescued piece: %v, %v; want it in a new pack", pc, err)
		}
		if moved != (blockstore.BlockID{}) && moved != pc.Pack {
			t.Fatal("the rescued pieces went to more than one pack")
		}
		moved = pc.Pack
		f.mustRead(b)
	}
	if p := f.placement(moved); p.MissingShards() != 0 || len(p.Shards) != 3 {
		t.Fatalf("the new pack: %d shards, %d missing; want 3, none", len(p.Shards), p.MissingShards())
	}
	for _, b := range lost {
		if _, err := f.store.Get(ctx, b.ID, 0, -1); !errors.Is(err, blockstore.ErrLost) {
			t.Fatalf("a piece in the shards gone: %v; want lost", err)
		}
	}

	// A scrub finds the lost pack lost again, with nothing more to rescue,
	// and the new pack healthy.
	rep, err := f.store.Scrub(ctx, deep)
	if err != nil || len(rep.Lost) != 1 || rep.Lost[0] != pack {
		t.Fatalf("deep scrub = %+v, %v; want the old pack alone lost", rep, err)
	}
	if st := f.store.Stats(); st.PiecesRescued != uint64(len(intact)) {
		t.Fatalf("PiecesRescued = %d after a scrub, want still %d", st.PiecesRescued, len(intact))
	}
	listed()

	// The lost pieces deleted, the lost pack is retired, and lists nothing.
	for _, b := range lost {
		if err := f.store.Delete(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := f.store.LostBlocks(ctx); err != nil || len(got) != 0 {
		t.Fatalf("LostBlocks = %v, %v; want none", got, err)
	}
}

func TestLostReplicaPacksAndPlainBlocksRescueNothing(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{replica3})
	blocks := smallBlocks(900, 10)
	if err := f.store.PutPacked(ctx, blocks); err != nil {
		t.Fatal(err)
	}
	_, pc, _ := f.pl.Locate(ctx, blocks[0].ID)
	p := f.placement(pc.Pack)
	for i := range p.Shards {
		f.holder(pc.Pack, i).Remove(p.Shards[i].ObjectID)
	}
	if res, err := f.store.Repair(ctx, pc.Pack); !errors.Is(err, blockstore.ErrLost) || res.Rescued != 0 {
		t.Fatalf("Repair = %+v, %v; want lost, nothing rescued", res, err)
	}

	g := newFixture(t, mems(3), []Profile{rs21})
	id, _ := g.put(1, 3000)
	q := g.placement(id)
	for _, i := range []int{1, 2} {
		g.holder(id, i).Remove(q.Shards[i].ObjectID)
	}
	if res, err := g.store.Repair(ctx, id); !errors.Is(err, blockstore.ErrLost) || res.Rescued != 0 {
		t.Fatalf("Repair = %+v, %v; want lost, nothing rescued", res, err)
	}
}

func TestIntactPiece(t *testing.T) {
	data := []byte("abcdefghij") // 10 bytes in 2 data shards of 5
	p := Placement{Size: 10, DataShards: 2, ShardSize: 5}
	piece := func(off, size int64) Piece {
		return Piece{ID: blockstore.Sum(data[off : off+size]), Offset: off, Size: size}
	}
	both := [][]byte{data[:5], data[5:], nil}
	first := [][]byte{data[:5], nil, []byte("ppppp")}
	for _, c := range []struct {
		name   string
		shards [][]byte
		pc     Piece
		ok     bool
	}{
		{"in the first shard", first, piece(1, 3), true},
		{"the whole first shard", first, piece(0, 5), true},
		{"across both, both there", both, piece(3, 4), true},
		{"across both, the second gone", first, piece(3, 4), false},
		{"in the second, gone", first, piece(6, 2), false},
		{"in the parity's place", [][]byte{nil, nil, data[:5]}, piece(0, 2), false},
		{"wrong id", first, Piece{ID: blockstore.Sum([]byte("x")), Offset: 0, Size: 2}, false},
		{"beyond the pack", both, Piece{Offset: 8, Size: 5}, false},
		{"a short shard", [][]byte{data[:4], nil, nil}, piece(0, 2), false},
	} {
		got, ok := intactPiece(p, c.shards, c.pc)
		if ok != c.ok || ok && !bytes.Equal(got, data[c.pc.Offset:c.pc.Offset+c.pc.Size]) {
			t.Errorf("%s: %q, %v; want %v", c.name, got, ok, c.ok)
		}
	}
}
