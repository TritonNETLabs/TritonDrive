// Package placementtest is the conformance suite every placement store
// (redundancy.PlacementStore) must pass, including under concurrent use, and
// for durable stores, a snapshot that opens with the SQLite driver.
package placementtest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

var ctx = context.Background()

// Sample is a placement of shards shards with block id derived from seed:
// shard i on backend "b<i>", the last one missing.
func Sample(seed byte, shards int) redundancy.Placement {
	return sample(blockstore.Sum([]byte{seed}), seed, shards)
}

func sample(id blockstore.BlockID, seed byte, shards int) redundancy.Placement {
	p := redundancy.Placement{
		ID: id, Size: 1000 + int64(seed), Profile: "standard", Scheme: redundancy.SchemeReedSolomon,
		DataShards: shards - 1, ParityShards: 1, ShardSize: 500,
		CreatedAt: time.Unix(1700000000, int64(seed)).UTC(),
	}
	for i := 0; i < shards; i++ {
		p.Shards = append(p.Shards, redundancy.ShardLocation{
			Index: i, BackendName: "b" + string(rune('0'+i)), ObjectID: backend.ObjectID(fmt.Sprintf("obj-%x-%d", id[:4], i)),
			Checksum: blockstore.Sum([]byte{seed, byte(i)}), Missing: i == shards-1,
		})
	}
	return p
}

// Equal compares two placements field by field.
func Equal(a, b redundancy.Placement) bool {
	if a.ID != b.ID || a.Size != b.Size || a.Profile != b.Profile || a.Scheme != b.Scheme ||
		a.DataShards != b.DataShards || a.ParityShards != b.ParityShards || a.ShardSize != b.ShardSize ||
		a.Generation != b.Generation || !a.CreatedAt.Equal(b.CreatedAt) || len(a.Shards) != len(b.Shards) || a.Pack != b.Pack {
		return false
	}
	for i := range a.Shards {
		if a.Shards[i] != b.Shards[i] {
			return false
		}
	}
	return true
}

// Run runs the suite; open returns a fresh, empty store, closed by the test.
func Run(t *testing.T, open func(t *testing.T) redundancy.PlacementStore) {
	t.Run("PutGet", func(t *testing.T) {
		s := open(t)
		p := Sample(1, 3)
		if err := s.Put(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !Equal(got, p) {
			t.Fatalf("Get = %+v\nwant %+v", got, p)
		}
	})

	t.Run("PutReplaces", func(t *testing.T) {
		s := open(t)
		p := Sample(2, 3)
		s.Put(ctx, p)
		p.Shards[2].Missing = false
		p.Shards[2].BackendName = "elsewhere"
		p.Profile = "other"
		if err := s.Put(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, _ := s.Get(ctx, p.ID)
		if !Equal(got, p) {
			t.Fatalf("replace not applied: %+v", got)
		}
	})

	t.Run("ReplaceWithFewerShards", func(t *testing.T) {
		s := open(t)
		p := Sample(3, 5)
		s.Put(ctx, p)
		q := Sample(3, 3)
		if err := s.Put(ctx, q); err != nil {
			t.Fatal(err)
		}
		got, _ := s.Get(ctx, q.ID)
		if len(got.Shards) != 3 {
			t.Fatalf("stale shard rows survived: %d shards", len(got.Shards))
		}
	})

	t.Run("NotFound", func(t *testing.T) {
		s := open(t)
		if _, err := s.Get(ctx, blockstore.Sum([]byte("nope"))); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Get(missing): %v", err)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		s := open(t)
		p := Sample(4, 3)
		s.Put(ctx, p)
		if err := s.Delete(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(ctx, p.ID); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("Get after Delete: %v", err)
		}
		if err := s.Delete(ctx, p.ID); err != nil {
			t.Fatalf("second Delete: %v", err)
		}
	})

	t.Run("ListPages", func(t *testing.T) {
		s := open(t)
		want := map[blockstore.BlockID]bool{}
		for i := 0; i < 23; i++ {
			p := Sample(byte(10+i), 2)
			s.Put(ctx, p)
			want[p.ID] = true
		}
		var after blockstore.BlockID
		var got []blockstore.BlockID
		for {
			page, err := s.List(ctx, after, 5)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 {
				break
			}
			if len(page) > 5 {
				t.Fatalf("page of %d, limit 5", len(page))
			}
			got = append(got, page...)
			after = page[len(page)-1]
		}
		if len(got) != len(want) {
			t.Fatalf("listed %d, want %d", len(got), len(want))
		}
		for i, id := range got {
			if !want[id] {
				t.Fatalf("listed unknown id %s", id)
			}
			if i > 0 && string(got[i-1][:]) >= string(id[:]) {
				t.Fatal("List not in ascending order")
			}
		}
	})

	t.Run("RejectsMalformed", func(t *testing.T) {
		s := open(t)
		p := Sample(5, 3)
		p.Shards = p.Shards[:2]
		if err := s.Put(ctx, p); err == nil {
			t.Fatal("accepted a placement with the wrong shard count")
		}
		q := Sample(6, 3)
		q.Shards[1].Index = 7
		if err := s.Put(ctx, q); err == nil {
			t.Fatal("accepted shards out of order")
		}
	})

	t.Run("GenerationPersists", func(t *testing.T) {
		s := open(t)
		p := Sample(30, 3)
		p.Generation = 5
		s.Put(ctx, p)
		got, _ := s.Get(ctx, p.ID)
		if got.Generation != 5 {
			t.Fatalf("generation = %d", got.Generation)
		}
	})

	t.Run("ListByBackendAndDegraded", func(t *testing.T) {
		s := open(t)
		a := Sample(40, 3) // b0, b1 stored; b2 missing
		b := Sample(41, 2) // b0 stored; b1 missing
		c := Sample(42, 3)
		c.Shards[2].Missing = false // fully stored
		for _, p := range []redundancy.Placement{a, b, c} {
			s.Put(ctx, p)
		}
		set := func(ids []blockstore.BlockID) map[blockstore.BlockID]bool {
			m := map[blockstore.BlockID]bool{}
			for _, id := range ids {
				m[id] = true
			}
			return m
		}
		onB1, _ := s.ListByBackend(ctx, "b1", blockstore.BlockID{}, 0)
		if got := set(onB1); len(got) != 2 || !got[a.ID] || !got[c.ID] {
			t.Fatalf("ListByBackend(b1) = %v; a missing shard must not count", onB1)
		}
		onB2, _ := s.ListByBackend(ctx, "b2", blockstore.BlockID{}, 0)
		if got := set(onB2); len(got) != 1 || !got[c.ID] {
			t.Fatalf("ListByBackend(b2) = %v", onB2)
		}
		deg, _ := s.ListDegraded(ctx, blockstore.BlockID{}, 0)
		if got := set(deg); len(got) != 2 || !got[a.ID] || !got[b.ID] {
			t.Fatalf("ListDegraded = %v", deg)
		}
		page, _ := s.ListDegraded(ctx, blockstore.BlockID{}, 1)
		if len(page) != 1 {
			t.Fatalf("ListDegraded limit ignored: %d", len(page))
		}
	})

	t.Run("Summary", func(t *testing.T) {
		s := open(t)
		empty, err := s.Summary(ctx)
		if err != nil || empty.Blocks != 0 || len(empty.Backends) != 0 {
			t.Fatalf("empty summary = %+v, %v", empty, err)
		}
		a := Sample(50, 3) // shard size 500; b0, b1 stored
		b := Sample(51, 3)
		b.Profile = "mirror"
		b.Shards[2].Missing = false
		s.Put(ctx, a)
		s.Put(ctx, b)
		sum, err := s.Summary(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if sum.Blocks != 2 || sum.LogicalBytes != a.Size+b.Size || sum.DegradedBlocks != 1 {
			t.Fatalf("summary = %+v", sum)
		}
		if sum.Backends["b0"] != (redundancy.BackendUsage{Shards: 2, Bytes: 1000}) || sum.Backends["b2"] != (redundancy.BackendUsage{Shards: 1, Bytes: 500}) {
			t.Fatalf("backend usage = %+v", sum.Backends)
		}
		if sum.Profiles["standard"].Blocks != 1 || sum.Profiles["mirror"].Bytes != b.Size {
			t.Fatalf("profile usage = %+v", sum.Profiles)
		}
	})

	t.Run("Lost", func(t *testing.T) {
		s := open(t)
		a, b := Sample(60, 3), Sample(61, 3)
		for _, p := range []redundancy.Placement{a, b} {
			if err := s.Put(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		lost := func(want ...blockstore.BlockID) {
			t.Helper()
			got, err := s.ListLost(ctx, blockstore.BlockID{}, 0)
			if err != nil || len(got) != len(want) {
				t.Fatalf("ListLost = %v, %v; want %v", got, err, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("ListLost = %v; want %v", got, want)
				}
			}
			if sum, err := s.Summary(ctx); err != nil || sum.LostBlocks != int64(len(want)) {
				t.Fatalf("Summary.LostBlocks = %d, %v; want %d", sum.LostBlocks, err, len(want))
			}
		}
		for _, id := range []blockstore.BlockID{a.ID, a.ID, Sample(62, 3).ID} { // again, and one with no placement
			if err := s.MarkLost(ctx, id, time.Unix(100, 0)); err != nil {
				t.Fatal(err)
			}
		}
		lost(a.ID)
		a.Shards[0].Missing = true
		if err := s.Put(ctx, a); err != nil {
			t.Fatal(err)
		}
		lost(a.ID) // a placement saved again stays lost
		if err := s.MarkFound(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		lost()
		if err := s.MarkLost(ctx, b.ID, time.Unix(200, 0)); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
		lost() // gone with its placement
	})

	t.Run("Meta", func(t *testing.T) {
		s := open(t)
		if _, ok, err := s.GetMeta(ctx, "pool.id"); ok || err != nil {
			t.Fatalf("unset key: ok=%v err=%v", ok, err)
		}
		s.SetMeta(ctx, "pool.id", "abc")
		s.SetMeta(ctx, "pool.id", "def")
		if v, ok, _ := s.GetMeta(ctx, "pool.id"); !ok || v != "def" {
			t.Fatalf("GetMeta = %q %v", v, ok)
		}
		s.SetMeta(ctx, "pool.id", "")
		if _, ok, _ := s.GetMeta(ctx, "pool.id"); ok {
			t.Fatal("setting the empty string did not delete the key")
		}
	})

	t.Run("CancelledContext", func(t *testing.T) {
		s := open(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Put(cctx, Sample(7, 2)); err == nil {
			t.Fatal("Put with cancelled context succeeded")
		}
	})

	// Readers and writers at once: every Get sees a whole placement (never
	// a block row with another version's shards), and nothing is lost.
	t.Run("Concurrent", func(t *testing.T) {
		s := open(t)
		const writers, blocks = 8, 25
		var wg sync.WaitGroup
		stop := make(chan struct{})
		var readers sync.WaitGroup
		for r := range 4 {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					id := blockstore.Sum([]byte(fmt.Sprintf("w%d-b%d", r%writers, i%blocks)))
					p, err := s.Get(ctx, id)
					if errors.Is(err, blockstore.ErrNotFound) {
						continue
					}
					if err != nil {
						t.Errorf("Get: %v", err)
						return
					}
					if len(p.Shards) != p.DataShards+p.ParityShards {
						t.Errorf("torn read: %d shards for %d+%d", len(p.Shards), p.DataShards, p.ParityShards)
						return
					}
				}
			}()
		}
		for w := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range blocks {
					id := blockstore.Sum([]byte(fmt.Sprintf("w%d-b%d", w, i)))
					for _, shards := range []int{3, 5, 2} { // rewrite with different shapes
						if err := s.Put(ctx, sample(id, byte(i), shards)); err != nil {
							t.Errorf("Put: %v", err)
							return
						}
					}
				}
			}()
		}
		wg.Wait()
		close(stop)
		readers.Wait()
		sum, err := s.Summary(ctx)
		if err != nil || sum.Blocks != writers*blocks {
			t.Fatalf("summary = %+v, %v; want %d blocks", sum, err, writers*blocks)
		}
	})

	runPacks(t, open)
	runFormer(t, open)
}

// Durable is a placement store that snapshots, such as the SQLite one.
type Durable interface {
	redundancy.PlacementStore
	SnapshotTo(ctx context.Context, path string) error
}

// RunDurable runs Run, then checks the snapshot: it is a point-in-time copy
// in the portable format, which opens with the SQLite driver.
func RunDurable(t *testing.T, open func(t *testing.T) Durable) {
	Run(t, func(t *testing.T) redundancy.PlacementStore { return open(t) })
	t.Run("Snapshot", func(t *testing.T) {
		s := open(t)
		p := Sample(60, 3)
		s.Put(ctx, p)
		s.SetMeta(ctx, "pool.id", "snap")
		pack, pieces := SamplePack(61, 3)
		if err := s.PutPack(ctx, pack, pieces); err != nil {
			t.Fatal(err)
		}
		snap := filepath.Join(t.TempDir(), "snapshot.db")
		if err := s.SnapshotTo(ctx, snap); err != nil {
			t.Fatal(err)
		}
		if err := s.SnapshotTo(ctx, snap); err == nil {
			t.Fatal("snapshot overwrote an existing file")
		}
		s.Delete(ctx, p.ID) // changes after the snapshot are not in it
		restored, err := redundancy.OpenSQLitePlacements(ctx, snap)
		if err != nil {
			t.Fatal(err)
		}
		defer restored.Close()
		got, err := restored.Get(ctx, p.ID)
		if err != nil || !Equal(got, p) {
			t.Fatalf("snapshot lost the placement: %v", err)
		}
		if v, _, _ := restored.GetMeta(ctx, "pool.id"); v != "snap" {
			t.Fatalf("snapshot lost meta: %q", v)
		}
		if got, pc, err := restored.Locate(ctx, pieces[1].ID); err != nil || pc == nil || *pc != pieces[1] || !got.Pack {
			t.Fatalf("snapshot lost a piece: %+v, %+v, %v", got, pc, err)
		}
	})
}
