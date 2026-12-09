package redundancy

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
)

var deep = ScrubOptions{Mode: ScrubDeep}

func TestRepairHealthyBlockDoesNothing(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, _ := f.put(1, 3000)
	f.resetStats()
	res, err := f.store.Repair(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if res != (RepairResult{Checked: 3}) {
		t.Fatalf("result = %+v", res)
	}
	for _, m := range f.mems {
		if m.Calls(memory.OpPut) != 0 {
			t.Fatal("repair of a healthy block wrote something")
		}
	}
}

func TestRepairRestoresCorruptShardInPlace(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, data := f.put(1, 3000)
	before := f.placement(id)
	m := f.holder(id, 2)
	m.Corrupt(before.Shards[2].ObjectID)

	res, err := f.store.Repair(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rebuilt != 1 {
		t.Fatalf("result = %+v", res)
	}
	after := f.placement(id)
	if after.Shards[2] != before.Shards[2] {
		t.Fatalf("shard moved: %+v -> %+v", before.Shards[2], after.Shards[2])
	}
	// Every shard is intact again: lose any other one and it still reads.
	f.holder(id, 0).Remove(after.Shards[0].ObjectID)
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("block not fully redundant after repair")
	}
	if f.store.Stats().ShardsRebuilt != 1 {
		t.Fatal("ShardsRebuilt not counted")
	}
}

func TestRepairAfterBackendWipe(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{rs21})
	var ids []blockstore.BlockID
	var datas [][]byte
	for i := 0; i < 20; i++ {
		id, data := f.put(uint64(i), 2000+i)
		ids, datas = append(ids, id), append(datas, data)
	}
	f.mems[1].Wipe()

	rep, err := f.store.Scrub(ctx, deep)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Blocks != 20 || len(rep.Lost) != 0 || len(rep.Degraded) != 0 || rep.Repaired+rep.Healthy != 20 {
		t.Fatalf("scrub = %+v", rep)
	}
	if rep.ShardsRebuilt != rep.Repaired {
		t.Fatalf("rebuilt %d shards across %d blocks; each lost one", rep.ShardsRebuilt, rep.Repaired)
	}
	for i, id := range ids {
		if f.placement(id).MissingShards() != 0 {
			t.Fatalf("block %d still missing shards", i)
		}
		f.assertSpread(id, rs21)
		if !bytes.Equal(mustGet(t, f.store, id), datas[i]) {
			t.Fatalf("block %d wrong after repair", i)
		}
	}
	// A second scrub finds nothing to do.
	rep, _ = f.store.Scrub(ctx, deep)
	if rep.Healthy != 20 || rep.ShardsRebuilt != 0 {
		t.Fatalf("second scrub = %+v", rep)
	}
}

func TestRepairMovesShardWhenOriginalBackendDown(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{rs21})
	id, data := f.put(1, 3000)
	m := f.holder(id, 0)
	obj := f.placement(id).Shards[0].ObjectID
	m.Remove(obj)                    // the shard is lost...
	m.FailNext(memory.OpPut, 1, nil) // ...and its backend will not take it back

	res, err := f.store.Repair(ctx, id)
	if err != nil || res.Rebuilt != 1 {
		t.Fatalf("Repair = %+v, %v", res, err)
	}
	l := f.placement(id).Shards[0]
	if l.BackendName == m.Name() || l.Missing {
		t.Fatalf("shard not moved off the failing backend: %+v", l)
	}
	f.assertSpread(id, rs21)
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("wrong bytes")
	}
}

func TestRepairWithNowhereToGoLeavesShardMissing(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, data := f.put(1, 3000)
	m := f.holder(id, 1)
	m.Wipe()
	m.FailNext(memory.OpPut, 1, nil) // and no other unused domain exists

	res, err := f.store.Repair(ctx, id)
	if !errors.Is(err, blockstore.ErrUnavailable) || res.StillMissing != 1 {
		t.Fatalf("Repair = %+v, %v", res, err)
	}
	if p := f.placement(id); !p.Shards[1].Missing {
		t.Fatal("unplaceable shard not recorded as missing")
	}
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("block unreadable while degraded")
	}

	res, err = f.store.Repair(ctx, id)
	if err != nil || res.Rebuilt != 1 {
		t.Fatalf("second Repair = %+v, %v", res, err)
	}
	if f.placement(id).MissingShards() != 0 {
		t.Fatal("shard still missing")
	}
}

func TestRepairLeavesUnreachableShardsAlone(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{rs21})
	id, _ := f.put(1, 3000)
	before := f.placement(id)
	f.holder(id, 0).SetOffline(true)
	res, err := f.store.Repair(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if res.Unreachable != 1 || res.Rebuilt != 0 {
		t.Fatalf("result = %+v", res)
	}
	if f.placement(id).Shards[0] != before.Shards[0] {
		t.Fatal("repair moved a shard because its provider blipped")
	}
}

func TestRepairUnrecoverable(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, _ := f.put(1, 3000)
	f.holder(id, 0).Wipe()
	f.holder(id, 1).Wipe()
	if _, err := f.store.Repair(ctx, id); !errors.Is(err, blockstore.ErrCorrupt) {
		t.Fatalf("Repair: %v", err)
	}
	if f.store.Stats().Unrecoverable != 1 {
		t.Fatal("Unrecoverable not counted")
	}
	rep, err := f.store.Scrub(ctx, deep)
	if err != nil || len(rep.Lost) != 1 || rep.Lost[0] != id {
		t.Fatalf("scrub = %+v, %v", rep, err)
	}
}

func TestRepairMissingBlock(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	if _, err := f.store.Repair(ctx, blockstore.Sum([]byte("nope"))); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("Repair(missing): %v", err)
	}
}

func TestRepairAfterProfileRemoved(t *testing.T) {
	pl := NewMemoryPlacements()
	ms := mems(4)
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl))
	id, data := f.put(1, 3000)
	f.holder(id, 0).Wipe()

	// Reconfigured with only a mirror profile: the block must still read and repair.
	f2 := newFixture(t, ms, []Profile{{Name: "m", Scheme: SchemeReplica, Copies: 2}}, withPlacements(pl))
	if !bytes.Equal(mustGet(t, f2.store, id), data) {
		t.Fatal("wrong bytes")
	}
	if res, err := f2.store.Repair(ctx, id); err != nil || res.Rebuilt != 1 {
		t.Fatalf("Repair = %+v, %v", res, err)
	}
	f2.assertSpread(id, Profile{SpreadBy: SpreadAccount})
}

func TestScrubReport(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	a, _ := f.put(1, 1000)
	b, _ := f.put(2, 1000)
	f.put(3, 1000)
	f.put(4, 1000)
	f.holder(a, 0).Corrupt(f.placement(a).Shards[0].ObjectID)
	f.holder(b, 2).Remove(f.placement(b).Shards[2].ObjectID)

	rep, err := f.store.Scrub(ctx, deep)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Blocks != 4 || rep.Healthy != 2 || rep.Repaired != 2 || rep.ShardsRebuilt != 2 {
		t.Fatalf("scrub = %+v", rep)
	}

	f.mems[0].SetOffline(true)
	rep, _ = f.store.Scrub(ctx, deep)
	if len(rep.Degraded) != 4 {
		t.Fatalf("scrub with a provider down = %+v, want all 4 degraded", rep)
	}
}

func TestScrubHonoursContext(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	f.put(1, 100)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.store.Scrub(cctx, deep); !errors.Is(err, context.Canceled) {
		t.Fatalf("Scrub: %v", err)
	}
}

func TestRepairWorker(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, _ := f.put(1, 4000)
	f.holder(id, 1).Remove(f.placement(id).Shards[1].ObjectID)

	wctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- f.store.RunRepairWorker(wctx) }()

	mustGet(t, f.store, id) // degraded read queues the repair
	waitFor(t, "worker to repair the block", func() bool {
		return f.store.Stats().ShardsRebuilt == 1 && f.store.Stats().RepairQueueDepth == 0
	})
	l := f.placement(id).Shards[1]
	if l.Missing || !f.byName[l.BackendName].Has(l.ObjectID) {
		t.Fatal("worker did not restore the shard")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("worker returned %v", err)
	}
}

func TestRepairQueueOverflowIsCounted(t *testing.T) {
	ms := mems(3)
	s, err := New(ctx, Options{PoolID: testPool, Backends: asBackends(ms), Profiles: []Profile{rs21},
		Placements: NewMemoryPlacements(), RepairQueueSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		s.enqueueRepair(blockstore.Sum([]byte{byte(i)}))
	}
	st := s.Stats()
	if st.RepairQueueDepth != 2 || st.RepairsDropped != 3 {
		t.Fatalf("stats = %+v", st)
	}
}

// shardObj names shard idx of a made-up rs 2+1 block in pool, the way the
// store would.
func shardObj(_ *fixture, pool string, id blockstore.BlockID, idx int) backend.ObjectID {
	return shardObject(pool, shardName{Block: id, Scheme: SchemeReedSolomon, K: 2, M: 1, Size: 3000, Index: idx})
}

func TestSweep(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	live, liveData := f.put(1, 3000)

	// An orphan: a shard of a block whose placement was never written.
	f.mems[0].Put(ctx, shardObj(f, testPool, blockstore.Sum([]byte("orphan")), 0), []byte("leftover"))
	// A stale copy of a live block's shard on a backend that does not hold it.
	p := f.placement(live)
	var other *memory.Backend
	for _, m := range f.mems {
		if m.Name() != p.Shards[0].BackendName {
			other = m
			break
		}
	}
	other.Put(ctx, p.Shards[0].ObjectID, []byte("stale"))
	// An old generation of a live block, left behind by a migration.
	oldGen := nameOf(p, 1)
	oldGen.Gen = 7
	f.mems[1].Put(ctx, f.store.objectName(oldGen), []byte("old"))
	// Under our shard prefix but not a name we generate: left alone.
	f.mems[2].Put(ctx, backend.ObjectID(ShardPrefix(testPool)+"readme.txt"), []byte("hands off"))
	// Outside our pool entirely: another pool's shard, and an unrelated file.
	theirs := shardObj(f, "otherpool", blockstore.Sum([]byte("theirs")), 0)
	f.mems[2].Put(ctx, theirs, []byte("not ours"))
	f.mems[2].Put(ctx, "readme.txt", []byte("not ours either"))

	rep, err := f.store.Sweep(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Deleted != 3 || rep.Foreign != 1 || rep.BytesFreed != int64(len("leftover")+len("stale")+len("old")) {
		t.Fatalf("sweep = %+v", rep)
	}
	for _, keep := range []backend.ObjectID{theirs, "readme.txt", backend.ObjectID(ShardPrefix(testPool) + "readme.txt")} {
		if !f.mems[2].Has(keep) {
			t.Fatalf("sweep deleted %s, which is not this pool's shard", keep)
		}
	}
	if f.store.Stats().SweptShards != 3 {
		t.Fatal("SweptShards not counted")
	}
	// The live block is intact and fully redundant.
	f.assertSpread(live, rs21)
	if !bytes.Equal(mustGet(t, f.store, live), liveData) {
		t.Fatal("sweep damaged a live block")
	}
	if res, err := f.store.Repair(ctx, live); err != nil || res.Rebuilt != 0 {
		t.Fatalf("live block needed repair after sweep: %+v %v", res, err)
	}
}

func TestSweepGracePeriodProtectsRecentObjects(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	f.mems[0].Put(ctx, shardObj(f, testPool, blockstore.Sum([]byte("in flight")), 0), []byte("x"))
	rep, err := f.store.Sweep(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Deleted != 0 || f.mems[0].Len() != 1 {
		t.Fatalf("sweep deleted an object younger than the grace period: %+v", rep)
	}
}

// hookBackend runs a hook before Stat, to change the world between the
// sweeper's listing and its final check.
type hookBackend struct {
	*memory.Backend
	beforeStat func(obj backend.ObjectID)
}

func (h hookBackend) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	h.beforeStat(id)
	return h.Backend.Stat(ctx, id)
}

func TestSweepRechecksBeforeDeleting(t *testing.T) {
	for name, change := range map[string]func(m *memory.Backend, obj backend.ObjectID){
		// A write in flight re-put the shard after the listing: it is new now.
		"rewritten": func(m *memory.Backend, obj backend.ObjectID) {
			time.Sleep(2 * time.Millisecond)
			m.Put(ctx, obj, []byte("fresh"))
		},
		// Someone else removed it after the listing.
		"vanished": func(m *memory.Backend, obj backend.ObjectID) { m.Remove(obj) },
	} {
		t.Run(name, func(t *testing.T) {
			ms := mems(3)
			hooked := hookBackend{Backend: ms[0]}
			hooked.beforeStat = func(obj backend.ObjectID) { change(ms[0], obj) }
			s, err := New(ctx, Options{PoolID: testPool, Backends: []backend.Backend{hooked, ms[1], ms[2]},
				Profiles: []Profile{rs21}, Placements: NewMemoryPlacements()})
			if err != nil {
				t.Fatal(err)
			}
			f := &fixture{t: t, store: s, mems: ms}
			obj := shardObj(f, testPool, blockstore.Sum([]byte("race")), 0)
			ms[0].Put(ctx, obj, []byte("orphan"))
			time.Sleep(2 * time.Millisecond)

			rep, err := s.Sweep(ctx, time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Deleted != 0 {
				t.Fatalf("sweep deleted an object that changed after listing: %+v", rep)
			}
			if name == "rewritten" && !ms[0].Has(obj) {
				t.Fatal("rewritten shard was deleted")
			}
		})
	}
}

func TestSweepReclaimsAmbiguousWrite(t *testing.T) {
	prof := Profile{Name: "std", Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1, MinWrite: 2}
	f := newFixture(t, mems(3), []Profile{prof})
	f.mems[1].FailPutAfterStore(1) // stores the shard, then reports failure

	id, data := f.put(1, 3000)
	p := f.placement(id)
	if p.MissingShards() != 1 {
		t.Fatalf("missing = %d, want 1", p.MissingShards())
	}
	if f.mems[1].Len() != 1 {
		t.Fatal("ambiguous write did not leave its object behind")
	}
	rep, err := f.store.Sweep(ctx, 0)
	if err != nil || rep.Deleted != 1 {
		t.Fatalf("sweep = %+v, %v", rep, err)
	}
	if err := f.store.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if f.placement(id).MissingShards() != 0 {
		t.Fatal("repair did not fill the missing shard")
	}
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("wrong bytes")
	}
}

func TestSweepReportsListFailure(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	f.mems[0].FailNext(memory.OpList, 1, nil)
	if _, err := f.store.Sweep(ctx, 0); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("Sweep: %v", err)
	}
}
