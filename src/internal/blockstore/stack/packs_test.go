package stack

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
)

// Packs of small blocks through the whole of Layer 1 (ADR-0022).

func packingCache() *cache.Options {
	return &cache.Options{MaxBytes: 64 << 20, Pack: &cache.PackOptions{Below: 64 << 10, Target: 1 << 20, Linger: time.Hour}}
}

// TestSnapshotWaitsForPacks: small blocks still waiting for their pack when
// a snapshot is taken go up first, so a pool imported from that snapshot
// on new hardware -- the cache lost with the old machine -- has them all.
func TestSnapshotWaitsForPacks(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	small := e.write(60, 3000, 1)
	big := e.write(2, 200_000, 100) // not small: written through
	if st, _ := e.stack.Status(ctx); st.Cache.WaitingBlocks != 60 {
		t.Fatalf("%d blocks waiting before the snapshot, want 60", st.Cache.WaitingBlocks)
	}
	if _, err := e.stack.Snapshot(ctx, nil); err != nil {
		t.Fatal(err)
	}
	st, _ := e.stack.Status(ctx)
	if st.Cache.WaitingBlocks != 0 || st.Packs != 1 || st.Pieces != 60 {
		t.Fatalf("after the snapshot: %d waiting, %d packs, %d pieces", st.Cache.WaitingBlocks, st.Packs, st.Pieces)
	}
	e.stop()
	os.RemoveAll(e.dir) // the machine is lost

	newDir := t.TempDir()
	cfg := Config{Backends: e.cfg.Backends, PlacementDB: filepath.Join(newDir, "placements.db")}
	s, rep, err := Import(ctx, cfg, e.backends(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.Recovered.Rebuilt != 0 {
		t.Fatalf("import rebuilt %d blocks the snapshot should have had", rep.Recovered.Rebuilt)
	}
	for i, b := range append(small, big...) {
		got, err := s.Get(ctx, b.id, 0, -1)
		if err != nil || !bytes.Equal(got, b.data) {
			t.Fatalf("block %d after import: %v", i, err)
		}
	}
	// What the layers above reconcile against: every block, never the pack.
	ids, _ := s.ListBlocks(ctx, [32]byte{}, 0)
	if len(ids) != 62 {
		t.Fatalf("ListBlocks after import = %d ids, want 62", len(ids))
	}
}

// TestPackedBlocksSurviveALostProvider is the milestone with packs: a
// provider destroyed, every small block still reads back -- through the
// cache, and with the cache gone.
func TestPackedBlocksSurviveALostProvider(t *testing.T) {
	e := newEnv(t, 3, packingCache())
	blocks := e.write(40, 2500, 1)
	if err := e.stack.Cache.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	e.providers[1].Wipe()
	e.dropCache()
	e.verify(blocks)
	if st, _ := e.stack.Status(ctx); st.Packs != 1 || st.Counters.ReconstructedReads == 0 {
		t.Fatalf("status = %+v", st.Status)
	}
}

// TestMaintenanceCompactsAndPurges: deleted pieces leave a sparse pack;
// maintenance moves the live ones to a new pack and, after the grace,
// deletes the old pack from the providers.
func TestMaintenanceCompactsAndPurges(t *testing.T) {
	e := newEnv(t, 3, packingCache())
	blocks := e.write(30, 2500, 1)
	e.stack.Cache.Flush(ctx)
	for i, b := range blocks {
		if i%5 != 0 {
			if err := e.stack.Delete(ctx, b.id); err != nil {
				t.Fatal(err)
			}
		}
	}
	objects := func() int {
		n := 0
		for _, p := range e.providers {
			n += p.Len()
		}
		return n
	}
	before := objects()
	mctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.stack.RunMaintenance(mctx, MaintenanceOptions{Compact: 20 * time.Millisecond, PackGrace: time.Nanosecond,
			UsageRefresh: -1, Snapshot: -1, Drain: -1, LightScrub: -1, DeepScrub: -1, Sweep: -1})
	}()
	waitFor(t, "compaction and purge", func() bool {
		st, _ := e.stack.Status(ctx)
		return st.Counters.PiecesMoved == 6 && st.Counters.PacksPurged == 1
	})
	cancel()
	<-done
	if objects() != before {
		t.Fatalf("%d objects before, %d after: the new pack should replace the old one", before, objects())
	}
	e.dropCache()
	for i, b := range blocks {
		got, err := e.stack.Get(ctx, b.id, 0, -1)
		if i%5 == 0 && (err != nil || !bytes.Equal(got, b.data)) {
			t.Fatalf("live block %d after compaction: %v", i, err)
		}
		if i%5 != 0 && err == nil {
			t.Fatalf("deleted block %d came back", i)
		}
	}
}
