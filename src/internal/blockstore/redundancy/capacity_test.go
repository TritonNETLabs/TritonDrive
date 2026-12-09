package redundancy

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

func TestQuotaSteersWritesAndThenSaysNoSpace(t *testing.T) {
	// rs 2+1 over 4 domains; b0 may hold only 2 shards of 500 bytes.
	f := newFixture(t, mems(4), []Profile{rs21}, withQuotas(map[string]int64{"b0": 1000}))
	for i := 0; i < 30; i++ {
		f.put(uint64(i), 1000)
	}
	if used := f.store.Stats(); used.DegradedWrites != 0 {
		t.Fatalf("degraded writes while other domains had room: %+v", used)
	}
	st, _ := f.store.Status(ctx)
	for _, b := range st.Backends {
		if b.Name == "b0" && b.Bytes > 1000 {
			t.Fatalf("b0 holds %d bytes over its 1000-byte quota", b.Bytes)
		}
	}
	// Fill the other three as well: now only 3 domains... still enough.
	// Squeeze two of them to zero: 2 domains with room < 3 shards needed.
	f2 := newFixture(t, mems(3), []Profile{rs21}, withQuotas(map[string]int64{"b0": 500, "b1": 500}))
	f2.put(1, 1000) // one shard each fits
	id, data := blockstoretest.NewBlock(2, 1000)
	err := f2.store.Put(ctx, id, data)
	if !errors.Is(err, blockstore.ErrNoSpace) {
		t.Fatalf("Put into a full pool: %v, want ErrNoSpace", err)
	}
	if errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatal("a full pool must not look like an outage")
	}
	if f2.mems[2].Len() != 1 {
		t.Fatal("refused write left shards behind")
	}
}

func TestProviderCapacityAndForeignFiles(t *testing.T) {
	ms := mems(4)
	ms[0].SetCapacity(10_000)
	ms[0].SetForeignUsage(9_800) // the owner's own files nearly fill it
	f := newFixture(t, ms, []Profile{rs21})
	for i := 0; i < 20; i++ {
		f.put(uint64(i), 1000) // 500-byte shards: b0 has room for none
	}
	if ms[0].Len() != 0 {
		t.Fatalf("placed %d shards on an account with 200 bytes free", ms[0].Len())
	}
	st, _ := f.store.Status(ctx)
	if st.Backends[0].ProviderTotal != 10_000 || st.Backends[0].Available != 200 {
		t.Fatalf("b0 status = %+v", st.Backends[0])
	}

	// The owner deletes their files; after a refresh b0 is used again.
	ms[0].SetForeignUsage(0)
	if err := f.store.RefreshUsage(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 100; i < 140; i++ {
		f.put(uint64(i), 1000)
	}
	if ms[0].Len() == 0 {
		t.Fatal("b0 still unused after its space was freed")
	}
}

func TestCapacityRefusalMarksBackendFull(t *testing.T) {
	ms := mems(4)
	f := newFixture(t, ms, []Profile{rs21})
	// Space vanishes behind the pool's back: its figures still say unlimited.
	ms[1].SetCapacity(1)
	for i := 0; i < 10; i++ {
		id, data := f.put(uint64(i), 1000)
		if p := f.placement(id); p.MissingShards() != 0 {
			t.Fatal("a full backend caused a degraded write despite a spare domain")
		}
		if !bytes.Equal(mustGet(t, f.store, id), data) {
			t.Fatal("wrong bytes")
		}
	}
	st, _ := f.store.Status(ctx)
	if !st.Backends[1].Full || st.Backends[1].Available != 0 {
		t.Fatalf("b1 not marked full: %+v", st.Backends[1])
	}
	tried := ms[1].Calls(memory.OpPut)
	for i := 20; i < 30; i++ {
		f.put(uint64(i), 1000)
	}
	if ms[1].Calls(memory.OpPut) != tried {
		t.Fatal("a backend known to be full was still tried")
	}
	ms[1].SetCapacity(0)
	f.store.RefreshUsage(ctx)
	if st, _ := f.store.Status(ctx); st.Backends[1].Full {
		t.Fatal("refresh did not clear the full mark")
	}
}

func TestPlacementWeightedByFreeSpace(t *testing.T) {
	ms := mems(5)
	for i, m := range ms {
		m.SetCapacity(10_000_000)
		if i == 4 {
			m.SetCapacity(100_000_000) // ten times roomier
		}
	}
	f := newFixture(t, ms, []Profile{rs21})
	for i := 0; i < 200; i++ {
		f.put(uint64(i), 1000)
	}
	if n := ms[4].Len(); n < 185 {
		t.Fatalf("roomiest backend holds %d of 200 blocks' shards; it should be in almost every stripe", n)
	}
	for _, m := range ms[:4] {
		if n := m.Len(); n > 140 {
			t.Fatalf("%s holds %d shards; small backends should share the rest", m.Name(), n)
		}
	}
}

func TestFreeSpace(t *testing.T) {
	q := func(caps ...int64) map[string]int64 {
		m := map[string]int64{}
		for i, c := range caps {
			m[fmt.Sprintf("b%d", i)] = c
		}
		return m
	}
	mirror3 := Profile{Name: "m", Scheme: SchemeReplica, Copies: 3}
	for _, tt := range []struct {
		name   string
		n      int
		quotas map[string]int64
		prof   Profile
		want   int64
	}{
		{"equal domains", 3, q(100, 100, 100), rs21, 200},
		{"one big domain", 4, q(100, 100, 100, 300), rs21, 300}, // T=150
		{"mirror", 3, q(100, 100, 100), mirror3, 100},
		{"bottleneck", 3, q(10, 1000, 1000), rs21, 20},
		{"two unlimited", 3, q(100), rs21, 200}, // b1, b2 have no quota
		{"all unlimited", 3, nil, rs21, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, mems(tt.n), []Profile{tt.prof}, withQuotas(tt.quotas))
			got, err := f.store.FreeSpace(tt.prof.Name)
			if err != nil || got != tt.want {
				t.Fatalf("FreeSpace = %d, %v; want %d", got, err, tt.want)
			}
		})
	}

	f := newFixture(t, mems(3), []Profile{rs21}, withQuotas(q(100_000, 100_000, 100_000)))
	before, _ := f.store.FreeSpace("standard")
	f.put(1, 10_000) // 5,000-byte shards
	after, _ := f.store.FreeSpace("standard")
	if before-after != 10_000 {
		t.Fatalf("free space fell by %d after writing 10000 bytes", before-after)
	}
	if _, err := f.store.FreeSpace("nope"); err == nil {
		t.Fatal("FreeSpace of an unknown profile succeeded")
	}
}

func TestUsageSurvivesRestart(t *testing.T) {
	ms := mems(3)
	pl := sqlitePlacements(t)
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl), withQuotas(map[string]int64{"b0": 100_000}))
	for i := 0; i < 10; i++ {
		f.put(uint64(i), 2000)
	}
	f2 := newFixture(t, ms, []Profile{rs21}, withPlacements(pl), withQuotas(map[string]int64{"b0": 100_000}))
	st, _ := f2.store.Status(ctx)
	if st.Backends[0].Bytes != 10_000 || st.Backends[0].Available != 90_000 {
		t.Fatalf("after restart b0 = %+v; usage must be rebuilt from the placement database", st.Backends[0])
	}
}

func TestStatus(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{rs21, replica3}, withDefault("standard"),
		withQuotas(map[string]int64{"b3": 1_000_000}), withDraining("b2"))
	for i := 0; i < 6; i++ {
		f.put(uint64(i), 3000)
	}
	id, data := blockstoretest.NewBlock(99, 3000)
	if err := f.store.Put(blockstore.WithProfile(ctx, "mirror"), id, data); err != nil {
		t.Fatal(err)
	}

	st, err := f.store.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.PoolID != testPool || st.Blocks != 7 || st.LogicalBytes != 21_000 || st.DegradedBlocks != 0 {
		t.Fatalf("status = %+v", st)
	}
	var shards int64
	for _, b := range st.Backends {
		shards += b.Shards
		switch b.Name {
		case "b2":
			if !b.Draining || b.Shards != 0 || b.Available != 0 {
				t.Fatalf("draining backend status = %+v", b)
			}
		case "b3":
			if b.Quota != 1_000_000 || b.Available != 1_000_000-b.Bytes {
				t.Fatalf("quota backend status = %+v", b)
			}
		default:
			if b.Available != -1 || !b.Healthy {
				t.Fatalf("unlimited backend status = %+v", b)
			}
		}
	}
	if shards != 6*3+3 {
		t.Fatalf("%d shards in status, want 21", shards)
	}
	if len(st.Profiles) != 2 || st.Profiles[0].Name != "mirror" || st.Profiles[0].Blocks != 1 || st.Profiles[1].Blocks != 6 {
		t.Fatalf("profiles = %+v", st.Profiles)
	}
	if st.LastLightScrub != nil || st.LastDeepScrub != nil {
		t.Fatal("scrub records before any scrub")
	}
	f.store.Scrub(ctx, ScrubOptions{Mode: ScrubLight})
	f.store.Scrub(ctx, ScrubOptions{Mode: ScrubDeep})
	st, _ = f.store.Status(ctx)
	if st.LastLightScrub == nil || st.LastLightScrub.Blocks != 7 || st.LastDeepScrub == nil || st.LastDeepScrub.Healthy != 7 {
		t.Fatalf("scrub records = %+v / %+v", st.LastLightScrub, st.LastDeepScrub)
	}
}

func TestDegradedBlocksQueuedOnStart(t *testing.T) {
	prof := Profile{Name: "std", Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1, MinWrite: 2}
	ms := mems(3)
	pl := NewMemoryPlacements()
	f := newFixture(t, ms, []Profile{prof}, withPlacements(pl))
	ms[2].SetOffline(true)
	for i := 0; i < 5; i++ {
		f.put(uint64(i), 1000)
	}
	ms[2].SetOffline(false)
	// A restart loses the in-memory repair queue; start-up must rebuild it.
	f2 := newFixture(t, ms, []Profile{prof}, withPlacements(pl))
	if d := f2.store.Stats().RepairQueueDepth; d != 5 {
		t.Fatalf("repair queue after restart = %d, want 5", d)
	}
	if err := f2.store.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := f2.store.Status(ctx); st.DegradedBlocks != 0 {
		t.Fatalf("%d degraded blocks after repair", st.DegradedBlocks)
	}
}
