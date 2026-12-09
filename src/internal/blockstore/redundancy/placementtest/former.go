package placementtest

import (
	"errors"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// runFormer checks former shards (ADR-0052): a re-encoded block's old
// shards, kept until the grace has passed.
func runFormer(t *testing.T, open func(t *testing.T) redundancy.PlacementStore) {
	t.Run("Reencode", func(t *testing.T) {
		s := open(t)
		old := Sample(60, 3) // b0 and b1 stored, b2 missing; shard size 500
		now := time.Unix(1800000000, 0).UTC()
		next := Sample(60, 2)
		next.Profile, next.Generation = "mirror", 1
		for i := range next.Shards {
			next.Shards[i].ObjectID = backend.ObjectID("gen1-" + string(rune('0'+i)))
			next.Shards[i].Missing = false
		}
		if err := s.Reencode(ctx, next, old, now); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("re-encoding a block with no placement: %v", err)
		}
		if err := s.Put(ctx, old); err != nil {
			t.Fatal(err)
		}
		stale := old
		stale.Generation = 3
		if err := s.Reencode(ctx, next, stale, now); !errors.Is(err, blockstore.ErrNotFound) {
			t.Fatalf("re-encoding another generation: %v", err)
		}
		if got, _ := s.Get(ctx, old.ID); !Equal(got, old) {
			t.Fatalf("a refused re-encoding changed the placement: %+v", got)
		}
		if err := s.Reencode(ctx, next, old, now); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Get(ctx, old.ID); err != nil || !Equal(got, next) {
			t.Fatalf("after re-encoding: %+v, %v", got, err)
		}

		// The stored shards of the old generation are former; the missing
		// one is not.
		fs, err := s.Former(ctx, now.Add(time.Nanosecond), 0)
		if err != nil || len(fs) != 2 {
			t.Fatalf("former = %+v, %v", fs, err)
		}
		for _, f := range fs {
			if f.Block != old.ID || f.Size != old.ShardSize || !f.Retired.Equal(now) || (f.Backend != "b0" && f.Backend != "b1") {
				t.Fatalf("former shard = %+v", f)
			}
		}
		if fs, _ := s.Former(ctx, now, 0); len(fs) != 0 {
			t.Fatalf("former before the cutoff = %+v", fs)
		}
		if fs, _ := s.Former(ctx, now.Add(time.Hour), 1); len(fs) != 1 {
			t.Fatalf("former with a limit of 1 = %+v", fs)
		}
		kept, err := s.IsFormer(ctx, "b0", old.Shards[0].ObjectID)
		if err != nil || !kept {
			t.Fatalf("IsFormer of an old shard = %v, %v", kept, err)
		}
		if kept, _ := s.IsFormer(ctx, "b2", old.Shards[2].ObjectID); kept {
			t.Fatal("a shard missing from the old generation is former")
		}
		if kept, _ := s.IsFormer(ctx, "b1", old.Shards[0].ObjectID); kept {
			t.Fatal("IsFormer matched the object on another backend")
		}

		// The summary counts them on their backends.
		sum, err := s.Summary(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if sum.FormerShards != 2 || sum.FormerBytes != 1000 || sum.Backends["b0"].FormerBytes != 500 || sum.Backends["b0"].Bytes != 500 {
			t.Fatalf("summary = %+v", sum)
		}

		// Deleting the block leaves them, for the grace.
		if err := s.Delete(ctx, old.ID); err != nil {
			t.Fatal(err)
		}
		if fs, _ := s.Former(ctx, now.Add(time.Hour), 0); len(fs) != 2 {
			t.Fatalf("former after deleting the block = %+v", fs)
		}
		if err := s.ForgetFormer(ctx, "b0", old.Shards[0].ObjectID); err != nil {
			t.Fatal(err)
		}
		if err := s.ForgetFormer(ctx, "b0", "never"); err != nil {
			t.Fatalf("forgetting an unknown former shard: %v", err)
		}
		if kept, _ := s.IsFormer(ctx, "b0", old.Shards[0].ObjectID); kept {
			t.Fatal("a forgotten former shard is still former")
		}
		if fs, _ := s.Former(ctx, now.Add(time.Hour), 0); len(fs) != 1 || fs[0].Backend != "b1" {
			t.Fatalf("former after forgetting one = %+v", fs)
		}
	})
}
