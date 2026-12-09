package redundancy

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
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

// ---- Migrate -----------------------------------------------------------------

func TestMigrateBetweenProfiles(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, mems(4), []Profile{rs21, replica3}, withDefault("standard"), withClock(clock))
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
	stored := func() int64 {
		st, _ := f.store.Status(ctx)
		return st.Backends[0].Bytes + st.Backends[1].Bytes + st.Backends[2].Bytes + st.Backends[3].Bytes
	}
	gens := func() map[int]int {
		out := map[int]int{}
		for _, m := range f.mems {
			for _, obj := range m.Objects() {
				n, _ := parseShardName(testPool, obj)
				out[n.Gen]++
			}
		}
		return out
	}

	// The old generation stays for the grace (ADR-0052): the pool's newest
	// metadata snapshot may still name it. The sweeper leaves it, and it
	// counts as stored.
	if g := gens(); g[0] != 10*3 || g[1] != 10*3 {
		t.Fatalf("shards by generation = %v", g)
	}
	if rep, _ := f.store.Sweep(ctx, 0); rep.Deleted != 0 {
		t.Fatalf("sweep deleted %d shards", rep.Deleted)
	}
	if st, _ := f.store.Status(ctx); st.FormerShards != 10*3 || st.FormerBytes != 10*3*1500 || stored() != 10*3*3000+10*3*1500 {
		t.Fatalf("status during the grace: %d former shards, %d bytes, %d stored", st.FormerShards, st.FormerBytes, stored())
	}
	if n, err := f.store.PurgeFormer(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("purge before the grace: %d, %v", n, err)
	}
	clock.advance(2 * time.Hour)
	if n, err := f.store.PurgeFormer(ctx, time.Hour); err != nil || n != 10*3 {
		t.Fatalf("purge after the grace: %d, %v", n, err)
	}
	if g := gens(); g[0] != 0 || g[1] != 10*3 {
		t.Fatalf("shards by generation after the purge = %v", g)
	}
	if st, _ := f.store.Status(ctx); st.FormerShards != 0 || stored() != 10*3*3000 || st.Counters.BlocksMigrated != 10 || st.Counters.FormerPurged != 10*3 {
		t.Fatalf("after the purge: %+v, %d stored", st.Counters, stored())
	}
	f.verifyAll(blocks, replica3)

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

// TestMigrateBlocks: blocks of their own are re-encoded, and so is a pack
// all of whose pieces move; pieces of a pack that only partly moves go to
// a new pack of the profile (ADR-0052). Blocks already under the profile,
// or unknown, are left alone.
func TestMigrateBlocks(t *testing.T) {
	ms := mems(4)
	clock := &testClock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, ms, []Profile{rs21, replica3}, withDefault("standard"), withClock(clock))
	large := f.putMany(3, 3000, 1)
	all, part := smallBlocks(700, 4), smallBlocks(800, 5)
	for _, bs := range [][]blockstore.Block{all, part} {
		if err := f.store.PutPacked(ctx, bs); err != nil {
			t.Fatal(err)
		}
	}
	packOf := func(id blockstore.BlockID) (Placement, *Piece) {
		t.Helper()
		p, pc, err := f.pl.Locate(ctx, id)
		if err != nil || pc == nil {
			t.Fatalf("locate %s: %+v, %v", id, pc, err)
		}
		return p, pc
	}
	_, pc := packOf(all[0].ID)
	allPack := pc.Pack
	_, pc = packOf(part[0].ID)
	partPack := pc.Pack

	ids := []blockstore.BlockID{blockstore.Sum([]byte("never stored"))}
	for _, b := range large {
		ids = append(ids, b.id)
	}
	for _, b := range all {
		ids = append(ids, b.ID)
	}
	for _, b := range part[:3] {
		ids = append(ids, b.ID)
	}
	want := int64(3 * 3000)
	for _, b := range append(all, part[:3]...) {
		want += int64(len(b.Data))
	}
	if sh, err := f.store.Share(ctx, ids, "mirror"); err != nil || sh != (ProfileShare{Blocks: 10, Bytes: want}) {
		t.Fatalf("share before = %+v, %v; want %d bytes", sh, err, want)
	}
	var told int64
	rep, err := f.store.MigrateBlocks(ctx, ids, "mirror", func(n int64) { told += n })
	if err != nil || rep.Moved != 3+4+3 || rep.Bytes != want || told != rep.Bytes || rep.Stopped != "" {
		t.Fatalf("MigrateBlocks = %+v, %v; told of %d bytes", rep, err, told)
	}
	if sh, err := f.store.Share(ctx, ids, "mirror"); err != nil || sh.UnderBlocks != 10 || sh.UnderBytes != sh.Bytes {
		t.Fatalf("share after = %+v, %v", sh, err)
	}
	for _, b := range large {
		if p := f.placement(b.id); p.Profile != "mirror" || p.Generation != 1 {
			t.Fatalf("a large block after: %+v", p)
		}
	}
	// The whole pack is re-encoded where it is: its pieces stay in it.
	for _, b := range all {
		if p, pc := packOf(b.ID); pc.Pack != allPack || p.Profile != "mirror" || p.Generation != 1 || !p.Pack {
			t.Fatalf("a piece of the whole pack after: %+v in %+v", pc, p)
		}
	}
	// Three of the other pack's pieces moved to a new pack; two stayed.
	for i, b := range part {
		p, pc := packOf(b.ID)
		moved := i < 3
		if moved != (pc.Pack != partPack) || moved != (p.Profile == "mirror") {
			t.Fatalf("piece %d of the other pack after: %+v in %+v", i, pc, p)
		}
	}
	if got, err := f.pl.Retired(ctx, clock.now().Add(time.Second), 0); err != nil || len(got) != 0 {
		t.Fatalf("retired packs = %v, %v; want none", got, err)
	}
	for _, b := range append(append([]blockstore.Block{}, all...), part...) {
		if got := mustGet(t, f.store, b.ID); !bytes.Equal(got, b.Data) {
			t.Fatal("a piece reads back wrong")
		}
	}
	f.verifyAll(large, replica3)

	// Again: what was asked for is under the profile already.
	if rep, err := f.store.MigrateBlocks(ctx, ids, "mirror", nil); err != nil || rep.Moved != 0 {
		t.Fatalf("MigrateBlocks again = %+v, %v", rep, err)
	}
	// The last two pieces are all the old pack holds now: it is re-encoded
	// with them in it.
	if rep, err := f.store.MigrateBlocks(ctx, []blockstore.BlockID{part[3].ID, part[4].ID}, "mirror", nil); err != nil || rep.Moved != 2 {
		t.Fatalf("MigrateBlocks of the rest = %+v, %v", rep, err)
	}
	if p, pc := packOf(part[4].ID); pc.Pack != partPack || p.Profile != "mirror" || p.Generation != 1 {
		t.Fatalf("the last piece after: %+v in %+v", pc, p)
	}
	if _, err := f.store.MigrateBlocks(ctx, ids, "nope", nil); err == nil {
		t.Fatal("an unknown profile accepted")
	}
}

// TestMigrateBlocksStopsAtDailyLimits: moving blocks is upkeep. It stops
// before a backend goes past 90% of a daily limit, counting what moved
// today (ADR-0037).
func TestMigrateBlocksStopsAtDailyLimits(t *testing.T) {
	tr := newTraffic()
	// Three backends: every mirror copy and every stripe uses b2.
	f := newFixture(t, mems(3), []Profile{rs21, replica3}, withDefault("standard"), withTraffic(tr),
		withLimits(map[string]Limits{"b2": {Upload: 200_000}}))
	blocks := f.putMany(10, 3000, 1)
	var ids []blockstore.BlockID
	for _, b := range blocks {
		ids = append(ids, b.id)
	}
	// 180 KB of b2's 200 KB may move today; with 176 KB gone already,
	// there is room for one block of 3000 bytes, not two.
	up, _, _, _ := tr.TodayBytes("b2")
	tr.add("b2", true, 176_000-up, false)
	rep, err := f.store.MigrateBlocks(ctx, ids, "mirror", nil)
	if err != nil || rep.Stopped != StoppedLimits || rep.Moved != 1 || rep.Bytes != 3000 {
		t.Fatalf("MigrateBlocks = %+v, %v", rep, err)
	}
	if up, _, upkeep, _ := tr.TodayBytes("b2"); up != 179_000 || upkeep != 3_000 {
		t.Fatalf("b2 took %d today, %d of it upkeep", up, upkeep)
	}
	for i, b := range blocks {
		if !bytes.Equal(mustGet(t, f.store, b.id), b.data) {
			t.Fatalf("block %d: wrong bytes", i)
		}
	}
}
