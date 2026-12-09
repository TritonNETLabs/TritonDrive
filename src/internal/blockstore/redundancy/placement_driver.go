package redundancy

import (
	"context"

	"github.com/TritonNETLabs/TritonDrive/src/internal/dbdriver"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

// DurablePlacementStore is a PlacementStore that keeps its records and
// snapshots them for the pool's recovery.
type DurablePlacementStore interface {
	PlacementStore
	// SnapshotTo writes a consistent copy of every record to path, which
	// must not exist, in the portable snapshot format: a SQLite database
	// with SQLitePlacements' schema.
	SnapshotTo(ctx context.Context, path string) error
}

// PlacementDriver opens durable placement stores of one kind, and manages
// their locations (ADR-0016).
type PlacementDriver struct {
	dbdriver.Lifecycle
	Open func(ctx context.Context, location string) (DurablePlacementStore, error)
}

var placementDrivers = dbdriver.NewRegistry[PlacementDriver]("placement")

// RegisterPlacements adds a placement driver.
func RegisterPlacements(name string, d PlacementDriver) { placementDrivers.Register(name, d) }

// PlacementDriverNamed returns a registered placement driver; "" is
// dbdriver.Default.
func PlacementDriverNamed(name string) (PlacementDriver, error) { return placementDrivers.Get(name) }

func init() {
	RegisterPlacements("sqlite", PlacementDriver{Lifecycle: sqlitedb.Files{}, Open: func(ctx context.Context, path string) (DurablePlacementStore, error) {
		return OpenSQLitePlacements(ctx, path)
	}})
}
