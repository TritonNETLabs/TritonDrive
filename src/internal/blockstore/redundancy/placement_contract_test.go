package redundancy_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy/placementtest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb/watchtest"
)

func TestMemoryPlacementsContract(t *testing.T) {
	placementtest.Run(t, func(t *testing.T) redundancy.PlacementStore { return redundancy.NewMemoryPlacements() })
}

func TestSQLitePlacementsContract(t *testing.T) {
	placementtest.RunDurable(t, func(t *testing.T) placementtest.Durable {
		s, err := redundancy.OpenSQLitePlacements(context.Background(), filepath.Join(t.TempDir(), "placements.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}

// TestSQLitePlacementsWatched runs the contract with every change watched
// and cut all the while, as a pool's journal does (ADR-0066): the changes
// must rebuild the placements row for row.
func TestSQLitePlacementsWatched(t *testing.T) {
	placementtest.RunDurable(t, func(t *testing.T) placementtest.Durable {
		path := filepath.Join(t.TempDir(), "placements.db")
		start := watchtest.Check(t, path)
		s, err := redundancy.OpenSQLitePlacements(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		start()
		t.Cleanup(func() { s.Close() })
		return s
	})
}

func TestPlacementDrivers(t *testing.T) {
	ctx := context.Background()
	if _, err := redundancy.PlacementDriverNamed("nosuch"); err == nil {
		t.Fatal("found an unknown driver")
	}
	d, err := redundancy.PlacementDriverNamed("")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "placements.db")
	s, err := d.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.SetMeta(ctx, "k", "v")
	s.Close()
	if ok, _ := d.Exists(ctx, path); !ok {
		t.Fatal("Exists = false after open")
	}
}
