package redundancy

import (
	"bytes"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

func TestRecoverRebuildsEveryPlacementFromProviders(t *testing.T) {
	ms := mems(4)
	f := newFixture(t, ms, []Profile{rs21, replica3}, withDefault("standard"))
	blocks := f.putMany(25, 4000, 1)
	for i := 0; i < 5; i++ {
		id, data := blockstoretest.NewBlock(uint64(900+i), 2500)
		if err := f.store.Put(blockstore.WithProfile(ctx, "mirror"), id, data); err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, written{id, data})
	}
	// Another pool on the same accounts must be ignored.
	ms[0].Put(ctx, shardObject("otherpool", shardName{Block: blockstore.Sum([]byte("x")),
		Scheme: SchemeReedSolomon, K: 2, M: 1, Size: 10, Index: 0}), []byte("theirs"))

	// The NAS hardware is gone: a new store with an empty placement database.
	g := newFixture(t, ms, []Profile{rs21, replica3}, withDefault("standard"))
	rep, err := g.store.RecoverPlacements(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Blocks != 30 || rep.Rebuilt != 30 || rep.DamagedShards != 0 || len(rep.Unrecoverable) != 0 {
		t.Fatalf("recover = %+v", rep)
	}
	for i, b := range blocks {
		if !bytes.Equal(mustGet(t, g.store, b.id), b.data) {
			t.Fatalf("block %d wrong after recovery", i)
		}
		want := f.placement(b.id)
		got := g.placement(b.id)
		if got.Profile != want.Profile || got.Scheme != want.Scheme || got.ShardSize != want.ShardSize {
			t.Fatalf("block %d: recovered %+v, was %+v", i, got, want)
		}
		for j := range want.Shards {
			if got.Shards[j] != want.Shards[j] {
				t.Fatalf("block %d shard %d: recovered %+v, was %+v", i, j, got.Shards[j], want.Shards[j])
			}
		}
	}
	if st, _ := g.store.Status(ctx); st.Blocks != 30 || st.DegradedBlocks != 0 {
		t.Fatalf("status after recovery = %+v", st)
	}

	// Running it again changes nothing.
	again, _ := g.store.RecoverPlacements(ctx)
	if again.Known != 30 || again.Rebuilt != 0 {
		t.Fatalf("second recover = %+v", again)
	}
}

func TestRecoverFindsDamagedShardsExactly(t *testing.T) {
	ms := mems(3)
	f := newFixture(t, ms, []Profile{rs21})
	blocks := f.putMany(4, 6000, 1)
	// Block 0: a data shard silently corrupted -- recovery has no checksums,
	// so it must search for the combination that rebuilds the block.
	f.holder(blocks[0].id, 0).Corrupt(f.placement(blocks[0].id).Shards[0].ObjectID)
	// Block 1: a shard lost.
	f.holder(blocks[1].id, 2).Remove(f.placement(blocks[1].id).Shards[2].ObjectID)

	g := newFixture(t, ms, []Profile{rs21})
	rep, err := g.store.RecoverPlacements(ctx)
	if err != nil || rep.Rebuilt != 4 || rep.DamagedShards != 2 {
		t.Fatalf("recover = %+v, %v", rep, err)
	}
	if p := g.placement(blocks[0].id); !p.Shards[0].Missing || p.Shards[1].Missing {
		t.Fatalf("corrupt shard not identified: %+v", p.Shards)
	}
	if p := g.placement(blocks[1].id); !p.Shards[2].Missing {
		t.Fatalf("lost shard not recorded: %+v", p.Shards)
	}
	if err := g.store.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if rep, _ := g.store.Scrub(ctx, deep); rep.Healthy != 4 {
		t.Fatalf("after repair: %+v", rep)
	}
	for _, b := range blocks {
		if !bytes.Equal(mustGet(t, g.store, b.id), b.data) {
			t.Fatal("wrong bytes")
		}
	}
}

func TestRecoverPicksUpOnlyBlocksMissingFromTheDatabase(t *testing.T) {
	ms := mems(3)
	pl := sqlitePlacements(t)
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl))
	old := f.putMany(5, 1000, 1)

	// Snapshot the database, then keep writing: the snapshot misses these.
	snap := t.TempDir() + "/snap.db"
	if err := pl.SnapshotTo(ctx, snap); err != nil {
		t.Fatal(err)
	}
	newer := f.putMany(3, 1000, 100)

	restored, err := OpenSQLitePlacements(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	g := newFixture(t, ms, []Profile{rs21}, withPlacements(restored))
	rep, err := g.store.RecoverPlacements(ctx)
	if err != nil || rep.Known != 5 || rep.Rebuilt != 3 {
		t.Fatalf("recover after snapshot restore = %+v, %v", rep, err)
	}
	for _, b := range append(old, newer...) {
		if !bytes.Equal(mustGet(t, g.store, b.id), b.data) {
			t.Fatal("wrong bytes")
		}
	}
}

func TestRecoverPrefersCompleteNewestGeneration(t *testing.T) {
	ms := mems(4)
	f := newFixture(t, ms, []Profile{rs21, replica3}, withDefault("standard"))
	id, data := f.put(1, 3000)
	// Keep copies of generation 0, migrate to generation 1, then put the old
	// shards back as if their deletion had failed.
	old := f.placement(id)
	saved := map[backend.ObjectID][]byte{}
	for _, l := range old.Shards {
		saved[l.ObjectID], _ = f.byName[l.BackendName].Data(l.ObjectID)
	}
	if err := f.store.Migrate(ctx, id, "mirror"); err != nil {
		t.Fatal(err)
	}
	for _, l := range old.Shards {
		f.byName[l.BackendName].Put(ctx, l.ObjectID, saved[l.ObjectID])
	}

	g := newFixture(t, ms, []Profile{rs21, replica3}, withDefault("standard"))
	if rep, err := g.store.RecoverPlacements(ctx); err != nil || rep.Rebuilt != 1 {
		t.Fatalf("recover = %+v, %v", rep, err)
	}
	if p := g.placement(id); p.Generation != 1 || p.Profile != "mirror" {
		t.Fatalf("recovered generation %d profile %s, want 1 mirror", p.Generation, p.Profile)
	}
	if !bytes.Equal(mustGet(t, g.store, id), data) {
		t.Fatal("wrong bytes")
	}
	// The stale generation is garbage now.
	if rep, _ := g.store.Sweep(ctx, 0); rep.Deleted != 3 {
		t.Fatalf("sweep deleted %d stale shards, want 3", rep.Deleted)
	}
}

func TestRecoverReportsUnrecoverableBlocks(t *testing.T) {
	ms := mems(3)
	f := newFixture(t, ms, []Profile{rs21})
	gone, _ := f.put(1, 3000)
	kept, keptData := f.put(2, 3000)
	f.holder(gone, 0).Remove(f.placement(gone).Shards[0].ObjectID)
	f.holder(gone, 1).Remove(f.placement(gone).Shards[1].ObjectID)

	g := newFixture(t, ms, []Profile{rs21})
	rep, err := g.store.RecoverPlacements(ctx)
	if err != nil || rep.Rebuilt != 1 || len(rep.Unrecoverable) != 1 || rep.Unrecoverable[0] != gone {
		t.Fatalf("recover = %+v, %v", rep, err)
	}
	if !bytes.Equal(mustGet(t, g.store, kept), keptData) {
		t.Fatal("wrong bytes")
	}
}

func TestRecoverNamesUnknownEncodings(t *testing.T) {
	ms := mems(4)
	f := newFixture(t, ms, []Profile{rs21, replica3}, withDefault("standard"))
	id, _ := f.put(1, 3000)
	// Reconfigured with only a mirror profile: the rs 2+1 block keeps a
	// descriptive name and remains readable.
	g := newFixture(t, ms, []Profile{replica3})
	g.store.RecoverPlacements(ctx)
	if p := g.placement(id); p.Profile != "recovered-rs-2-1" {
		t.Fatalf("profile = %q", p.Profile)
	}
}
