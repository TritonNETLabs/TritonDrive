package redundancy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNET/TritonDrive/src/internal/sqlitedb"
)

// placementMigrations is the schema history of the placement database.
// Append only once a release has shipped; never edit a shipped migration.
var placementMigrations = []string{
	`CREATE TABLE meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	) WITHOUT ROWID;
	CREATE TABLE placements (
		id            BLOB    PRIMARY KEY,
		size          INTEGER NOT NULL,
		profile       TEXT    NOT NULL,
		scheme        TEXT    NOT NULL,
		data_shards   INTEGER NOT NULL,
		parity_shards INTEGER NOT NULL,
		shard_size    INTEGER NOT NULL,
		generation    INTEGER NOT NULL,
		created_at    INTEGER NOT NULL
	) WITHOUT ROWID;
	CREATE TABLE shards (
		block_id  BLOB    NOT NULL REFERENCES placements(id) ON DELETE CASCADE,
		idx       INTEGER NOT NULL,
		backend   TEXT    NOT NULL,
		object_id TEXT    NOT NULL,
		checksum  BLOB    NOT NULL,
		missing   INTEGER NOT NULL,
		PRIMARY KEY (block_id, idx)
	) WITHOUT ROWID;
	CREATE INDEX shards_by_backend ON shards (backend, block_id) WHERE missing = 0;
	CREATE INDEX shards_missing    ON shards (block_id)          WHERE missing = 1;`,
}

// The lookup every block read makes, prepared once (ADR-0016).
const (
	getPlacement = `SELECT size, profile, scheme, data_shards, parity_shards, shard_size, generation, created_at
		FROM placements WHERE id = ?`
	getShards = `SELECT idx, backend, object_id, checksum, missing FROM shards WHERE block_id = ? ORDER BY idx`
)

// SQLitePlacements is the durable PlacementStore: Layer 1's own SQLite
// database, separate from the Layer 3 metadata store.
type SQLitePlacements struct {
	db *sqlitedb.DB
}

// OpenSQLitePlacements opens or creates the placement database at path.
func OpenSQLitePlacements(ctx context.Context, path string) (*SQLitePlacements, error) {
	db, err := sqlitedb.Open(path)
	if err != nil {
		return nil, err
	}
	if err := sqlitedb.Migrate(ctx, db, placementMigrations); err != nil {
		db.Close()
		return nil, err
	}
	if err := db.Prepare(ctx, true, getPlacement, getShards); err != nil {
		db.Close()
		return nil, err
	}
	return &SQLitePlacements{db: db}, nil
}

// Get implements PlacementStore.
func (s *SQLitePlacements) Get(ctx context.Context, id blockstore.BlockID) (Placement, error) {
	// One read transaction, so the block row and its shard rows come from
	// the same snapshot even if a Put of the same block commits in between.
	// It runs on a reader: block reads proceed in parallel, and during
	// writes.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Placement{}, err
	}
	defer tx.Rollback()

	p := Placement{ID: id}
	var created int64
	var row *sql.Row
	if st := s.db.Stmt(ctx, tx, true, getPlacement); st != nil {
		row = st.QueryRowContext(ctx, id[:])
	} else {
		row = tx.QueryRowContext(ctx, getPlacement, id[:])
	}
	err = row.Scan(&p.Size, &p.Profile, &p.Scheme, &p.DataShards, &p.ParityShards, &p.ShardSize, &p.Generation, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Placement{}, fmt.Errorf("placement %s: %w", id, blockstore.ErrNotFound)
	}
	if err != nil {
		return Placement{}, fmt.Errorf("placement %s: %w", id, err)
	}
	p.CreatedAt = time.Unix(0, created).UTC()

	var rows *sql.Rows
	if st := s.db.Stmt(ctx, tx, true, getShards); st != nil {
		rows, err = st.QueryContext(ctx, id[:])
	} else {
		rows, err = tx.QueryContext(ctx, getShards, id[:])
	}
	if err != nil {
		return Placement{}, fmt.Errorf("placement %s shards: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var loc ShardLocation
		var obj string
		var sum []byte
		if err := rows.Scan(&loc.Index, &loc.BackendName, &obj, &sum, &loc.Missing); err != nil {
			return Placement{}, fmt.Errorf("placement %s shards: %w", id, err)
		}
		loc.ObjectID = backend.ObjectID(obj)
		copy(loc.Checksum[:], sum)
		p.Shards = append(p.Shards, loc)
	}
	if err := rows.Err(); err != nil {
		return Placement{}, fmt.Errorf("placement %s shards: %w", id, err)
	}
	if err := validatePlacement(p); err != nil {
		return Placement{}, fmt.Errorf("corrupt placement record: %w", err)
	}
	return p, nil
}

// Put implements PlacementStore.
func (s *SQLitePlacements) Put(ctx context.Context, p Placement) error {
	if err := validatePlacement(p); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO placements (id, size, profile, scheme, data_shards, parity_shards, shard_size, generation, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET
		   size = excluded.size, profile = excluded.profile, scheme = excluded.scheme,
		   data_shards = excluded.data_shards, parity_shards = excluded.parity_shards,
		   shard_size = excluded.shard_size, generation = excluded.generation,
		   created_at = excluded.created_at`,
		p.ID[:], p.Size, p.Profile, string(p.Scheme), p.DataShards, p.ParityShards, p.ShardSize, p.Generation, p.CreatedAt.UnixNano())
	if err != nil {
		return fmt.Errorf("placement %s: %w", p.ID, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM shards WHERE block_id = ?`, p.ID[:]); err != nil {
		return fmt.Errorf("placement %s: %w", p.ID, err)
	}
	for _, loc := range p.Shards {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO shards (block_id, idx, backend, object_id, checksum, missing) VALUES (?, ?, ?, ?, ?, ?)`,
			p.ID[:], loc.Index, loc.BackendName, string(loc.ObjectID), loc.Checksum[:], loc.Missing)
		if err != nil {
			return fmt.Errorf("placement %s shard %d: %w", p.ID, loc.Index, err)
		}
	}
	return tx.Commit()
}

// Delete implements PlacementStore.
func (s *SQLitePlacements) Delete(ctx context.Context, id blockstore.BlockID) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM placements WHERE id = ?`, id[:]); err != nil {
		return fmt.Errorf("placement %s: %w", id, err)
	}
	return nil
}

func (s *SQLitePlacements) ids(ctx context.Context, query string, args ...any) ([]blockstore.BlockID, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []blockstore.BlockID
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var id blockstore.BlockID
		copy(id[:], raw)
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func sqlLimit(limit int) int {
	if limit <= 0 {
		return -1 // SQLite: no limit
	}
	return limit
}

// List implements PlacementStore.
func (s *SQLitePlacements) List(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.ids(ctx, `SELECT id FROM placements WHERE id > ? ORDER BY id LIMIT ?`, after[:], sqlLimit(limit))
}

// ListByBackend implements PlacementStore.
func (s *SQLitePlacements) ListByBackend(ctx context.Context, name string, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.ids(ctx, `SELECT DISTINCT block_id FROM shards
		WHERE backend = ? AND missing = 0 AND block_id > ? ORDER BY block_id LIMIT ?`, name, after[:], sqlLimit(limit))
}

// ListDegraded implements PlacementStore.
func (s *SQLitePlacements) ListDegraded(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.ids(ctx, `SELECT DISTINCT block_id FROM shards
		WHERE missing = 1 AND block_id > ? ORDER BY block_id LIMIT ?`, after[:], sqlLimit(limit))
}

// Summary implements PlacementStore. It scans the whole database; it is for
// start-up accounting and status, not the data path.
func (s *SQLitePlacements) Summary(ctx context.Context) (Summary, error) {
	sum := Summary{Backends: map[string]BackendUsage{}, Profiles: map[string]ProfileUsage{}}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM placements`).
		Scan(&sum.Blocks, &sum.LogicalBytes); err != nil {
		return Summary{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT block_id) FROM shards WHERE missing = 1`).
		Scan(&sum.DegradedBlocks); err != nil {
		return Summary{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.backend, COUNT(*), SUM(p.shard_size)
		FROM shards s JOIN placements p ON p.id = s.block_id WHERE s.missing = 0 GROUP BY s.backend`)
	if err != nil {
		return Summary{}, err
	}
	for rows.Next() {
		var name string
		var u BackendUsage
		if err := rows.Scan(&name, &u.Shards, &u.Bytes); err != nil {
			rows.Close()
			return Summary{}, err
		}
		sum.Backends[name] = u
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Summary{}, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT profile, COUNT(*), SUM(size) FROM placements GROUP BY profile`)
	if err != nil {
		return Summary{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var u ProfileUsage
		if err := rows.Scan(&name, &u.Blocks, &u.Bytes); err != nil {
			return Summary{}, err
		}
		sum.Profiles[name] = u
	}
	return sum, rows.Err()
}

// GetMeta implements PlacementStore.
func (s *SQLitePlacements) GetMeta(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// SetMeta implements PlacementStore.
func (s *SQLitePlacements) SetMeta(ctx context.Context, key, value string) error {
	var err error
	if value == "" {
		_, err = s.db.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key)
	} else {
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	}
	return err
}

// SnapshotTo writes a consistent copy of the database to path, which must
// not exist. It copies from a read snapshot, so writers are not blocked.
func (s *SQLitePlacements) SnapshotTo(ctx context.Context, path string) error {
	if err := s.db.SnapshotTo(ctx, path); err != nil {
		return fmt.Errorf("snapshot placements: %w", err)
	}
	return nil
}

// Close implements PlacementStore.
func (s *SQLitePlacements) Close() error { return s.db.Close() }
