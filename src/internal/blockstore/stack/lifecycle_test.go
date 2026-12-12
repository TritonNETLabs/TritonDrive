package stack

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// ---- Create and Open -----------------------------------------------------------

func TestCreateWritesSuperblockEverywhere(t *testing.T) {
	e := newEnv(t, 4, nil)
	sb, err := e.stack.Superblock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sb.PoolID != e.stack.PoolID || sb.Name != "test-nas" || sb.Generation != 1 || len(sb.Backends) != 4 ||
		sb.Backends[0].Provider != memory.Provider || len(sb.Profiles) != 2 || sb.DefaultProfile != "standard" {
		t.Fatalf("superblock = %+v", sb)
	}
	for _, p := range e.providers {
		if !p.Has(backend.ObjectID("td/" + e.stack.PoolID + "/sb")) {
			t.Fatalf("no superblock on %s", p.Name())
		}
	}
	// Creating again over the same database is refused.
	if _, err := Create(ctx, e.cfg, e.backends()); err == nil || !strings.Contains(err.Error(), "already holds pool") {
		t.Fatalf("second Create: %v", err)
	}
}

func TestCreateNeedsAMajorityOfBackends(t *testing.T) {
	e := newEnv(t, 3, nil)
	e.stop()
	for _, p := range e.providers[:2] {
		p.SetOffline(true)
	}
	cfg := e.cfg
	cfg.PlacementDB = filepath.Join(t.TempDir(), "other.db")
	if _, err := Create(ctx, cfg, e.backends()); err == nil {
		t.Fatal("Create succeeded with the superblock on 1 of 3 backends")
	}
	if _, err := os.Stat(cfg.PlacementDB); !os.IsNotExist(err) {
		t.Fatal("failed Create left a placement database behind")
	}
}

func TestOpenPreconditions(t *testing.T) {
	e := newEnv(t, 3, nil)
	cfg := e.cfg
	cfg.PlacementDB = filepath.Join(t.TempDir(), "missing.db")
	if _, err := Open(ctx, cfg, e.backends()); err == nil || !strings.Contains(err.Error(), "use Create or Import") {
		t.Fatalf("Open without a database: %v", err)
	}
	empty, _ := redundancy.OpenSQLitePlacements(ctx, cfg.PlacementDB)
	empty.Close()
	if _, err := Open(ctx, cfg, e.backends()); err == nil || !strings.Contains(err.Error(), "holds no pool") {
		t.Fatalf("Open of a database without a pool: %v", err)
	}
}

func TestOpenRecordsConfigurationChanges(t *testing.T) {
	e := newEnv(t, 4, nil)
	before, _ := e.stack.Superblock(ctx)
	e.restart()
	if same, _ := e.stack.Superblock(ctx); same.Generation != before.Generation {
		t.Fatal("unchanged configuration wrote a new superblock")
	}
	e.stop()
	e.cfg.Profiles = append(e.cfg.Profiles, redundancy.Profile{Name: "scratch", Scheme: redundancy.SchemeReplica, Copies: 1})
	e.start()
	after, _ := e.stack.Superblock(ctx)
	if after.Generation != before.Generation+1 || len(after.Profiles) != 3 {
		t.Fatalf("superblock after adding a profile: gen %d, %d profiles", after.Generation, len(after.Profiles))
	}
}

func TestOpenWorksWhileProvidersAreDown(t *testing.T) {
	e := newEnv(t, 3, &cache.Options{MaxBytes: 1 << 20})
	blocks := e.write(5, 1000, 1)
	e.stop()
	for _, p := range e.providers {
		p.SetOffline(true)
	}
	e.start()        // must not need the network
	e.verify(blocks) // served from the cache
}

// ---- Import: the pool on new hardware --------------------------------------------

// TestImportOnNewHardware is R7's acceptance test. A pool is used, snapshotted
// with a Layer 3 attachment, used some more, and then the machine is lost:
// placement database, cache, everything local. A new machine with nothing
// but the backend credentials imports the pool and gets every block back.
func TestImportOnNewHardware(t *testing.T) {
	e := newEnv(t, 4, &cache.Options{MaxBytes: 16 << 20})
	before := e.write(20, 30_000, 1)
	l3db := filepath.Join(t.TempDir(), "namespace.db")
	os.WriteFile(l3db, []byte("layer 3 metadata"), 0o600)
	if _, err := e.stack.Snapshot(ctx, map[string]string{"namespace": l3db}); err != nil {
		t.Fatal(err)
	}
	after := e.write(7, 30_000, 500) // not in the snapshot
	poolID := e.stack.PoolID
	e.stop()

	// The old machine is gone.
	os.RemoveAll(e.dir)

	// New machine: only backend credentials. No profiles, no pool id.
	newDir := t.TempDir()
	cfg := Config{
		Backends:    e.cfg.Backends,
		PlacementDB: filepath.Join(newDir, "placements.db"),
		Cache:       &cache.Options{Dir: filepath.Join(newDir, "cache"), MaxBytes: 16 << 20},
	}
	s, rep, err := Import(ctx, cfg, e.backends(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.PoolID != poolID || rep.Name != "test-nas" || rep.Snapshot == nil ||
		rep.Recovered.Known != 20 || rep.Recovered.Rebuilt != 7 || len(rep.Attachments) != 1 {
		t.Fatalf("import = %+v", rep)
	}
	for i, b := range append(before, after...) {
		got, err := s.Get(ctx, b.id, 0, -1)
		if err != nil || !bytes.Equal(got, b.data) {
			t.Fatalf("block %d after import: %v", i, err)
		}
	}
	// Layer 3 gets its metadata back.
	restored := filepath.Join(newDir, "namespace.db")
	if err := s.RestoreAttachment(ctx, "namespace", restored); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(restored); string(got) != "layer 3 metadata" {
		t.Fatalf("attachment = %q", got)
	}
	// Profiles came from the superblock: the pool is fully usable.
	id, data := blockstoretest.NewBlock(9999, 5000)
	if err := s.Put(blockstore.WithProfile(ctx, "mirror"), id, data); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Status(ctx); st.Blocks != 28 || st.DegradedBlocks != 0 {
		t.Fatalf("status after import = %+v", st.Status)
	}
}

func TestImportWithoutSnapshotScansEverything(t *testing.T) {
	e := newEnv(t, 3, nil)
	blocks := e.write(10, 4000, 1)
	poolID := e.stack.PoolID
	e.stop()
	os.RemoveAll(e.dir)

	cfg := Config{Backends: e.cfg.Backends, PlacementDB: filepath.Join(t.TempDir(), "p.db")}
	s, rep, err := Import(ctx, cfg, e.backends(), poolID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.Snapshot != nil || rep.Recovered.Rebuilt != 10 {
		t.Fatalf("import = %+v", rep)
	}
	for _, b := range blocks {
		if got, err := s.Get(ctx, b.id, 0, -1); err != nil || !bytes.Equal(got, b.data) {
			t.Fatalf("Get: %v", err)
		}
	}
}

func TestImportWithAProviderLost(t *testing.T) {
	e := newEnv(t, 4, nil)
	blocks := e.write(15, 8000, 1)
	if _, err := e.stack.Snapshot(ctx, nil); err != nil {
		t.Fatal(err)
	}
	e.stop()
	os.RemoveAll(e.dir)
	e.provider("r2").Wipe() // superblock, snapshot chunks and shards: all gone
	e.provider("r2").SetOffline(true)

	cfg := Config{Backends: e.cfg.Backends, PlacementDB: filepath.Join(t.TempDir(), "p.db")}
	s, rep, err := Import(ctx, cfg, e.backends(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.Snapshot == nil || rep.Recovered.Known != 15 || len(rep.Recovered.Unlisted) != 1 {
		t.Fatalf("import = %+v", rep)
	}
	for _, b := range blocks {
		if got, err := s.Get(ctx, b.id, 0, -1); err != nil || !bytes.Equal(got, b.data) {
			t.Fatalf("Get: %v", err)
		}
	}
}

func TestImportPreconditions(t *testing.T) {
	e := newEnv(t, 3, nil)
	// The target location must be empty.
	if _, _, err := Import(ctx, e.cfg, e.backends(), ""); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("Import over an existing database: %v", err)
	}
	// Nothing to import.
	empty := []backend.Backend{memory.New("x", "p0"), memory.New("y", "p1")}
	cfg := Config{PlacementDB: filepath.Join(t.TempDir(), "p.db")}
	if _, _, err := Import(ctx, cfg, empty, ""); !errors.Is(err, pool.ErrNoPool) {
		t.Fatalf("Import from empty backends: %v", err)
	}
	if _, _, err := Import(ctx, cfg, e.backends(), "0000000000000000"); !errors.Is(err, pool.ErrNoPool) {
		t.Fatalf("Import of an unknown pool: %v", err)
	}
}

// ---- Two pools, one set of accounts ----------------------------------------------

func TestPoolsSharingAccountsAreIsolated(t *testing.T) {
	a := newEnv(t, 3, nil)
	b := &env{t: t, dir: t.TempDir(), providers: a.providers}
	b.cfg = a.cfg
	b.cfg.PoolName = "second"
	b.cfg.PlacementDB = filepath.Join(b.dir, "placements.db")
	b.start()
	defer b.stop()
	if a.stack.PoolID == b.stack.PoolID {
		t.Fatal("two pools got the same id")
	}

	aBlocks := a.write(10, 2000, 1)
	bBlocks := b.write(10, 2000, 1000)
	// Each pool sweeps with no grace period: neither may touch the other.
	if rep, err := a.stack.Redundancy.Sweep(ctx, 0); err != nil || rep.Deleted != 0 {
		t.Fatalf("pool a sweep = %+v, %v", rep, err)
	}
	if rep, err := b.stack.Redundancy.Sweep(ctx, 0); err != nil || rep.Deleted != 0 {
		t.Fatalf("pool b sweep = %+v, %v", rep, err)
	}
	a.verify(aBlocks)
	b.verify(bBlocks)
	if _, err := a.stack.Get(ctx, bBlocks[0].id, 0, -1); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("pool a sees pool b's block: %v", err)
	}

	// With two pools on the accounts, Import must be told which one.
	cfg := Config{Backends: a.cfg.Backends, PlacementDB: filepath.Join(t.TempDir(), "p.db")}
	if _, _, err := Import(ctx, cfg, a.backends(), ""); err == nil || !strings.Contains(err.Error(), "found 2 pools") {
		t.Fatalf("ambiguous Import: %v", err)
	}
	s, rep, err := Import(ctx, cfg, a.backends(), b.stack.PoolID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.Recovered.Rebuilt != 10 || rep.Name != "second" {
		t.Fatalf("import of pool b = %+v", rep)
	}
}

// ---- Snapshots ---------------------------------------------------------------------

func TestSnapshotRetentionAndSuperblock(t *testing.T) {
	e := newEnv(t, 3, nil)
	e.write(5, 1000, 1)
	var refs []pool.SnapshotRef
	for i := 0; i < 4; i++ {
		ref, err := e.stack.Snapshot(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	sb, _ := e.stack.Superblock(ctx)
	if sb.Snapshot == nil || sb.Snapshot.Generation != refs[3].Generation || sb.Generation < refs[3].Generation {
		t.Fatalf("superblock does not point at the latest snapshot: %+v", sb.Snapshot)
	}
	// Only the last two snapshots' chunks remain.
	prefix := "td/" + e.stack.PoolID + "/m/"
	gens := map[string]bool{}
	for _, obj := range e.providers[0].Objects() {
		if rest, ok := strings.CutPrefix(string(obj), prefix); ok {
			gens[strings.SplitN(rest, "/", 2)[0]] = true
		}
	}
	if len(gens) != 2 {
		t.Fatalf("snapshot generations stored: %v, want 2", gens)
	}
	if latest := e.stack.LatestSnapshot(ctx); latest == nil || latest.Generation != refs[3].Generation {
		t.Fatal("LatestSnapshot wrong")
	}
	if _, err := e.stack.Snapshot(ctx, map[string]string{"placements": "/x"}); err == nil {
		t.Fatal("reserved attachment name accepted")
	}
	st, _ := e.stack.Status(ctx)
	if st.LastSnapshot == nil || st.SuperblockGeneration != sb.Generation {
		t.Fatalf("status = %+v", st)
	}
}

func TestRestoreAttachmentWithoutSnapshot(t *testing.T) {
	e := newEnv(t, 3, nil)
	if err := e.stack.RestoreAttachment(ctx, "namespace", filepath.Join(t.TempDir(), "x")); err == nil {
		t.Fatal("restored from a pool with no snapshot")
	}
}

// ---- Maintenance --------------------------------------------------------------------

func TestMaintenanceRunsEveryTask(t *testing.T) {
	e := newEnv(t, 5, nil)
	blocks := e.write(20, 4000, 1)
	// Damage and leftovers for the tasks to deal with:
	p, _ := e.stack.Redundancy.Placement(ctx, blocks[0].id)
	e.provider(p.Shards[0].BackendName).Remove(p.Shards[0].ObjectID) // a lost shard
	orphan := backend.ObjectID("td/" + e.stack.PoolID + "/b/" + blockstore.Sum([]byte("o")).String() + "_0_rs_2_1_10_0")
	e.providers[4].Put(ctx, orphan, []byte("orphan"))
	e.stack.Redundancy.SetDraining("drive-a", true)

	var mu sync.Mutex
	var attachCalls int
	var errs []string
	l3 := filepath.Join(t.TempDir(), "l3.db")
	os.WriteFile(l3, []byte("ns"), 0o600)
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- e.stack.RunMaintenance(wctx, MaintenanceOptions{
			UsageRefresh: 10 * time.Millisecond, Snapshot: 10 * time.Millisecond, Drain: 10 * time.Millisecond,
			LightScrub: 10 * time.Millisecond, DeepScrub: 10 * time.Millisecond,
			Sweep: 10 * time.Millisecond, SweepGrace: -time.Hour, // anything goes
			Attachments: func(context.Context) (map[string]string, func(), error) {
				mu.Lock()
				attachCalls++
				mu.Unlock()
				return map[string]string{"namespace": l3}, nil, nil
			},
			OnError: func(task string, err error) {
				mu.Lock()
				errs = append(errs, task+": "+err.Error())
				mu.Unlock()
			},
		})
	}()

	waitFor(t, "maintenance to repair, drain, sweep and snapshot", func() bool {
		st, _ := e.stack.Status(ctx)
		var drained bool
		for _, b := range st.Backends {
			if b.Name == "drive-a" {
				drained = b.Shards == 0
			}
		}
		return st.DegradedBlocks == 0 && drained && !e.providers[4].Has(orphan) &&
			e.stack.LatestSnapshot(ctx) != nil && st.LastLightScrub != nil && st.LastDeepScrub != nil
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("RunMaintenance returned %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if attachCalls == 0 {
		t.Fatal("snapshot never asked Layer 3 for attachments")
	}
	for _, e := range errs {
		if !strings.Contains(e, "context canceled") {
			t.Errorf("maintenance error: %s", e)
		}
	}
	for _, b := range blocks {
		if got, err := e.stack.Get(ctx, b.id, 0, -1); err != nil || !bytes.Equal(got, b.data) {
			t.Fatalf("Get after maintenance: %v", err)
		}
	}
	if n := shardCount(e.provider("drive-a"), e.stack.PoolID); n != 0 {
		t.Fatalf("drained account still holds %d shards", n)
	}
}

// shardCount counts the pool's shard objects on a provider, leaving out the
// superblock and snapshot chunks every backend also holds.
func shardCount(m *memory.Backend, poolID string) int {
	n := 0
	for _, obj := range m.Objects() {
		if strings.HasPrefix(string(obj), redundancy.ShardPrefix(poolID)) {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- Capacity through the whole stack ----------------------------------------------

func TestFullPoolThroughTheStack(t *testing.T) {
	e := newEnv(t, 3, &cache.Options{MaxBytes: 1 << 20})
	e.stop()
	for i := range e.cfg.Backends {
		e.cfg.Backends[i].Quota = 10_000
	}
	e.start()
	st, _ := e.stack.Status(ctx)
	var free int64
	for _, p := range st.Profiles {
		if p.Name == "standard" {
			free = p.FreeData
		}
	}
	if free != 20_000 {
		t.Fatalf("free space for rs 2+1 on 3 x 10 KB = %d, want 20000", free)
	}
	e.write(2, 10_000, 1) // 5 KB shards: exactly fills every account
	id, data := blockstoretest.NewBlock(99, 10_000)
	if err := e.stack.Put(ctx, id, data); !errors.Is(err, blockstore.ErrNoSpace) {
		t.Fatalf("Put into a full pool: %v", err)
	}
	if cached, _ := e.stack.Cache.Contains(id); cached {
		t.Fatal("cache kept a block the pool refused")
	}
}

func TestDrainFromConfiguration(t *testing.T) {
	e := newEnv(t, 4, nil)
	blocks := e.write(12, 2000, 1)
	e.stop()
	e.cfg.Backends[3].Drain = true // b2
	e.start()
	rep, err := e.stack.Redundancy.Drain(ctx, "b2")
	if err != nil || rep.Remaining != 0 {
		t.Fatalf("drain = %+v, %v", rep, err)
	}
	e.verify(blocks)
	// Now it can be removed from configuration.
	e.stop()
	e.providers = e.providers[:3]
	e.cfg.Backends = e.cfg.Backends[:3]
	e.start()
	e.verify(blocks)
	if st, _ := e.stack.Status(ctx); st.DegradedBlocks != 0 {
		t.Fatal("removing a drained backend degraded blocks")
	}
}

// ---- Renaming the pool ----------------------------------------------------------

// TestRenameReachesTheBackends: a new name goes into a new superblock and
// the placement database, stays through a restart, and is what a new
// machine sees when it imports the pool. Without a majority of the
// backends it is refused, and the old name stays, on them too.
func TestRenameReachesTheBackends(t *testing.T) {
	e := newEnv(t, 3, nil)
	blocks := e.write(3, 1000, 1)
	before, _ := e.stack.Superblock(ctx)
	if err := e.stack.Rename(ctx, "abyss"); err != nil {
		t.Fatal(err)
	}
	if sb, err := e.stack.Superblock(ctx); err != nil || sb.Name != "abyss" || sb.Generation != before.Generation+1 || e.stack.Name != "abyss" {
		t.Fatalf("after Rename: stack %q, superblock %+v, %v", e.stack.Name, sb, err)
	}

	// Opened again without a name, it takes the placement database's,
	// which matches the superblock: nothing to rewrite.
	e.stop()
	e.cfg.PoolName = ""
	e.start()
	if sb, _ := e.stack.Superblock(ctx); e.stack.Name != "abyss" || sb.Generation != before.Generation+1 {
		t.Fatalf("reopened: stack %q, superblock generation %d", e.stack.Name, sb.Generation)
	}

	// Two of three backends down: refused, and the one that answered
	// keeps the old name.
	for _, p := range e.providers[:2] {
		p.SetOffline(true)
	}
	if err := e.stack.Rename(ctx, "reef"); err == nil {
		t.Fatal("Rename succeeded on 1 of 3 backends")
	}
	for _, p := range e.providers[:2] {
		p.SetOffline(false)
	}
	if sb, _ := e.stack.Superblock(ctx); e.stack.Name != "abyss" || sb.Name != "abyss" {
		t.Fatalf("after a refused Rename: stack %q, superblock %q", e.stack.Name, sb.Name)
	}

	// A new machine with only the backends finds the pool by its new name.
	e.stop()
	s, rep, err := Import(ctx, Config{Backends: e.cfg.Backends, PlacementDB: filepath.Join(t.TempDir(), "placements.db")}, e.backends(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.Name != "abyss" || s.Name != "abyss" {
		t.Fatalf("import = %+v, stack %q", rep, s.Name)
	}
	for i, b := range blocks {
		if got, err := s.Get(ctx, b.id, 0, -1); err != nil || !bytes.Equal(got, b.data) {
			t.Fatalf("block %d after import: %v", i, err)
		}
	}
}
