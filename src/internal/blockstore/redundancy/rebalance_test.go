package redundancy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

// traffic counts what each backend moved, as the daemon's daily counter
// does.
type traffic struct {
	mu   sync.Mutex
	byte map[string]*[4]int64 // up, down, upkeep up, upkeep down
}

func newTraffic() *traffic { return &traffic{byte: map[string]*[4]int64{}} }

func (t *traffic) TodayBytes(name string) (up, down, upkeepUp, upkeepDown int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.byte[name]; c != nil {
		return c[0], c[1], c[2], c[3]
	}
	return 0, 0, 0, 0
}

func (t *traffic) add(name string, up bool, n int64, upkeep bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.byte[name]
	if c == nil {
		c = &[4]int64{}
		t.byte[name] = c
	}
	i := 1
	if up {
		i = 0
	}
	c[i] += n
	if upkeep {
		c[i+2] += n
	}
}

// counted reports a backend's traffic to t.
type counted struct {
	backend.Backend
	t *traffic
}

func (c counted) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	err := c.Backend.Put(ctx, id, data)
	if err == nil {
		c.t.add(c.Name(), true, int64(len(data)), backend.IsUpkeep(ctx))
	}
	return err
}

func (c counted) Get(ctx context.Context, id backend.ObjectID, off, n int64) ([]byte, error) {
	data, err := c.Backend.Get(ctx, id, off, n)
	if err == nil {
		c.t.add(c.Name(), false, int64(len(data)), backend.IsUpkeep(ctx))
	}
	return data, err
}

func (c counted) Usage(ctx context.Context) (backend.Usage, error) {
	u, ok, err := backend.UsageOf(ctx, c.Backend)
	if !ok && err == nil {
		return u, backend.ErrNotSupported
	}
	return u, err
}

func withTraffic(t *traffic) fixtureOpt {
	return func(o *Options) {
		for i, b := range o.Backends {
			o.Backends[i] = counted{b, t}
		}
		o.Traffic = t
	}
}

func withLimits(l map[string]Limits) fixtureOpt  { return func(o *Options) { o.Limits = l } }
func withAuto(names ...string) fixtureOpt        { return func(o *Options) { o.AutoRebalance = names } }
func withReserve(r func(int64) int64) fixtureOpt { return func(o *Options) { o.Reserve = r } }
func withMinGain(n int64) fixtureOpt             { return func(o *Options) { o.RebalanceMinGain = n } }

func near64(got, want, by int64) bool { return got >= want-by && got <= want+by }

// newBackendPool writes 80 blocks to three backends under quotas of 200 KB,
// then opens the store with a fourth, empty one: 1000-byte shards, 80 KB on
// each of the first three.
func newBackendPool(t *testing.T, opts ...fixtureOpt) (*fixture, []written, []*memory.Backend) {
	t.Helper()
	ms := mems(4)
	pl := NewMemoryPlacements()
	f3 := newFixture(t, ms[:3], []Profile{rs21}, withPlacements(pl), withQuotas(map[string]int64{"b0": 200_000, "b1": 200_000, "b2": 200_000}))
	blocks := f3.putMany(80, 2000, 1)
	quotas := map[string]int64{"b0": 200_000, "b1": 200_000, "b2": 200_000, "b3": 200_000}
	f := newFixture(t, ms, []Profile{rs21}, append([]fixtureOpt{withPlacements(pl), withQuotas(quotas)}, opts...)...)
	return f, blocks, ms
}

// TestRebalanceFillsANewBackend: every backend is left with the same free
// space, as the estimate said, and nothing is lost on the way.
func TestRebalanceFillsANewBackend(t *testing.T) {
	f, blocks, ms := newBackendPool(t)
	bal, err := f.store.Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 240 KB over four backends of 200 KB: 60 KB each, 140 KB free each.
	for _, b := range bal.Backends {
		if b.Target != 60_000 || b.Capacity != 200_000 {
			t.Fatalf("balance = %+v", bal.Backends)
		}
	}
	// Room for data now: 120 KB free on three, 200 KB on the fourth, of
	// which no more than a third of all free space is any use.
	if bal.ToMove != 60_000 || bal.Profile != "standard" || bal.Profiles[0].Room != 360_000 ||
		!near64(bal.Profiles[0].After, 373_333, 1) || bal.Gain(false) == 0 || bal.Days != 0 {
		t.Fatalf("balance = %+v", bal)
	}

	rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Stopped != StoppedBalanced || rep.BytesMoved != 60_000 || rep.Moved != 60 || rep.Skipped != 0 {
		t.Fatalf("rebalance = %+v", rep)
	}
	for _, m := range ms {
		if m.UsedBytes() != 60_000 {
			t.Errorf("%s holds %d bytes, want 60000", m.Name(), m.UsedBytes())
		}
	}
	f.verifyAll(blocks, rs21)
	if got := f.store.Stats().ShardsMoved; got != uint64(rep.Moved) {
		t.Fatalf("ShardsMoved %d, report %d", got, rep.Moved)
	}
	st := f.store.RebalanceState()
	if st.Running || st.Auto || st.ToMove != 60_000 || st.Moved != 60_000 || st.Stopped != StoppedBalanced || st.Finished.IsZero() {
		t.Fatalf("state = %+v", st)
	}
	after, _ := f.store.Balance(ctx)
	if after.ToMove != 0 || after.Gain(false) != 0 || !near64(after.Profiles[0].Room, 373_333, 1) {
		t.Fatalf("balance after = %+v", after)
	}
	if rep, _ := f.store.Rebalance(ctx, RebalanceOptions{}); rep.Moved != 0 || rep.Stopped != StoppedBalanced {
		t.Fatalf("a balanced pool moved: %+v", rep)
	}
}

// TestRebalanceMovesNothingForNoRoom: an empty account holding no more than
// a third of all free space wastes none of it; evening out free space then
// would move data for no room, so nothing moves.
func TestRebalanceMovesNothingForNoRoom(t *testing.T) {
	ms := mems(4)
	pl := NewMemoryPlacements()
	f3 := newFixture(t, ms[:3], []Profile{rs21}, withPlacements(pl), withQuotas(map[string]int64{"b0": 200_000, "b1": 200_000, "b2": 200_000}))
	f3.putMany(40, 2000, 1) // 40 KB on each of three
	f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl),
		withQuotas(map[string]int64{"b0": 200_000, "b1": 200_000, "b2": 200_000, "b3": 200_000}))
	bal, _ := f.store.Balance(ctx)
	if bal.ToMove == 0 || bal.Gain(false) != 0 {
		t.Fatalf("balance = %+v", bal)
	}
	rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
	if err != nil || rep.Moved != 0 || rep.Stopped != StoppedBalanced || ms[3].UsedBytes() != 0 {
		t.Fatalf("rebalance = %+v, %v", rep, err)
	}
	if st := f.store.RebalanceState(); st.Running || st.Stopped != StoppedBalanced || st.Moved != 0 {
		t.Fatalf("state = %+v", st)
	}
}

// TestRebalanceAfterTheOwnerFreesSpace: an account that was nearly full of
// its owner's files when the data went in, and is not any more, gets the
// pool's data back -- one shard per block at most.
func TestRebalanceAfterTheOwnerFreesSpace(t *testing.T) {
	ms := mems(4)
	ms[0].SetCapacity(1_000_000)
	ms[0].SetForeignUsage(970_000)
	for _, m := range ms[1:] {
		m.SetCapacity(150_000)
	}
	f := newFixture(t, ms, []Profile{rs21})
	blocks := f.putMany(60, 2000, 1)
	ms[0].SetForeignUsage(0)
	if err := f.store.RefreshUsage(ctx); err != nil {
		t.Fatal(err)
	}
	bal, _ := f.store.Balance(ctx)
	want := bal.Profiles[0].After
	// b0 took at most 30 KB while full of its owner's files; it can hold
	// 60 KB, a shard of every block, and is set to hold 99% of that.
	if bal.Gain(false) < 25_000 || bal.Backends[0].Target != 59_400 {
		t.Fatalf("balance = %+v", bal)
	}
	rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
	if err != nil || rep.Stopped != StoppedBalanced || !near64(rep.BytesMoved, bal.ToMove, 1000) {
		t.Fatalf("rebalance = %+v, %v; estimate %d", rep, err, bal.ToMove)
	}
	if got := ms[0].UsedBytes(); got < 59_000 || got > 60_000 {
		t.Fatalf("b0 holds %d, want a shard of 99%% of the blocks", got)
	}
	f.verifyAll(blocks, rs21)
	if room, _ := f.store.FreeSpace("standard"); !near64(room, want, 2000) {
		t.Fatalf("room after = %d, estimate %d", room, want)
	}
}

// TestRebalanceStopsAtDailyLimits: a manual run stops at 90% of a daily
// limit, an automatic one at a quarter, counting what moved today.
func TestRebalanceStopsAtDailyLimits(t *testing.T) {
	tr := newTraffic()
	f, blocks, _ := newBackendPool(t, withTraffic(tr), withLimits(map[string]Limits{"b3": {Upload: 20_000}, "b0": {Download: 5_000}}))
	bal, _ := f.store.Balance(ctx)
	if bal.Days != 5 { // 18 KB a day into b3, 60 KB to go; 4.5 KB a day out of b0, 20 KB to go
		t.Fatalf("days = %d", bal.Days)
	}
	rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
	if err != nil || rep.Stopped != StoppedLimits || rep.BytesMoved != 18_000 {
		t.Fatalf("rebalance = %+v, %v", rep, err)
	}
	if up, _, upkeep, _ := tr.TodayBytes("b3"); up != 18_000 || upkeep != 18_000 {
		t.Fatalf("b3 took %d today (%d upkeep)", up, upkeep)
	}
	if _, down, _, _ := tr.TodayBytes("b0"); down != 4_000 {
		t.Fatalf("b0 gave %d today, its budget is 4500", down)
	}
	f.verifyAll(blocks, rs21)

	// Automatic rebalancing spends at most a quarter of a limit on upkeep,
	// counting what moved today: 5 KB into b3, of which 3 KB went already.
	tr = newTraffic()
	tr.add("b3", true, 3_000, true)
	f, blocks, _ = newBackendPool(t, withTraffic(tr), withLimits(map[string]Limits{"b3": {Upload: 20_000}}), withAuto("b0", "b3"))
	rep, err = f.store.Rebalance(ctx, RebalanceOptions{Auto: true})
	if err != nil || rep.Stopped != StoppedLimits || rep.BytesMoved != 2_000 {
		t.Fatalf("automatic rebalance = %+v, %v", rep, err)
	}
	if err := f.store.SetLimits("b3", Limits{Upload: 100_000}); err != nil {
		t.Fatal(err)
	}
	rep, err = f.store.Rebalance(ctx, RebalanceOptions{Auto: true})
	if err != nil || rep.Stopped != StoppedLimits || rep.BytesMoved != 20_000 {
		t.Fatalf("automatic rebalance under a larger limit = %+v, %v", rep, err)
	}
	f.verifyAll(blocks, rs21)
}

// TestRebalanceFinishesTheLastBlocks: the pool suite's steps at a small
// scale -- an account added, more data, an account grown -- for five ways
// of placing the blocks. Near the end the blocks a backend lacks are held
// only by backends at their target; every run still finishes, balanced,
// each backend within a shard of its target, moving at most 5% more than
// the estimate -- a block moved through a backend at its target moves
// twice -- and the estimate has nothing left to move.
func TestRebalanceFinishesTheLastBlocks(t *testing.T) {
	for seed := uint64(1); seed <= 5; seed++ {
		ms := mems(5)
		pl := NewMemoryPlacements()
		small := map[string]int64{"b0": 400_000, "b1": 400_000, "b2": 400_000, "b3": 400_000}
		newFixture(t, ms[:4], []Profile{rs21}, withPlacements(pl), withQuotas(small)).putMany(200, 2000, seed*10_000)
		run := func(what string, quotas map[string]int64) *fixture {
			t.Helper()
			f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl), withQuotas(quotas))
			bal, _ := f.store.Balance(ctx)
			rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
			if err != nil || rep.Stopped != StoppedBalanced || rep.BytesMoved > bal.ToMove+bal.ToMove/20 {
				t.Fatalf("seed %d, %s: rebalance = %+v, %v; estimate %d", seed, what, rep, err, bal.ToMove)
			}
			after, _ := f.store.Balance(ctx)
			if after.ToMove != 0 || after.Gain(false) != 0 {
				t.Fatalf("seed %d, %s: after the run the estimate still moves %d for %d of room", seed, what, after.ToMove, after.Gain(false))
			}
			for _, b := range after.Backends {
				if d := b.Stored - b.Target; d > 1000 || -d > 1000 {
					t.Fatalf("seed %d, %s: %+v is more than a shard from its target", seed, what, b)
				}
			}
			return f
		}
		added := map[string]int64{"b0": 400_000, "b1": 400_000, "b2": 400_000, "b3": 400_000, "b4": 1_200_000}
		f := run("added", added)
		blocks := f.putMany(100, 2000, seed*10_000+1000)
		grown := map[string]int64{"b0": 1_200_000, "b1": 400_000, "b2": 400_000, "b3": 400_000, "b4": 1_200_000}
		run("grown", grown).verifyAll(blocks, rs21)
	}
}

// TestRebalanceRelaysTheLastShard: the pool suite's first scenario at its
// shape -- four backends half full of 512 blocks, a large one added -- for
// 25 ways of placing them. In about one in eight, the last blocks the new
// backend lacks are held only by backends a little under their target, and
// the one over its target holds none of them: it gives a shard to a backend
// under its target, which gives the new one a block it lacks. Every run
// finishes balanced, each backend within a shard of its target, having
// moved at most a few shards more than the estimate.
func TestRebalanceRelaysTheLastShard(t *testing.T) {
	for seed := uint64(1); seed <= 25; seed++ {
		ms := mems(5)
		pl := NewMemoryPlacements()
		four := map[string]int64{"b0": 768_000, "b1": 768_000, "b2": 768_000, "b3": 768_000}
		blocks := newFixture(t, ms[:4], []Profile{rs21}, withPlacements(pl), withQuotas(four)).putMany(512, 2000, seed*100_000)
		five := map[string]int64{"b0": 768_000, "b1": 768_000, "b2": 768_000, "b3": 768_000, "b4": 3_840_000}
		f := newFixture(t, ms, []Profile{rs21}, withPlacements(pl), withQuotas(five))
		bal, _ := f.store.Balance(ctx)
		rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
		if err != nil || rep.Stopped != StoppedBalanced || rep.BytesMoved > bal.ToMove+6_000 {
			t.Fatalf("seed %d: rebalance = %+v, %v; estimate %d", seed, rep, err, bal.ToMove)
		}
		after, _ := f.store.Balance(ctx)
		if after.ToMove != 0 || after.Gain(false) != 0 {
			t.Fatalf("seed %d: after the run the estimate still moves %d for %d of room", seed, after.ToMove, after.Gain(false))
		}
		for _, b := range after.Backends {
			if d := b.Stored - b.Target; d > 1000 || -d > 1000 {
				t.Fatalf("seed %d: %+v is more than a shard from its target", seed, b)
			}
		}
		f.verifyAll(blocks, rs21)
	}
}

// TestRebalanceStopsWithLessThanAShardLeft: a day's budget that ends part
// way through a shard is spent: the run stops for the day, or waits for the
// next, rather than trying every shard and ending stuck.
func TestRebalanceStopsWithLessThanAShardLeft(t *testing.T) {
	tr := newTraffic()
	// 90% of 19.5 KB: 17 shards of 1000 bytes, and 550 bytes left.
	f, blocks, _ := newBackendPool(t, withTraffic(tr), withLimits(map[string]Limits{"b3": {Upload: 19_500}}))
	rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
	if err != nil || rep.Stopped != StoppedLimits || rep.BytesMoved != 17_000 || rep.Skipped != 0 {
		t.Fatalf("rebalance = %+v, %v", rep, err)
	}
	f.verifyAll(blocks, rs21)
}

// TestAutoRebalanceMovesOnlyBetweenTickedBackends: automatic rebalancing
// leaves the others alone, and starts only when it would add enough room.
func TestAutoRebalanceMovesOnlyBetweenTickedBackends(t *testing.T) {
	f, blocks, ms := newBackendPool(t, withAuto("b0", "b3"), withMinGain(1_000_000))
	if err := f.store.AutoRebalance(ctx); err != nil {
		t.Fatal(err)
	}
	if st := f.store.RebalanceState(); !st.Started.IsZero() {
		t.Fatalf("it ran for less than its minimum gain: %+v", st)
	}
	f.store.minGain = 1
	bal, _ := f.store.Balance(ctx)
	if bal.AutoToMove != 40_000 || bal.Backends[1].AutoTarget != 80_000 || bal.Backends[3].AutoTarget != 40_000 || bal.Gain(true) == 0 {
		t.Fatalf("balance = %+v", bal)
	}
	if err := f.store.AutoRebalance(ctx); err != nil {
		t.Fatal(err)
	}
	if st := f.store.RebalanceState(); !st.Auto || st.Moved != 40_000 || st.Stopped != StoppedBalanced {
		t.Fatalf("state = %+v", st)
	}
	for i, want := range []int64{40_000, 80_000, 80_000, 40_000} {
		if got := ms[i].UsedBytes(); got != want {
			t.Errorf("b%d holds %d, want %d", i, got, want)
		}
	}
	f.verifyAll(blocks, rs21)
}

// TestManualRebalanceTakesOver: a manual run stops a running automatic one
// and goes on in its place; an automatic one never interrupts a manual one.
// TestTickingABackendAsksForACheck: ticking a backend for automatic
// rebalancing, or changing its daily limits, asks for a check at once;
// settings that stay as they were, and unticking, do not.
func TestTickingABackendAsksForACheck(t *testing.T) {
	f, _, _ := newBackendPool(t)
	asked := func() bool {
		select {
		case <-f.store.AutoRebalanceChecks():
			return true
		default:
			return false
		}
	}
	for _, step := range []struct {
		what string
		do   func() error
		want bool
	}{
		{"nothing", func() error { return nil }, false},
		{"ticking b3", func() error { return f.store.SetAutoRebalance("b3", true) }, true},
		{"ticking b3 again", func() error { return f.store.SetAutoRebalance("b3", true) }, false},
		{"b0's limits as they were", func() error { return f.store.SetLimits("b0", Limits{}) }, false},
		{"a limit for b0", func() error { return f.store.SetLimits("b0", Limits{Upload: 1000}) }, true},
		{"unticking b3", func() error { return f.store.SetAutoRebalance("b3", false) }, false},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.what, err)
		}
		if got := asked(); got != step.want {
			t.Errorf("%s: asked for a check %v, want %v", step.what, got, step.want)
		}
	}
	// Asking twice before the check is one check.
	f.store.SetAutoRebalance("b1", true)
	f.store.SetAutoRebalance("b2", true)
	if !asked() || asked() {
		t.Error("two asks before a check are not one check")
	}
}

func TestManualRebalanceTakesOver(t *testing.T) {
	f, blocks, ms := newBackendPool(t, withAuto("b0", "b1", "b2", "b3"))
	ms[3].SetLatency(20 * time.Millisecond)
	autoDone := make(chan error, 1)
	go func() {
		_, err := f.store.Rebalance(ctx, RebalanceOptions{Auto: true})
		autoDone <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for st := f.store.RebalanceState(); !st.Running || st.Moved == 0; st = f.store.RebalanceState() {
		if time.Now().After(deadline) {
			t.Fatal("the automatic run never got going")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ms[3].SetLatency(0)
	rep, err := f.store.Rebalance(ctx, RebalanceOptions{})
	if err != nil || rep.Stopped != StoppedBalanced {
		t.Fatalf("manual = %+v, %v", rep, err)
	}
	if err := <-autoDone; err != nil {
		t.Fatalf("the automatic run, taken over: %v", err)
	}
	if st := f.store.RebalanceState(); st.Auto || st.Stopped != StoppedBalanced {
		t.Fatalf("state = %+v", st)
	}
	f.verifyAll(blocks, rs21)

	// Stopping a run ends it at the next shard, without an error.
	f, _, ms = newBackendPool(t)
	ms[3].SetLatency(20 * time.Millisecond)
	done := make(chan RebalanceReport, 1)
	go func() {
		rep, _ := f.store.Rebalance(ctx, RebalanceOptions{})
		done <- rep
	}()
	for st := f.store.RebalanceState(); !st.Running; st = f.store.RebalanceState() {
		time.Sleep(time.Millisecond)
	}
	if _, err := f.store.Rebalance(ctx, RebalanceOptions{Auto: true}); !errors.Is(err, ErrRebalanceRunning) {
		t.Fatalf("an automatic run beside a manual one: %v", err)
	}
	f.store.StopRebalance()
	if rep := <-done; rep.Stopped != StoppedCanceled {
		t.Fatalf("stopped run = %+v", rep)
	}
}

// TestDailyUploadLimitRestsABackend (ADR-0037, ADR-0065): a backend that
// moved its daily upload limit rests until the next UTC day, and placement
// leaves it out. With no other failure domain for its shard, a write fails,
// saying why and uploading nothing, rather than store the block with less
// protection; once the backend takes shards again, writes store every
// shard. With a spare, the spare takes it.
func TestDailyUploadLimitRestsABackend(t *testing.T) {
	tr := newTraffic()
	f := newFixture(t, mems(3), []Profile{rs21}, withTraffic(tr), withLimits(map[string]Limits{"b2": {Upload: 3000}}))
	for i := range 3 {
		f.put(uint64(i), 2000)
	}
	if up, _, _, _ := tr.TodayBytes("b2"); up != 3000 {
		t.Fatalf("test setup: b2 took %d", up)
	}
	var before [3]int
	for i, m := range f.mems {
		before[i] = m.Calls(memory.OpPut)
	}
	id, data := blockstoretest.NewBlock(99, 2000)
	err := f.store.Put(ctx, id, data)
	if !errors.Is(err, blockstore.ErrUnavailable) || !strings.Contains(err.Error(), "b2 rests until") {
		t.Fatalf("a shard with only a resting backend to go to: %v; want the write refused, saying why", err)
	}
	for i, m := range f.mems {
		if n := m.Calls(memory.OpPut); n != before[i] {
			t.Errorf("%s asked for %d shards of a write bound to fail", m.Name(), n-before[i])
		}
	}
	if _, err := f.store.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("the refused write left a placement: %v", err)
	}
	st, _ := f.store.Status(ctx)
	if r := st.Backends[2].Rest; r == nil || r.Reason != RestDailyLimit || !r.Until.Equal(nextUTCDay(time.Now())) || st.Backends[2].Up != 3000 {
		t.Fatalf("status = %+v", st.Backends[2])
	}
	if p := st.Profiles[0]; p.WriteQuorum != 3 || p.Taking != 2 {
		t.Fatalf("profile status with b2 resting = %+v; want 2 of 3 taking shards", p)
	}

	f.store.SetLimits("b2", Limits{Upload: 10_000})
	id, data = f.put(99, 2000)
	if p := f.placement(id); p.MissingShards() != 0 || f.store.Stats().DegradedWrites != 0 {
		t.Fatalf("once b2 takes shards again: placement %+v, %d degraded writes", p, f.store.Stats().DegradedWrites)
	}
	if got := mustGet(t, f.store, id); string(got) != string(data) {
		t.Fatal("wrong bytes")
	}
	if st, _ := f.store.Status(ctx); st.Profiles[0].Taking != 3 {
		t.Fatalf("profile status = %+v; want 3 taking shards", st.Profiles[0])
	}

	// A mirror of two copies refuses a write while one rests: it never
	// stores a single copy.
	mirror := Profile{Name: "m", Scheme: SchemeReplica, Copies: 2}
	f = newFixture(t, mems(2), []Profile{mirror}, withLimits(map[string]Limits{"b0": {Upload: 1}}), withTraffic(newTraffic()))
	f.put(1, 100)
	id, data = blockstoretest.NewBlock(2, 100)
	if err := f.store.Put(ctx, id, data); !errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatalf("mirror with a copy resting: %v; want the write refused", err)
	}

	// With a third backend, the spare takes the resting one's copy.
	tr = newTraffic()
	f = newFixture(t, mems(3), []Profile{mirror}, withLimits(map[string]Limits{"b0": {Upload: 1}}), withTraffic(tr))
	seed := uint64(0)
	for up, _, _, _ := tr.TodayBytes("b0"); up == 0; up, _, _, _ = tr.TodayBytes("b0") {
		if seed++; seed > 100 {
			t.Fatal("test setup: b0 never chosen")
		}
		f.put(seed, 100)
	}
	asked := f.mems[0].Calls(memory.OpPut)
	for range 10 {
		seed++
		id, _ := f.put(seed, 100)
		if p := f.placement(id); p.MissingShards() != 0 {
			t.Fatalf("a spare could take the resting copy: placement %+v", p)
		}
	}
	if n := f.mems[0].Calls(memory.OpPut); n != asked || f.store.Stats().DegradedWrites != 0 {
		t.Fatalf("b0 resting asked for %d copies; %d degraded writes", n-asked, f.store.Stats().DegradedWrites)
	}
}

// TestRefusedUploadsRestABackend: a backend that refuses uploads for rate
// rests for 30 seconds, doubling with each refusal in a row, until one is
// accepted.
func TestRefusedUploadsRestABackend(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, mems(4), []Profile{rs21}, withClock(clk))
	refused := fmt.Errorf("User rate limit exceeded: %w", backend.ErrThrottled)
	f.store.uploaded("b3", refused)
	if r, ok := f.store.uploadRest("b3"); !ok || r.Reason != RestRefusing || !r.Until.Equal(clk.now().Add(30*time.Second)) {
		t.Fatalf("rest = %+v %v", r, ok)
	}
	for i := range 10 {
		f.put(uint64(i), 2000)
	}
	if n := f.mems[3].Calls(memory.OpPut); n != 0 {
		t.Fatalf("a refusing backend was asked for %d shards", n)
	}
	clk.advance(31 * time.Second)
	if _, ok := f.store.uploadRest("b3"); ok {
		t.Fatal("still resting after 30 seconds")
	}
	f.store.uploaded("b3", refused)
	f.store.uploaded("b3", refused)
	if r, _ := f.store.uploadRest("b3"); !r.Until.Equal(clk.now().Add(time.Minute * 2)) {
		t.Fatalf("third refusal rests until %v", r.Until)
	}
	for range 20 {
		f.store.uploaded("b3", refused)
	}
	if r, _ := f.store.uploadRest("b3"); !r.Until.Equal(clk.now().Add(time.Hour)) {
		t.Fatalf("rests capped at an hour, not %v", r.Until.Sub(clk.now()))
	}
	f.store.uploaded("b3", nil)
	if _, ok := f.store.uploadRest("b3"); ok {
		t.Fatal("an accepted upload left the rest")
	}
	f.store.uploaded("b2", errors.New("disk on fire"))
	if _, ok := f.store.uploadRest("b2"); ok {
		t.Fatal("a failure other than refusal rested the backend")
	}
}

// TestRefusedForRateWithNowhereElse (ADR-0041, ADR-0065): a shard refused
// for rate with no other failure domain to go to waits for its account's
// rest to end -- 30 seconds -- and is written then: the block is stored
// whole, never with less protection. Refused again, the rest is longer than
// a write waits, and the write fails, leaving nothing stored. An account
// down, not refusing, fails the write at once.
func TestRefusedForRateWithNowhereElse(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	f := newFixture(t, mems(3), []Profile{rs21}, withClock(clk))
	var waits []time.Duration
	f.store.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		clk.advance(d)
		return nil
	}
	refused := fmt.Errorf("User rate limit exceeded: %w", backend.ErrThrottled)
	f.mems[2].FailNext(memory.OpPut, 1, refused)
	id, data := f.put(1, 2000)
	p := f.placement(id)
	if p.MissingShards() != 0 || f.store.Stats().DegradedWrites != 0 {
		t.Fatalf("a shard refused for rate, nowhere else to go: placement %+v, %d degraded writes", p, f.store.Stats().DegradedWrites)
	}
	if p.shardOn("b2") < 0 {
		t.Fatalf("the refused shard went elsewhere: %+v", p)
	}
	if len(waits) != 1 || waits[0] != 30*time.Second {
		t.Fatalf("waits = %v; want one, of 30s", waits)
	}
	if got := mustGet(t, f.store, id); string(got) != string(data) {
		t.Fatal("wrong bytes")
	}

	// Refused twice in a row: the second rest, a minute, is longer than a
	// write waits.
	waits = nil
	f.mems[2].FailNext(memory.OpPut, 2, refused)
	id, data = blockstoretest.NewBlock(2, 2000)
	err := f.store.Put(ctx, id, data)
	if !errors.Is(err, blockstore.ErrUnavailable) || !errors.Is(err, backend.ErrThrottled) {
		t.Fatalf("refused again after the wait: %v; want the write refused", err)
	}
	if len(waits) != 1 {
		t.Fatalf("waits = %v; want one", waits)
	}
	if _, err := f.store.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("the refused write left a placement: %v", err)
	}
	if n := f.store.Stats().DegradedWrites; n != 0 {
		t.Fatalf("%d degraded writes", n)
	}

	// An account that fails otherwise does not rest: no wait, and the
	// write fails.
	clk.advance(time.Hour)
	waits = nil
	f.mems[2].FailNext(memory.OpPut, 1, fmt.Errorf("down: %w", backend.ErrUnavailable))
	id, data = blockstoretest.NewBlock(3, 2000)
	if err := f.store.Put(ctx, id, data); !errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatalf("a shard's account down, nowhere else to go: %v; want the write refused", err)
	}
	if len(waits) != 0 {
		t.Fatalf("waited %v for an account that is down", waits)
	}
}

// TestDownloadLimitReadsOthersFirst: shards on a backend that moved its
// daily download limit are read last.
func TestDownloadLimitReadsOthersFirst(t *testing.T) {
	tr := newTraffic()
	f := newFixture(t, mems(3), []Profile{rs21}, withTraffic(tr))
	id, data := f.put(1, 2000)
	first := f.holder(id, 0)
	f.store.SetLimits(first.Name(), Limits{Download: 500})
	tr.add(first.Name(), false, 500, false)
	f.resetStats()
	if got := mustGet(t, f.store, id); string(got) != string(data) {
		t.Fatal("wrong bytes")
	}
	if n := first.Calls(memory.OpGet); n != 0 {
		t.Fatalf("read %d times from a backend past its download limit", n)
	}
	if st, _ := f.store.Status(ctx); !st.Backends[0].DownloadResting && !st.Backends[1].DownloadResting && !st.Backends[2].DownloadResting {
		t.Fatal("status shows no backend past its download limit")
	}
}

// TestReserveKeepsRoomForTheOwner: the pool leaves the reserve free.
func TestReserveKeepsRoomForTheOwner(t *testing.T) {
	ms := mems(3)
	for _, m := range ms {
		m.SetCapacity(100_000)
	}
	ms[0].SetForeignUsage(30_000)
	f := newFixture(t, ms, []Profile{rs21}, withReserve(func(total int64) int64 { return total / 10 }))
	st, _ := f.store.Status(ctx)
	if b := st.Backends[0]; b.Reserve != 10_000 || b.Available != 60_000 {
		t.Fatalf("b0 = %+v", b)
	}
	if room, _ := f.store.FreeSpace("standard"); room != 120_000 { // 60 KB on the smallest, two data shards
		t.Fatalf("room = %d", room)
	}
}

// TestLevel: the targets even out free space among the backends taking
// part, up to one shard of every block each.
func TestLevel(t *testing.T) {
	all := func(BalanceBackend) bool { return true }
	for _, c := range []struct {
		name   string
		bs     []BalanceBackend
		stripe int64
		in     func(BalanceBackend) bool
		want   []int64
	}{
		{"even", []BalanceBackend{{Capacity: 100, Stored: 40}, {Capacity: 100, Stored: 40}, {Capacity: 100, Stored: 40}, {Capacity: 100}}, 40, all, []int64{30, 30, 30, 30}},
		{"a small one empties", []BalanceBackend{{Capacity: 30, Stored: 20}, {Capacity: 200, Stored: 20}, {Capacity: 200, Stored: 20}}, 30, all, []int64{0, 30, 30}},
		{"one per stripe", []BalanceBackend{{Capacity: 1000, Stored: 10}, {Capacity: 150, Stored: 50}, {Capacity: 150, Stored: 60}}, 60, all, []int64{60, 30, 30}},
		{"no limit known takes a full share", []BalanceBackend{{Capacity: -1}, {Capacity: 100, Stored: 50}, {Capacity: 100, Stored: 50}}, 50, all, []int64{50, 25, 25}},
		{"none known", []BalanceBackend{{Capacity: -1, Stored: 5}, {Capacity: -1, Stored: 1}}, 5, all, []int64{5, 1}},
		{"only those in", []BalanceBackend{{Capacity: 100, Stored: 80, Auto: true}, {Capacity: 100, Stored: 80}, {Capacity: 100, Auto: true}}, 80,
			func(b BalanceBackend) bool { return b.Auto }, []int64{40, 80, 40}},
		{"one alone", []BalanceBackend{{Capacity: 100, Stored: 80, Auto: true}, {Capacity: 100}}, 80,
			func(b BalanceBackend) bool { return b.Auto }, []int64{80, 0}},
	} {
		got := level(c.bs, c.stripe, c.in)
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: level = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestPausedRebalanceGoesOnWhenALimitRises: a run waiting for the next UTC
// day looks again as soon as a backend's limits change.
func TestPausedRebalanceGoesOnWhenALimitRises(t *testing.T) {
	tr := newTraffic()
	f, blocks, ms := newBackendPool(t, withTraffic(tr), withLimits(map[string]Limits{"b3": {Upload: 10_000}}))
	done := make(chan RebalanceReport, 1)
	go func() {
		rep, _ := f.store.Rebalance(ctx, RebalanceOptions{WaitForLimits: true})
		done <- rep
	}()
	deadline := time.Now().Add(5 * time.Second)
	for st := f.store.RebalanceState(); st.PausedUntil.IsZero(); st = f.store.RebalanceState() {
		if time.Now().After(deadline) {
			t.Fatalf("never paused: %+v", st)
		}
		time.Sleep(time.Millisecond)
	}
	if st := f.store.RebalanceState(); !st.Running || st.Moved != 9_000 || !st.PausedUntil.Equal(nextUTCDay(time.Now())) {
		t.Fatalf("paused state = %+v", st)
	}
	f.store.SetLimits("b3", Limits{})
	rep := <-done
	if rep.Stopped != StoppedBalanced || rep.BytesMoved != 60_000 || ms[3].UsedBytes() != 60_000 {
		t.Fatalf("after the limit went = %+v, b3 holds %d", rep, ms[3].UsedBytes())
	}
	if st := f.store.RebalanceState(); st.Running || !st.PausedUntil.IsZero() {
		t.Fatalf("state = %+v", st)
	}
	f.verifyAll(blocks, rs21)
}
