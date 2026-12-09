package redundancy

import (
	"bytes"
	"errors"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// TestLostBlocks (ADR-0040): a block too few of whose shards are left is
// recorded lost by the repair that finds so -- a read says lost, Status
// counts it, LostBlocks lists it, a light scrub keeps it so -- and found
// again once its shards come back; a lost block deleted is forgotten.
func TestLostBlocks(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21}, withPlacements(sqlitePlacements(t)))
	id, data := f.put(1, 3000)
	kept, _ := f.put(2, 3000)
	p := f.placement(id)
	// Keep shards 0 and 1, to bring them back later, and lose them.
	saved := make([][]byte, 2)
	for i := range saved {
		var err error
		if saved[i], err = f.holder(id, i).Get(ctx, p.Shards[i].ObjectID, 0, p.ShardSize); err != nil {
			t.Fatal(err)
		}
		f.holder(id, i).Remove(p.Shards[i].ObjectID)
	}

	lost := func(want ...blockstore.BlockID) {
		t.Helper()
		st, err := f.store.Status(ctx)
		if err != nil || st.LostBlocks != int64(len(want)) {
			t.Fatalf("Status.LostBlocks = %d, %v; want %d", st.LostBlocks, err, len(want))
		}
		got, err := f.store.LostBlocks(ctx)
		if err != nil || len(got) != len(want) || len(want) == 1 && got[0] != want[0] {
			t.Fatalf("LostBlocks = %v, %v; want %v", got, err, want)
		}
	}

	if _, err := f.store.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrLost) || !errors.Is(err, blockstore.ErrCorrupt) {
		t.Fatalf("read with two shards gone: %v; want lost, a kind of corrupt", err)
	}
	if _, err := f.store.Repair(ctx, id); !errors.Is(err, blockstore.ErrLost) {
		t.Fatalf("Repair: %v; want lost", err)
	}
	lost(id)
	if _, err := f.store.Scrub(ctx, ScrubOptions{Mode: ScrubLight}); err != nil {
		t.Fatal(err)
	}
	lost(id)
	if !bytes.Equal(mustGet(t, f.store, kept), mustGet(t, f.store, kept)) {
		t.Fatal("the other block")
	}

	// The shards come back -- accounts restored -- and a light scrub, which
	// checks a lost block fully, though every shard is there again, finds the
	// block again.
	for i := range saved {
		if err := f.holder(id, i).Put(ctx, p.Shards[i].ObjectID, saved[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.Scrub(ctx, ScrubOptions{Mode: ScrubLight}); err != nil {
		t.Fatal(err)
	}
	lost()
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("found again, it reads wrong")
	}

	// Lost again, then deleted: forgotten.
	p = f.placement(id)
	f.holder(id, 0).Remove(p.Shards[0].ObjectID)
	f.holder(id, 2).Remove(p.Shards[2].ObjectID)
	if _, err := f.store.Repair(ctx, id); !errors.Is(err, blockstore.ErrLost) {
		t.Fatalf("Repair: %v; want lost", err)
	}
	lost(id)
	if err := f.store.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	lost()
}
