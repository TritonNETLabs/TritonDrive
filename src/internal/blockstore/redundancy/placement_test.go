package redundancy

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
)

func samplePlacement(seed byte, shards int) Placement {
	id := blockstore.Sum([]byte{seed})
	p := Placement{
		ID: id, Size: 1000 + int64(seed), Profile: "standard", Scheme: SchemeReedSolomon,
		DataShards: shards - 1, ParityShards: 1, ShardSize: 500,
		CreatedAt: time.Unix(1700000000, int64(seed)).UTC(),
	}
	for i := 0; i < shards; i++ {
		p.Shards = append(p.Shards, ShardLocation{
			Index: i, BackendName: "b" + string(rune('0'+i)), ObjectID: backend.ObjectID(fmt.Sprintf("obj-%d-%d", seed, i)),
			Checksum: blockstore.Sum([]byte{seed, byte(i)}), Missing: i == shards-1,
		})
	}
	return p
}

func equalPlacement(a, b Placement) bool {
	if a.ID != b.ID || a.Size != b.Size || a.Profile != b.Profile || a.Scheme != b.Scheme ||
		a.DataShards != b.DataShards || a.ParityShards != b.ParityShards || a.ShardSize != b.ShardSize ||
		!a.CreatedAt.Equal(b.CreatedAt) || len(a.Shards) != len(b.Shards) {
		return false
	}
	for i := range a.Shards {
		if a.Shards[i] != b.Shards[i] {
			return false
		}
	}
	return true
}

// placementContract runs against every PlacementStore implementation.
func placementContract(t *testing.T, open func(t *testing.T) PlacementStore) {
	t.Run("PutGet", func(t *testing.T) {
		s := open(t)
		p := samplePlacement(1, 3)
		if err := s.Put(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !equalPlacement(got, p) {
			t.Fatalf("Get = %+v\nwant %+v", got, p)
		}
	})

	t.Run("PutReplaces", func(t *testing.T) {
		s := open(t)
		p := samplePlacement(2, 3)
		s.Put(ctx, p)
		p.Shards[2].Missing = false
		p.Shards[2].BackendName = "elsewhere"
		p.Profile = "other"
		if err := s.Put(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, _ := s.Get(ctx, p.ID)
		if !equalPlacement(got, p) {
			t.Fatalf("replace not applied: %+v", got)
		}
	})

	t.Run("ReplaceWithFewerShards", func(t *testing.T) {
		s := open(t)
		p := samplePlacement(3, 5)
		s.Put(ctx, p)
		q := samplePlacement(3, 3)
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
		p := samplePlacement(4, 3)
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
			p := samplePlacement(byte(10+i), 2)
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
		p := samplePlacement(5, 3)
		p.Shards = p.Shards[:2]
		if err := s.Put(ctx, p); err == nil {
			t.Fatal("accepted a placement with the wrong shard count")
		}
		q := samplePlacement(6, 3)
		q.Shards[1].Index = 7
		if err := s.Put(ctx, q); err == nil {
			t.Fatal("accepted shards out of order")
		}
	})

	t.Run("GenerationPersists", func(t *testing.T) {
		s := open(t)
		p := samplePlacement(30, 3)
		p.Generation = 5
		s.Put(ctx, p)
		got, _ := s.Get(ctx, p.ID)
		if got.Generation != 5 {
			t.Fatalf("generation = %d", got.Generation)
		}
	})

	t.Run("ListByBackendAndDegraded", func(t *testing.T) {
		s := open(t)
		// samplePlacement puts shard i on "b<i>" and marks the last missing.
		a := samplePlacement(40, 3) // b0, b1 stored; b2 missing
		b := samplePlacement(41, 2) // b0 stored; b1 missing
		c := samplePlacement(42, 3)
		c.Shards[2].Missing = false // fully stored
		for _, p := range []Placement{a, b, c} {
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
		a := samplePlacement(50, 3) // shard size 500; b0, b1 stored
		b := samplePlacement(51, 3)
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
		if sum.Backends["b0"] != (BackendUsage{Shards: 2, Bytes: 1000}) || sum.Backends["b2"] != (BackendUsage{Shards: 1, Bytes: 500}) {
			t.Fatalf("backend usage = %+v", sum.Backends)
		}
		if sum.Profiles["standard"].Blocks != 1 || sum.Profiles["mirror"].Bytes != b.Size {
			t.Fatalf("profile usage = %+v", sum.Profiles)
		}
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
		if err := s.Put(cctx, samplePlacement(7, 2)); err == nil {
			t.Fatal("Put with cancelled context succeeded")
		}
	})
}

func TestMemoryPlacements(t *testing.T) {
	placementContract(t, func(t *testing.T) PlacementStore { return NewMemoryPlacements() })
}

func TestSQLitePlacements(t *testing.T) {
	placementContract(t, func(t *testing.T) PlacementStore { return sqlitePlacements(t) })
}

func TestSQLitePlacementsPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "placements.db")
	s, err := OpenSQLitePlacements(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	p := samplePlacement(9, 4)
	if err := s.Put(ctx, p); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = OpenSQLitePlacements(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !equalPlacement(got, p) {
		t.Fatal("placement changed across reopen")
	}
}

func TestMemoryPlacementsIsolatesCopies(t *testing.T) {
	s := NewMemoryPlacements()
	p := samplePlacement(8, 3)
	s.Put(ctx, p)
	p.Shards[0].BackendName = "mutated"
	got, _ := s.Get(ctx, p.ID)
	if got.Shards[0].BackendName == "mutated" {
		t.Fatal("store aliased the caller's shard slice")
	}
	got.Shards[1].BackendName = "mutated"
	again, _ := s.Get(ctx, p.ID)
	if again.Shards[1].BackendName == "mutated" {
		t.Fatal("store returned its internal shard slice")
	}
}

func TestSQLiteSnapshot(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSQLitePlacements(ctx, filepath.Join(dir, "placements.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := samplePlacement(60, 3)
	s.Put(ctx, p)
	s.SetMeta(ctx, "pool.id", "snap")

	snap := filepath.Join(dir, "snapshot.db")
	if err := s.SnapshotTo(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := s.SnapshotTo(ctx, snap); err == nil {
		t.Fatal("snapshot overwrote an existing file")
	}
	// Changes after the snapshot are not in it.
	s.Delete(ctx, p.ID)

	restored, err := OpenSQLitePlacements(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	got, err := restored.Get(ctx, p.ID)
	if err != nil || !equalPlacement(got, p) {
		t.Fatalf("snapshot lost the placement: %v", err)
	}
	if v, _, _ := restored.GetMeta(ctx, "pool.id"); v != "snap" {
		t.Fatalf("snapshot lost meta: %q", v)
	}
}
