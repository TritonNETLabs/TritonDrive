package redundancy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

// stalling is a backend that, while on, takes each request and then fails
// it as no answer, after a while: what an HTTP driver does for a provider
// that stopped answering (backend.Watch).
type stalling struct {
	backend.Backend
	on    atomic.Bool
	after time.Duration
}

func (b *stalling) stall(ctx context.Context) error {
	if !b.on.Load() {
		return nil
	}
	select {
	case <-time.After(b.after):
		return fmt.Errorf("%s: %w for %s", b.Name(), backend.ErrNoAnswer, b.after)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *stalling) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	if err := b.stall(ctx); err != nil {
		return err
	}
	return b.Backend.Put(ctx, id, data)
}

func (b *stalling) Get(ctx context.Context, id backend.ObjectID, off, n int64) ([]byte, error) {
	if err := b.stall(ctx); err != nil {
		return nil, err
	}
	return b.Backend.Get(ctx, id, off, n)
}

func (b *stalling) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	if err := b.stall(ctx); err != nil {
		return backend.ObjectInfo{}, err
	}
	return b.Backend.Stat(ctx, id)
}

func (b *stalling) Usage(ctx context.Context) (backend.Usage, error) {
	if err := b.stall(ctx); err != nil {
		return backend.Usage{}, err
	}
	return b.Backend.(backend.UsageReporter).Usage(ctx)
}

// problemOf is backend name's problem as Status reports it.
func problemOf(t *testing.T, f *fixture, name string) (bool, *Problem) {
	t.Helper()
	st, err := f.store.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range st.Backends {
		if b.Name == name {
			return b.Healthy, b.Problem
		}
	}
	t.Fatalf("no backend %s", name)
	return false, nil
}

// TestHungBackendLeftBehind (ADR-0041): a backend that stops answering --
// each request fails as no answer, here after 300 ms -- costs a write one
// such wait: the shard goes to another backend, the backend counts as
// unreachable, and the writes and reads after it go elsewhere at once.
// Answering again, it is healthy.
func TestHungBackendLeftBehind(t *testing.T) {
	hung := &stalling{after: 300 * time.Millisecond}
	f := newFixture(t, mems(4), []Profile{rs21}, func(o *Options) {
		hung.Backend = o.Backends[3]
		o.Backends[3] = hung
		o.HealthCooldown = time.Hour
	})
	var ids []blockstore.BlockID
	var datas [][]byte
	for i := range 10 {
		id, data := f.put(uint64(i), 3000)
		ids, datas = append(ids, id), append(datas, data)
	}
	hung.on.Store(true)

	// Write until a shard goes to the hung backend: one wait, then the
	// shard goes elsewhere and the backend counts as unreachable.
	seed := uint64(100)
	for {
		if _, p := problemOf(t, f, hung.Name()); p != nil {
			break
		}
		seed++
		if seed > 300 {
			t.Fatal("the hung backend never chosen")
		}
		begun := time.Now()
		f.put(seed, 3000)
		if took := time.Since(begun); took > 2*time.Second {
			t.Fatalf("a write took %s with a backend hung; want about one wait", took)
		}
	}
	// Then nothing asks it again -- each request would wait 300 ms -- so
	// writes and reads go elsewhere at once.
	start := time.Now()
	for range 20 {
		seed++
		f.put(seed, 3000)
	}
	for i, id := range ids {
		if !bytes.Equal(mustGet(t, f.store, id), datas[i]) {
			t.Fatalf("block %d reads wrong", i)
		}
	}
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Errorf("20 writes and 10 reads after the hung backend was left behind took %s: it was asked again", took)
	}
	if healthy, p := problemOf(t, f, hung.Name()); healthy || p == nil || p.Kind != ProblemUnreachable {
		t.Fatalf("hung: healthy %v, problem %+v; want unreachable", healthy, p)
	}

	hung.on.Store(false)
	if err := f.store.RefreshUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if healthy, p := problemOf(t, f, hung.Name()); !healthy || p != nil {
		t.Fatalf("answering again: healthy %v, problem %+v", healthy, p)
	}
}

// TestRefusedCredentials (ADR-0041, ADR-0065): a backend whose provider
// refuses its credentials is unhealthy, says so, and takes no new shards --
// however long ago -- until a request to it succeeds. With three backends
// and three shards a block, there is nowhere else for its shard: writes
// fail, saying why and asking no backend, rather than store blocks without
// it.
func TestRefusedCredentials(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{rs21})
	refusing := f.mems[2]
	refusing.FailNext(memory.OpPut, 1, fmt.Errorf("%w: InvalidAccessKeyId", backend.ErrCredentials))
	// The first write asks it, and fails: no other backend can take that
	// shard, and the refusal is known only once it is asked.
	id, data := blockstoretest.NewBlock(1, 100)
	if err := f.store.Put(ctx, id, data); !errors.Is(err, backend.ErrCredentials) {
		t.Fatalf("the first write, refused: %v", err)
	}
	var before [3]int
	for i, m := range f.mems {
		before[i] = m.Calls(memory.OpPut)
	}
	for seed := uint64(2); seed < 52; seed++ {
		id, data := blockstoretest.NewBlock(seed, 100)
		err := f.store.Put(ctx, id, data)
		if !errors.Is(err, blockstore.ErrUnavailable) || !strings.Contains(err.Error(), refusing.Name()+" refuses its credentials") {
			t.Fatalf("a write with nowhere but a refusing backend for a shard: %v; want it refused, saying why", err)
		}
	}
	for i, m := range f.mems {
		if n := m.Calls(memory.OpPut); n != before[i] {
			t.Errorf("%s asked for %d shards of writes bound to fail", m.Name(), n-before[i])
		}
	}
	healthy, p := problemOf(t, f, refusing.Name())
	if healthy || p == nil || p.Kind != ProblemRefused {
		t.Fatalf("refusing: healthy %v, problem %+v; want refused", healthy, p)
	}
	// Signed in again: the usage refresh succeeds, it is healthy, and
	// writes store every shard.
	if err := f.store.RefreshUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if healthy, p := problemOf(t, f, refusing.Name()); !healthy || p != nil {
		t.Fatalf("signed in again: healthy %v, problem %+v", healthy, p)
	}
	id, _ = f.put(100, 100)
	if p := f.placement(id); p.MissingShards() != 0 {
		t.Fatalf("signed in again: placement %+v", p)
	}
}

// noUsage hides a backend's usage report, as S3 has none.
type noUsage struct{ backend.Backend }

// TestRefusedCredentialsWithoutUsage (ADR-0041): an account that reports no
// usage, as S3, refused, is asked for the superblock by the usage refresh --
// nothing else asks it -- and is healthy once it answers, refused while it
// still refuses.
func TestRefusedCredentialsWithoutUsage(t *testing.T) {
	ms := mems(4)
	f := newFixture(t, ms, []Profile{rs21}, func(o *Options) { o.Backends[3] = noUsage{o.Backends[3]} })
	refusing := ms[3]
	refused := fmt.Errorf("%w: InvalidAccessKeyId", backend.ErrCredentials)
	refusing.FailNext(memory.OpPut, 1, refused)
	for seed := uint64(1); refusing.Calls(memory.OpPut) == 0; seed++ {
		if seed > 200 {
			t.Fatal("the refusing backend never chosen")
		}
		f.put(seed, 100)
	}
	// Still refused: the refresh's lookup is refused too.
	refusing.FailNext(memory.OpStat, 1, refused)
	f.store.RefreshUsage(ctx)
	if healthy, p := problemOf(t, f, refusing.Name()); healthy || p == nil || p.Kind != ProblemRefused || refusing.Calls(memory.OpStat) != 1 {
		t.Fatalf("still refusing: healthy %v, problem %+v, %d lookups", healthy, p, refusing.Calls(memory.OpStat))
	}
	// The key fixed: the next refresh's lookup is answered.
	f.store.RefreshUsage(ctx)
	if healthy, p := problemOf(t, f, refusing.Name()); !healthy || p != nil {
		t.Fatalf("answering again: healthy %v, problem %+v", healthy, p)
	}
	// Healthy, it is not asked.
	f.store.RefreshUsage(ctx)
	if n := refusing.Calls(memory.OpStat); n != 2 {
		t.Fatalf("%d lookups; a healthy account reporting no usage is not asked", n)
	}
}

// TestHealthCoolingDoubles: each transient failure in a row doubles how
// long a backend is unhealthy, up to 16 times the cool-down; a success ends
// it. Refused credentials last until a success, however long.
func TestHealthCoolingDoubles(t *testing.T) {
	now := time.Unix(0, 0)
	h := newHealth(time.Minute, func() time.Time { return now })
	fail := fmt.Errorf("x: %w", backend.ErrUnavailable)
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 16} {
		h.observe("b", fail)
		now = now.Add(want*time.Minute - time.Second)
		if h.healthy("b") {
			t.Fatalf("failure %d: healthy before %d minutes", i+1, want)
		}
		now = now.Add(time.Second)
		if !h.healthy("b") {
			t.Fatalf("failure %d: unhealthy after %d minutes", i+1, want)
		}
	}
	h.observe("b", nil)
	h.observe("b", fail)
	now = now.Add(time.Minute)
	if !h.healthy("b") {
		t.Fatal("after a success the cool-down did not start again from a minute")
	}

	// Refused credentials: no cool-down ends them, a success does.
	h.observe("c", fmt.Errorf("x: %w", backend.ErrCredentials))
	now = now.Add(24 * time.Hour)
	if h.healthy("c") || !h.refused("c") || h.problem("c") == nil {
		t.Fatal("a day on, refused credentials count as healthy")
	}
	h.observe("c", nil)
	if !h.healthy("c") || h.refused("c") || h.problem("c") != nil {
		t.Fatal("after a success, still refused")
	}
}
