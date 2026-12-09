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

func TestFullReadUsesOnlyDataShards(t *testing.T) {
	f := newFixture(t, mems(6), []Profile{rs42})
	id, data := f.put(1, 40_000)
	f.resetStats()
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("wrong bytes")
	}
	if got := f.totalGets(); got != 4 {
		t.Fatalf("healthy 4+2 read made %d shard requests, want 4 (no parity)", got)
	}
	p := f.placement(id)
	for i := 4; i < 6; i++ {
		if f.byName[p.Shards[i].BackendName].Calls(memory.OpGet) != 0 {
			t.Fatalf("parity shard %d fetched on a healthy read", i)
		}
	}
	if st := f.store.Stats(); st.ReconstructedReads != 0 || st.RepairQueueDepth != 0 {
		t.Fatalf("healthy read reported degradation: %+v", st)
	}
}

func TestReplicaReadFetchesOneCopy(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{replica3})
	id, data := f.put(1, 10_000)
	f.resetStats()
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("wrong bytes")
	}
	if f.totalGets() != 1 || f.totalBytesRead() != int64(len(data)) {
		t.Fatalf("replica read: %d requests, %d bytes", f.totalGets(), f.totalBytesRead())
	}
}

// Every combination of up to ParityShards lost shards must still read back
// byte-identical, for each way of losing them.
func TestReadSurvivesEveryLossUpToParity(t *testing.T) {
	type loss struct {
		name  string
		apply func(m *memory.Backend, f *fixture, id blockstore.BlockID, idx int)
	}
	losses := []loss{
		{"removed", func(m *memory.Backend, f *fixture, id blockstore.BlockID, idx int) {
			m.Remove(f.placement(id).Shards[idx].ObjectID)
		}},
		{"corrupted", func(m *memory.Backend, f *fixture, id blockstore.BlockID, idx int) {
			m.Corrupt(f.placement(id).Shards[idx].ObjectID)
		}},
		{"truncated", func(m *memory.Backend, f *fixture, id blockstore.BlockID, idx int) {
			m.Tamper(f.placement(id).Shards[idx].ObjectID, func(d []byte) []byte { return d[:len(d)-1] })
		}},
		{"offline", func(m *memory.Backend, f *fixture, id blockstore.BlockID, idx int) {
			m.SetOffline(true)
		}},
	}
	for _, prof := range []Profile{rs21, rs42, replica3} {
		for _, l := range losses {
			t.Run(prof.Name+"/"+l.name, func(t *testing.T) {
				subsets(prof.TotalShards(), prof.TotalShards()-prof.RequiredShards(), func(lost []int) {
					f := newFixture(t, mems(prof.TotalShards()), []Profile{prof})
					id, data := f.put(uint64(len(lost)+1), 20_001)
					for _, idx := range lost {
						l.apply(f.holder(id, idx), f, id, idx)
					}
					got, err := f.store.Get(ctx, id, 0, -1)
					if err != nil {
						t.Fatalf("lost %v: %v", lost, err)
					}
					if !bytes.Equal(got, data) {
						t.Fatalf("lost %v: wrong bytes", lost)
					}
					// Range reads must survive too, through the fallback.
					// Corruption is the exception: range reads are not
					// verified at this layer (see TestRangeReadIsNotVerified).
					if l.name == "corrupted" {
						return
					}
					got, err = f.store.Get(ctx, id, 1234, 15_000)
					if err != nil || !bytes.Equal(got, data[1234:16_234]) {
						t.Fatalf("lost %v: range read: %v", lost, err)
					}
				})
			})
		}
	}
}

func TestReadFailsBeyondParity(t *testing.T) {
	t.Run("lost shards are ErrCorrupt", func(t *testing.T) {
		f := newFixture(t, mems(3), []Profile{rs21})
		id, _ := f.put(1, 5000)
		f.holder(id, 0).Remove(f.placement(id).Shards[0].ObjectID)
		f.holder(id, 2).Corrupt(f.placement(id).Shards[2].ObjectID)
		if _, err := f.store.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrCorrupt) {
			t.Fatalf("Get: %v", err)
		}
	})
	t.Run("unreachable shards are ErrUnavailable", func(t *testing.T) {
		f := newFixture(t, mems(3), []Profile{rs21})
		id, data := f.put(1, 5000)
		f.holder(id, 0).SetOffline(true)
		f.holder(id, 1).SetOffline(true)
		if _, err := f.store.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrUnavailable) {
			t.Fatalf("Get: %v", err)
		}
		// It heals when the providers come back.
		for _, m := range f.mems {
			m.SetOffline(false)
		}
		if !bytes.Equal(mustGet(t, f.store, id), data) {
			t.Fatal("wrong bytes after outage")
		}
	})
	t.Run("replica with every copy lost", func(t *testing.T) {
		f := newFixture(t, mems(3), []Profile{replica3})
		id, _ := f.put(1, 100)
		for i := 0; i < 3; i++ {
			f.holder(id, i).Wipe()
		}
		if _, err := f.store.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrCorrupt) {
			t.Fatalf("Get: %v", err)
		}
	})
}

func TestCorruptShardIsDetectedCountedAndQueued(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, data := f.put(1, 9000)
	m := f.holder(id, 0)
	m.Corrupt(f.placement(id).Shards[0].ObjectID)

	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("corrupt shard leaked into the result")
	}
	st := f.store.Stats()
	if st.CorruptShards != 1 || st.ReconstructedReads != 1 || st.RepairQueueDepth != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestDegradedReadQueuesRepairOnce(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, _ := f.put(1, 9000)
	f.holder(id, 1).Remove(f.placement(id).Shards[1].ObjectID)
	for i := 0; i < 5; i++ {
		mustGet(t, f.store, id)
	}
	if st := f.store.Stats(); st.RepairQueueDepth != 1 {
		t.Fatalf("RepairQueueDepth = %d after 5 degraded reads of one block, want 1", st.RepairQueueDepth)
	}
}

func TestReadPrefersHealthyBackends(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{replica3})
	id, data := f.put(1, 1000)
	first := f.holder(id, 0)
	first.SetOffline(true)
	mustGet(t, f.store, id) // marks it unhealthy
	f.resetStats()
	for i := 0; i < 5; i++ {
		if !bytes.Equal(mustGet(t, f.store, id), data) {
			t.Fatal("wrong bytes")
		}
	}
	if first.Calls(memory.OpGet) != 0 {
		t.Fatalf("unhealthy replica tried %d times", first.Calls(memory.OpGet))
	}
}

func TestRangeReadFetchesOnlyNeededBytes(t *testing.T) {
	t.Run("rs inside one shard", func(t *testing.T) {
		f := newFixture(t, mems(6), []Profile{rs42})
		id, data := f.put(1, 400_000) // 4 data shards of 100,000 bytes
		f.resetStats()
		got, err := f.store.Get(ctx, id, 150_000, 1000)
		if err != nil || !bytes.Equal(got, data[150_000:151_000]) {
			t.Fatalf("range: %v", err)
		}
		if f.totalGets() != 1 || f.totalBytesRead() != 1000 {
			t.Fatalf("range in one shard: %d requests, %d bytes; want 1 and 1000", f.totalGets(), f.totalBytesRead())
		}
	})
	t.Run("rs across shard boundary", func(t *testing.T) {
		f := newFixture(t, mems(6), []Profile{rs42})
		id, data := f.put(2, 400_000)
		f.resetStats()
		got, err := f.store.Get(ctx, id, 99_000, 202_000) // spans shards 0, 1, 2 and 3
		if err != nil || !bytes.Equal(got, data[99_000:301_000]) {
			t.Fatalf("range: %v", err)
		}
		if f.totalGets() != 4 || f.totalBytesRead() != 202_000 {
			t.Fatalf("cross-shard range: %d requests, %d bytes", f.totalGets(), f.totalBytesRead())
		}
	})
	t.Run("replica", func(t *testing.T) {
		f := newFixture(t, mems(3), []Profile{replica3})
		id, data := f.put(3, 100_000)
		f.resetStats()
		got, err := f.store.Get(ctx, id, 10, 20)
		if err != nil || !bytes.Equal(got, data[10:30]) {
			t.Fatalf("range: %v", err)
		}
		if f.totalGets() != 1 || f.totalBytesRead() != 20 {
			t.Fatalf("replica range: %d requests, %d bytes", f.totalGets(), f.totalBytesRead())
		}
	})
	t.Run("verify range reads fetches whole block", func(t *testing.T) {
		f := newFixture(t, mems(6), []Profile{rs42}, withVerifyRanges())
		id, data := f.put(4, 400_000)
		f.resetStats()
		got, err := f.store.Get(ctx, id, 10, 20)
		if err != nil || !bytes.Equal(got, data[10:30]) {
			t.Fatalf("range: %v", err)
		}
		if f.totalBytesRead() != 400_000 {
			t.Fatalf("verified range read %d bytes, want the whole 400000", f.totalBytesRead())
		}
	})
}

func TestRangeReadFallsBackWhenShardLost(t *testing.T) {
	f := newFixture(t, mems(6), []Profile{rs42})
	id, data := f.put(1, 400_000)
	f.holder(id, 1).Remove(f.placement(id).Shards[1].ObjectID)
	got, err := f.store.Get(ctx, id, 150_000, 1000)
	if err != nil || !bytes.Equal(got, data[150_000:151_000]) {
		t.Fatalf("range after loss: %v", err)
	}
	if st := f.store.Stats(); st.ReconstructedReads != 1 || st.RepairQueueDepth != 1 {
		t.Fatalf("fallback not recorded: %+v", st)
	}
}

func TestReadRemovedBackendIsRebuilt(t *testing.T) {
	// A backend dropped from configuration: its shards read as missing.
	ms := mems(4)
	pl := NewMemoryPlacements()
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl))
	id, data := f.put(1, 6000)
	gone := f.holder(id, 0).Name()

	var remaining []*memory.Backend
	for _, m := range ms {
		if m.Name() != gone {
			remaining = append(remaining, m)
		}
	}
	f2 := newFixture(t, remaining, []Profile{rs21}, withPlacements(pl))
	if !bytes.Equal(mustGet(t, f2.store, id), data) {
		t.Fatal("wrong bytes with a backend removed")
	}
	if err := f2.store.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	p := f2.placement(id)
	for _, l := range p.Shards {
		if l.BackendName == gone || l.Missing {
			t.Fatalf("shard %d still on removed backend or missing: %+v", l.Index, l)
		}
	}
	f2.assertSpread(id, rs21)
}

// Range reads trade verification for bandwidth: they fetch only the bytes
// asked for, so they cannot check a shard's checksum. Layer 2 authenticates
// every frame and re-reads the whole block -- which is verified and
// self-healing -- if a frame fails. VerifyRangeReads closes the gap at the
// cost of fetching whole blocks.
func TestRangeReadIsNotVerified(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	id, data := f.put(1, 20_000)                                // two data shards of 10,000 bytes
	f.holder(id, 0).Corrupt(f.placement(id).Shards[0].ObjectID) // flips byte 5,000

	got, err := f.store.Get(ctx, id, 4000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(got, data[4000:6000]) {
		t.Fatal("expected the unverified range read to return the corrupted byte")
	}
	// The whole-block read a caller falls back to is verified and correct.
	if !bytes.Equal(mustGet(t, f.store, id), data) {
		t.Fatal("whole-block read returned corrupt data")
	}

	g := newFixture(t, mems(3), []Profile{rs21}, withVerifyRanges())
	id, data = g.put(1, 20_000)
	g.holder(id, 0).Corrupt(g.placement(id).Shards[0].ObjectID)
	got, err = g.store.Get(ctx, id, 4000, 2000)
	if err != nil || !bytes.Equal(got, data[4000:6000]) {
		t.Fatalf("VerifyRangeReads returned corrupt data: %v", err)
	}
}

// refusedFor is a refusal for rate carrying the provider's hint for how long
// to wait, as Google's Retry-After.
type refusedFor time.Duration

func (r refusedFor) Error() string             { return "rate limit exceeded" }
func (r refusedFor) Unwrap() error             { return backend.ErrThrottled }
func (r refusedFor) RetryAfter() time.Duration { return time.Duration(r) }

// TestThrottledReadWaits: a block that cannot be read only because accounts
// refuse its shards for rate is asked for again after a wait, rather than
// fail its reader (ADR-0041): about a second, then longer, or as long as the
// provider asked. A block that waiting cannot give fails at once, and one
// refused throughout fails once its waits would pass 30 s.
func TestThrottledReadWaits(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	var waits []time.Duration
	f.store.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	refused := refusedFor(0)
	unavailable := errors.New("down")
	down := func(err error) error { return errors.Join(err, backend.ErrUnavailable) }

	// Both data shards refused twice: two waits, then the block.
	id, data := f.put(1, 2000)
	f.holder(id, 0).FailNext(memory.OpGet, 2, refused)
	f.holder(id, 1).FailNext(memory.OpGet, 2, refused)
	if got := mustGet(t, f.store, id); !bytes.Equal(got, data) {
		t.Fatal("wrong bytes")
	}
	if len(waits) != 2 || waits[0] < 500*time.Millisecond || waits[0] > time.Second ||
		waits[1] < time.Second || waits[1] > 2*time.Second {
		t.Fatalf("waits %v; want one of 0.5-1 s, then one of 1-2 s", waits)
	}
	if n := f.store.Stats().ThrottledReads; n != 1 {
		t.Fatalf("%d throttled reads counted, want 1", n)
	}

	// The provider asks for 5 s: the read waits that long.
	waits = nil
	id, data = f.put(2, 2000)
	f.holder(id, 0).FailNext(memory.OpGet, 1, refusedFor(5*time.Second))
	f.holder(id, 1).FailNext(memory.OpGet, 1, refused)
	if got := mustGet(t, f.store, id); !bytes.Equal(got, data) {
		t.Fatal("wrong bytes")
	}
	if len(waits) != 1 || waits[0] != 5*time.Second {
		t.Fatalf("waits %v; want the 5 s the provider asked for", waits)
	}

	// One data shard refused, the other's account down: the refused shard
	// and the parity give the block, so the read waits for it.
	waits = nil
	id, data = f.put(3, 2000)
	f.holder(id, 0).FailNext(memory.OpGet, 1, refused)
	f.holder(id, 1).FailNext(memory.OpGet, 1, down(unavailable))
	if got := mustGet(t, f.store, id); !bytes.Equal(got, data) {
		t.Fatal("wrong bytes")
	}
	if len(waits) != 1 {
		t.Fatalf("waits %v; want one", waits)
	}

	// Two accounts down: nothing to wait for.
	waits = nil
	id, _ = f.put(4, 2000)
	f.holder(id, 0).FailNext(memory.OpGet, 1, down(unavailable))
	f.holder(id, 1).FailNext(memory.OpGet, 1, down(unavailable))
	if _, err := f.store.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrUnavailable) || len(waits) != 0 {
		t.Fatalf("two accounts down: %v after waits %v; want unavailable at once", err, waits)
	}

	// One refused, two down: even answered, the refused shard is not enough.
	id, _ = f.put(5, 2000)
	f.holder(id, 0).FailNext(memory.OpGet, 1, refused)
	f.holder(id, 1).FailNext(memory.OpGet, 1, down(unavailable))
	f.holder(id, 2).FailNext(memory.OpGet, 1, down(unavailable))
	if _, err := f.store.Get(ctx, id, 0, -1); !errors.Is(err, blockstore.ErrUnavailable) || len(waits) != 0 {
		t.Fatalf("one refused, two down: %v after waits %v; want unavailable at once", err, waits)
	}

	// Refused throughout: the read gives up before its waits pass 30 s.
	id, _ = f.put(6, 2000)
	f.holder(id, 0).FailNext(memory.OpGet, 1000, refused)
	f.holder(id, 1).FailNext(memory.OpGet, 1000, refused)
	_, err := f.store.Get(ctx, id, 0, -1)
	if !errors.Is(err, blockstore.ErrUnavailable) || !errors.Is(err, backend.ErrThrottled) {
		t.Fatalf("refused throughout: %v; want unavailable, throttled", err)
	}
	var sum time.Duration
	for _, w := range waits {
		sum += w
	}
	if sum > 30*time.Second || sum < 22*time.Second {
		t.Fatalf("refused throughout: waited %v in all (%v); want 22-30 s", sum, waits)
	}
}
