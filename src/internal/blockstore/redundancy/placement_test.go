package redundancy

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// The PlacementStore contract is package placementtest, run against both
// stores in placement_contract_test.go.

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
