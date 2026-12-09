package redundancy

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
)

var light = ScrubOptions{Mode: ScrubLight}

func TestLightScrubDownloadsNothingWhenHealthy(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	f.putMany(20, 5000, 1)
	f.resetStats()
	rep, err := f.store.Scrub(ctx, light)
	if err != nil || rep.Healthy != 20 || rep.Mode != ScrubLight {
		t.Fatalf("light scrub = %+v, %v", rep, err)
	}
	if f.totalGets() != 0 || f.totalBytesRead() != 0 {
		t.Fatalf("light scrub downloaded %d bytes in %d requests", f.totalBytesRead(), f.totalGets())
	}
	stats := 0
	for _, m := range f.mems {
		stats += m.Calls(memory.OpStat)
	}
	if stats != 60 {
		t.Fatalf("%d Stat requests, want one per shard (60)", stats)
	}
}

func TestLightScrubRepairsLostAndTruncatedShards(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	blocks := f.putMany(6, 5000, 1)
	lost, trunc := blocks[0].id, blocks[1].id
	f.holder(lost, 0).Remove(f.placement(lost).Shards[0].ObjectID)
	f.holder(trunc, 1).Tamper(f.placement(trunc).Shards[1].ObjectID, func(d []byte) []byte { return d[:10] })

	rep, err := f.store.Scrub(ctx, light)
	if err != nil || rep.Repaired != 2 || rep.Healthy != 4 || rep.ShardsRebuilt != 2 {
		t.Fatalf("light scrub = %+v, %v", rep, err)
	}
	if again, _ := f.store.Scrub(ctx, ScrubOptions{Mode: ScrubDeep}); again.Healthy != 6 {
		t.Fatalf("not healthy after light repair: %+v", again)
	}
}

func TestOnlyDeepScrubFindsSilentCorruption(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	blocks := f.putMany(4, 5000, 1)
	f.holder(blocks[2].id, 0).Corrupt(f.placement(blocks[2].id).Shards[0].ObjectID) // same size, wrong bytes

	if rep, _ := f.store.Scrub(ctx, light); rep.Healthy != 4 {
		t.Fatalf("light scrub = %+v; it checks existence and size only", rep)
	}
	rep, _ := f.store.Scrub(ctx, ScrubOptions{Mode: ScrubDeep})
	if rep.Repaired != 1 || rep.Healthy != 3 {
		t.Fatalf("deep scrub = %+v", rep)
	}
	if !bytes.Equal(mustGet(t, f.store, blocks[2].id), blocks[2].data) {
		t.Fatal("wrong bytes")
	}
}

func TestLightScrubReportsUnreachableAsDegraded(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	f.putMany(3, 1000, 1)
	f.mems[1].SetOffline(true)
	rep, err := f.store.Scrub(ctx, light)
	if err != nil || len(rep.Degraded) != 3 || rep.ShardsRebuilt != 0 {
		t.Fatalf("scrub with a provider down = %+v, %v", rep, err)
	}
}

// cancelAfter cancels a context once its backend has served n Stats.
type cancelAfter struct {
	*memory.Backend
	n      int64
	seen   *atomic.Int64
	cancel context.CancelFunc
}

func (c cancelAfter) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	if c.seen.Add(1) == c.n {
		c.cancel()
	}
	return c.Backend.Stat(ctx, id)
}

func TestScrubResumesFromCursor(t *testing.T) {
	ms := mems(3)
	pl := NewMemoryPlacements()
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl))
	f.putMany(300, 10, 1) // more than one page of 256

	// Interrupt a scrub after the first page, partway into the second.
	sctx, cancel := context.WithCancel(ctx)
	var seen atomic.Int64
	wrapped := cancelAfter{Backend: ms[0], n: 280, seen: &seen, cancel: cancel}
	s, err := New(ctx, Options{PoolID: testPool, Backends: asBackends2(wrapped, ms[1], ms[2]),
		Profiles: []Profile{rs21}, Placements: pl})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Scrub(sctx, ScrubOptions{Mode: ScrubLight, Parallelism: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted scrub: %v", err)
	}
	if cur, ok, _ := pl.GetMeta(ctx, scrubCursorKey(ScrubLight)); !ok || cur == "" {
		t.Fatal("no cursor saved after a completed page")
	}

	rep, err := f.store.Scrub(ctx, ScrubOptions{Mode: ScrubLight, Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Resumed || rep.Blocks != 300-256 {
		t.Fatalf("resumed scrub = %+v; want only the %d blocks after the first page", rep, 300-256)
	}
	if _, ok, _ := pl.GetMeta(ctx, scrubCursorKey(ScrubLight)); ok {
		t.Fatal("cursor kept after the scrub completed")
	}
	if last, _ := f.store.LastScrub(ctx, ScrubLight); last == nil || last.Blocks != 44 {
		t.Fatalf("last scrub record = %+v", last)
	}

	// Without Resume a scrub starts over.
	if rep, _ := f.store.Scrub(ctx, light); rep.Resumed || rep.Blocks != 300 {
		t.Fatalf("fresh scrub = %+v", rep)
	}
}

func TestScrubRateLimit(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	f.putMany(20, 10, 1) // 60 Stat requests
	start := time.Now()
	rep, err := f.store.Scrub(ctx, ScrubOptions{Mode: ScrubLight, RequestsPerSecond: 40})
	if err != nil || rep.Healthy != 20 {
		t.Fatalf("scrub = %+v, %v", rep, err)
	}
	// 40 requests of burst, then 20 more at 40/s: at least half a second.
	if el := time.Since(start); el < 400*time.Millisecond {
		t.Fatalf("rate-limited scrub took %v", el)
	}
}

func TestScrubRejectsUnknownMode(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	if _, err := f.store.Scrub(ctx, ScrubOptions{Mode: "thorough"}); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

// ---- Gaps the first coverage review found ------------------------------------

// failingPlacements refuses every Put.
type failingPlacements struct{ PlacementStore }

func (failingPlacements) Put(context.Context, Placement) error { return errors.New("disk full") }

func TestPlacementSaveFailureLeavesNoShards(t *testing.T) {
	ms := mems(3)
	s, err := New(ctx, Options{PoolID: testPool, Backends: asBackends(ms), Profiles: []Profile{rs21},
		Placements: failingPlacements{NewMemoryPlacements()}})
	if err != nil {
		t.Fatal(err)
	}
	id, data := blockstore.Sum([]byte("x")), []byte("x")
	if err := s.Put(ctx, id, data); err == nil {
		t.Fatal("Put succeeded although its placement could not be saved")
	}
	for _, m := range ms {
		if m.Len() != 0 {
			t.Fatalf("%s kept a shard of an unsaved block", m.Name())
		}
	}
	if st, _ := s.Status(ctx); st.Backends[0].Available != -1 {
		t.Fatal("usage accounting not rolled back")
	}
	s.capMu.Lock()
	defer s.capMu.Unlock()
	for name, used := range s.cap.used {
		if used != 0 {
			t.Fatalf("%s accounted %d bytes for an unsaved block", name, used)
		}
	}
}

func TestReplicaRangeReadFallsBackWhenEveryRangeFails(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{replica3})
	id, data := f.put(1, 10_000)
	for i := 0; i < 3; i++ {
		f.holder(id, i).FailNext(memory.OpGet, 1, backend.ErrNotFound)
	}
	got, err := f.store.Get(ctx, id, 100, 50)
	if err != nil || !bytes.Equal(got, data[100:150]) {
		t.Fatalf("range read: %v", err)
	}
	if f.store.Stats().RepairQueueDepth != 1 {
		t.Fatal("range failures that look like lost shards were not queued for repair")
	}
}

func asBackends2(bs ...backend.Backend) []backend.Backend { return bs }
