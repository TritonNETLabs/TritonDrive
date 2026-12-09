package redundancy

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

var ctx = context.Background()

const testPool = "testpool"

var (
	replica3 = Profile{Name: "mirror", Scheme: SchemeReplica, Copies: 3}
	rs21     = Profile{Name: "standard", Scheme: SchemeReedSolomon, DataShards: 2, ParityShards: 1}
	rs42     = Profile{Name: "archive", Scheme: SchemeReedSolomon, DataShards: 4, ParityShards: 2}
)

// mems returns n mock providers, each in its own failure domain p0..p(n-1).
func mems(n int) []*memory.Backend {
	out := make([]*memory.Backend, n)
	for i := range out {
		out[i] = memory.New(fmt.Sprintf("b%d", i), fmt.Sprintf("p%d", i))
	}
	return out
}

func asBackends(ms []*memory.Backend) []backend.Backend {
	out := make([]backend.Backend, len(ms))
	for i, m := range ms {
		out[i] = m
	}
	return out
}

// fixture is a Store over mock providers, with handles to inspect them.
type fixture struct {
	t      *testing.T
	store  *Store
	mems   []*memory.Backend
	byName map[string]*memory.Backend
	pl     PlacementStore
}

type fixtureOpt func(*Options)

func withPlacements(p PlacementStore) fixtureOpt { return func(o *Options) { o.Placements = p } }
func withQuotas(q map[string]int64) fixtureOpt   { return func(o *Options) { o.Quotas = q } }
func withDraining(names ...string) fixtureOpt    { return func(o *Options) { o.Draining = names } }
func withDefault(name string) fixtureOpt         { return func(o *Options) { o.DefaultProfile = name } }
func withVerifyRanges() fixtureOpt               { return func(o *Options) { o.VerifyRangeReads = true } }

func newFixture(t *testing.T, ms []*memory.Backend, profiles []Profile, opts ...fixtureOpt) *fixture {
	t.Helper()
	o := Options{
		PoolID:     testPool,
		Backends:   asBackends(ms),
		Profiles:   profiles,
		Placements: NewMemoryPlacements(),
	}
	for _, opt := range opts {
		opt(&o)
	}
	s, err := New(ctx, o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f := &fixture{t: t, store: s, mems: ms, byName: map[string]*memory.Backend{}, pl: o.Placements}
	for _, m := range ms {
		f.byName[m.Name()] = m
	}
	return f
}

func sqlitePlacements(t *testing.T) *SQLitePlacements {
	t.Helper()
	p, err := OpenSQLitePlacements(ctx, filepath.Join(t.TempDir(), "placements.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func (f *fixture) put(seed uint64, size int) (blockstore.BlockID, []byte) {
	f.t.Helper()
	id, data := blockstoretest.NewBlock(seed, size)
	if err := f.store.Put(ctx, id, data); err != nil {
		f.t.Fatalf("Put: %v", err)
	}
	return id, data
}

func (f *fixture) placement(id blockstore.BlockID) Placement {
	f.t.Helper()
	p, err := f.store.Placement(ctx, id)
	if err != nil {
		f.t.Fatalf("Placement(%s): %v", id, err)
	}
	return p
}

// holder returns the mock provider holding shard idx of block id.
func (f *fixture) holder(id blockstore.BlockID, idx int) *memory.Backend {
	f.t.Helper()
	l := f.placement(id).Shards[idx]
	if l.Missing {
		f.t.Fatalf("shard %d of %s is missing", idx, id)
	}
	return f.byName[l.BackendName]
}

func (f *fixture) totalGets() int {
	n := 0
	for _, m := range f.mems {
		n += m.Calls(memory.OpGet)
	}
	return n
}

func (f *fixture) totalBytesRead() int64 {
	var n int64
	for _, m := range f.mems {
		n += m.BytesRead()
	}
	return n
}

func (f *fixture) resetStats() {
	for _, m := range f.mems {
		m.ResetStats()
	}
}

// assertSpread fails unless every stored shard of id is on a distinct
// failure domain at prof's granularity, on a configured backend.
func (f *fixture) assertSpread(id blockstore.BlockID, prof Profile) {
	f.t.Helper()
	seen := map[string]int{}
	for _, l := range f.placement(id).Shards {
		if l.Missing {
			continue
		}
		m, ok := f.byName[l.BackendName]
		if !ok {
			f.t.Fatalf("shard %d on unknown backend %q", l.Index, l.BackendName)
		}
		if !m.Has(l.ObjectID) {
			f.t.Fatalf("shard %d recorded on %s but not stored there", l.Index, l.BackendName)
		}
		key := prof.domainKey(m.Domain())
		if prev, dup := seen[key]; dup {
			f.t.Fatalf("shards %d and %d share failure domain %q", prev, l.Index, key)
		}
		seen[key] = l.Index
	}
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
