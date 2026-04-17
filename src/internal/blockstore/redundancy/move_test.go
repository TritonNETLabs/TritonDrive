package redundancy

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend/memory"
)

type written struct {
	id   blockstore.BlockID
	data []byte
}

func (f *fixture) putMany(n, size int, seed uint64) []written {
	var out []written
	for i := 0; i < n; i++ {
		id, data := f.put(seed+uint64(i), size)
		out = append(out, written{id, data})
	}
	return out
}

func (f *fixture) verifyAll(blocks []written, prof Profile) {
	f.t.Helper()
	for i, b := range blocks {
		if !bytes.Equal(mustGet(f.t, f.store, b.id), b.data) {
			f.t.Fatalf("block %d: wrong bytes", i)
		}
		f.assertSpread(b.id, prof)
	}
}

// ---- Drain -----------------------------------------------------------------

func TestDrainMovesEverythingOff(t *testing.T) {
	f := newFixture(t, mems(5), []Profile{rs21})
	blocks := f.putMany(30, 2000, 1)
	before := f.mems[0].Len()
	if before == 0 {
		t.Fatal("test setup: b0 holds nothing")
	}

	if err := f.store.SetDraining("b0", true); err != nil {
		t.Fatal(err)
	}
	rep, err := f.store.Drain(ctx, "b0")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Moved != before || rep.Remaining != 0 || len(rep.Failed) != 0 || rep.BytesMoved != int64(before)*1000 {
		t.Fatalf("drain = %+v, b0 held %d shards", rep, before)
	}
	if f.mems[0].Len() != 0 {
		t.Fatalf("b0 still holds %d objects", f.mems[0].Len())
	}
	f.verifyAll(blocks, rs21)
	for _, b := range blocks {
		if p := f.placement(b.id); p.shardOn("b0") >= 0 || p.MissingShards() != 0 {
			t.Fatalf("placement after drain: %+v", p.Shards)
		}
	}
	// New writes avoid a draining backend.
	f.putMany(10, 2000, 100)
	if f.mems[0].Len() != 0 {
		t.Fatal("a draining backend received new shards")
	}
	if st := f.store.Stats(); st.ShardsMoved != uint64(before) {
		t.Fatalf("ShardsMoved = %d", st.ShardsMoved)
	}
}

func TestDrainRebuildsShardsTheBackendLost(t *testing.T) {
	f := newFixture(t, mems(5), []Profile{rs21}, withDraining("b0"))
	// Written before b0 was draining: use a fixture without it first.
	f0 := newFixture(t, f.mems, []Profile{rs21}, withPlacements(f.pl))
	blocks := f0.putMany(20, 2000, 1)
	f.mems[0].Wipe() // the account being retired has already lost its data

	rep, err := f.store.Drain(ctx, "b0")
	if err != nil || rep.Remaining != 0 || len(rep.Failed) != 0 {
		t.Fatalf("drain = %+v, %v", rep, err)
	}
	f.verifyAll(blocks, rs21)
}

func TestDrainWithNowhereToGo(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	blocks := f.putMany(5, 1000, 1)
	f.store.SetDraining("b1", true)
	rep, err := f.store.Drain(ctx, "b1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Failed) != 5 || rep.Remaining != 5 || rep.Moved != 0 {
		t.Fatalf("drain = %+v", rep)
	}
	for _, e := range rep.Failed {
		if !errors.Is(e, blockstore.ErrNoSpace) {
			t.Fatalf("failure %v, want ErrNoSpace", e)
		}
	}
	f.verifyAll(blocks, rs21) // nothing lost or moved
}

func TestDrainPreconditions(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	if _, err := f.store.Drain(ctx, "b0"); err == nil || !strings.Contains(err.Error(), "not draining") {
		t.Fatalf("Drain of an active backend: %v", err)
	}
	if _, err := f.store.Drain(ctx, "nope"); err == nil {
		t.Fatal("Drain of an unknown backend succeeded")
	}
	if err := f.store.SetDraining("nope", true); err == nil {
		t.Fatal("SetDraining of an unknown backend succeeded")
	}
	f.store.SetDraining("b0", true)
	f.store.SetDraining("b0", false)
	if f.store.Draining("b0") {
		t.Fatal("draining not cleared")
	}
}

// ---- Rebalance ---------------------------------------------------------------

func TestRebalanceFillsANewBackend(t *testing.T) {
	ms := mems(4)
	quotas := map[string]int64{"b0": 200_000, "b1": 200_000, "b2": 200_000, "b3": 200_000}
	pl := NewMemoryPlacements()
	// Three backends at first.
	f3 := newFixture(t, ms[:3], []Profile{rs21}, withPlacements(pl), withQuotas(map[string]int64{"b0": 200_000, "b1": 200_000, "b2": 200_000}))
	blocks := f3.putMany(80, 2000, 1) // 1000-byte shards: 80 KB on each

	// Add a fourth, empty one, then rebalance.
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl), withQuotas(quotas))
	rep, err := f.store.Rebalance(ctx, RebalanceOptions{Tolerance: 0.05})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Before["b3"] != 0 || rep.Before["b0"] < 0.39 || rep.Moved == 0 {
		t.Fatalf("rebalance = %+v", rep)
	}
	lo, hi := 1.0, 0.0
	for _, r := range rep.After {
		lo, hi = min(lo, r), max(hi, r)
	}
	if hi-lo > 0.05+0.005 {
		t.Fatalf("fill spread after rebalance %.3f..%.3f (%s)", lo, hi, rep.Stopped)
	}
	f.verifyAll(blocks, rs21)
	if got := f.store.Stats().ShardsMoved; got != uint64(rep.Moved) {
		t.Fatalf("ShardsMoved %d, report %d", got, rep.Moved)
	}
	// Moved shards were deleted from their old homes.
	var objects int
	for _, m := range ms {
		objects += m.Len()
	}
	if objects != 80*3 {
		t.Fatalf("%d objects across backends, want 240", objects)
	}
}

func TestRebalanceRespectsBudgetAndUnknownCapacity(t *testing.T) {
	ms := mems(4)
	pl := NewMemoryPlacements()
	f3 := newFixture(t, ms[:3], []Profile{rs21}, withPlacements(pl))
	f3.putMany(40, 2000, 1)

	// No capacities known: nothing to compare.
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl))
	rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
	if err != nil || rep.Moved != 0 || !strings.Contains(rep.Stopped, "known capacity") {
		t.Fatalf("rebalance without capacities = %+v, %v", rep, err)
	}

	quotas := map[string]int64{"b0": 100_000, "b1": 100_000, "b2": 100_000, "b3": 100_000}
	f = newFixture(t, ms, []Profile{rs21}, withPlacements(pl), withQuotas(quotas))
	rep, err = f.store.Rebalance(ctx, RebalanceOptions{MaxBytes: 5000})
	if err != nil || rep.BytesMoved != 5000 || rep.Moved != 5 || !strings.Contains(rep.Stopped, "budget") {
		t.Fatalf("budgeted rebalance = %+v, %v", rep, err)
	}
}

// ---- Migrate -----------------------------------------------------------------

func TestMigrateBetweenProfiles(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{rs21, replica3}, withDefault("standard"))
	blocks := f.putMany(10, 3000, 1)
	for _, b := range blocks {
		if err := f.store.Migrate(ctx, b.id, "mirror"); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range blocks {
		p := f.placement(b.id)
		if p.Scheme != SchemeReplica || p.Profile != "mirror" || p.Generation != 1 || p.ShardSize != 3000 {
			t.Fatalf("placement after migrate: %+v", p)
		}
	}
	f.verifyAll(blocks, replica3)
	// The old generation is gone: nothing left for the sweeper.
	for _, m := range f.mems {
		for _, obj := range m.Objects() {
			if n, _ := parseShardName(testPool, obj); n.Gen != 1 {
				t.Fatalf("old-generation shard %s left on %s", obj, m.Name())
			}
		}
	}
	if rep, _ := f.store.Sweep(ctx, 0); rep.Deleted != 0 {
		t.Fatalf("sweep found %d leftovers", rep.Deleted)
	}
	st, _ := f.store.Status(ctx)
	if st.Backends[0].Bytes+st.Backends[1].Bytes+st.Backends[2].Bytes+st.Backends[3].Bytes != 10*3*3000 {
		t.Fatal("usage accounting wrong after migration")
	}

	// And back again, to generation 2.
	if err := f.store.Migrate(ctx, blocks[0].id, "standard"); err != nil {
		t.Fatal(err)
	}
	if p := f.placement(blocks[0].id); p.Generation != 2 || p.Scheme != SchemeReedSolomon {
		t.Fatalf("second migration: %+v", p)
	}
	if !bytes.Equal(mustGet(t, f.store, blocks[0].id), blocks[0].data) {
		t.Fatal("wrong bytes after migrating back")
	}
}

func TestMigrateEdgeCases(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{rs21, replica3}, withDefault("standard"))
	id, data := f.put(1, 3000)
	f.resetStats()
	if err := f.store.Migrate(ctx, id, "standard"); err != nil {
		t.Fatal(err)
	}
	if f.totalGets() != 0 || f.placement(id).Generation != 0 {
		t.Fatal("migrating to the current profile did work")
	}
	if err := f.store.Migrate(ctx, id, "nope"); err == nil {
		t.Fatal("unknown profile accepted")
	}
	if err := f.store.Migrate(ctx, blockstore.Sum([]byte("never stored")), "mirror"); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("Migrate of a missing block: %v", err)
	}

	// A migration that cannot complete leaves the block as it was.
	for _, m := range f.mems {
		m.FailNext(memory.OpPut, 10, nil)
	}
	if err := f.store.Migrate(ctx, id, "mirror"); err == nil {
		t.Fatal("migration with every Put failing succeeded")
	}
	if p := f.placement(id); p.Profile != "standard" || p.Generation != 0 {
		t.Fatalf("failed migration changed the placement: %+v", p)
	}
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("failed migration damaged the block")
	}
}
