package redundancy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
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

	// 2: packs of small blocks (ADR-0022). A pack is a placement with pack
	// set, its live pieces counted on it; retired is when it lost its last
	// piece (0 while it has some).
	`ALTER TABLE placements ADD COLUMN pack        INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE placements ADD COLUMN live_pieces INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE placements ADD COLUMN live_bytes  INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE placements ADD COLUMN retired     INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE pieces (
		id   BLOB    PRIMARY KEY,
		pack BLOB    NOT NULL,
		off  INTEGER NOT NULL,
		size INTEGER NOT NULL
	) WITHOUT ROWID;
	CREATE INDEX pieces_by_pack ON pieces (pack, off);
	CREATE INDEX packs_by_age   ON placements (retired, created_at) WHERE pack = 1;`,

	// 3: lost blocks (ADR-0040): too few shards left to rebuild, since when.
	// They go with their placement.
	`CREATE TABLE lost (
		block_id BLOB    PRIMARY KEY REFERENCES placements(id) ON DELETE CASCADE,
		since    INTEGER NOT NULL
	) WITHOUT ROWID;`,

	// 4: former shards (ADR-0052): a re-encoded block's old shards, kept
	// until retired longer than the grace. Not tied to the placement: they
	// outlive it if the block is deleted meanwhile.
	`CREATE TABLE former_shards (
		backend   TEXT    NOT NULL,
		object_id TEXT    NOT NULL,
		block_id  BLOB    NOT NULL,
		size      INTEGER NOT NULL,
		retired   INTEGER NOT NULL,
		PRIMARY KEY (backend, object_id)
	) WITHOUT ROWID;
	CREATE INDEX former_by_age ON former_shards (retired);`,
}

// The lookups every block read makes, prepared once (ADR-0016).
const (
	getPlacement = `SELECT size, profile, scheme, data_shards, parity_shards, shard_size, generation, created_at, pack
		FROM placements WHERE id = ?`
	getShards = `SELECT idx, backend, object_id, checksum, missing FROM shards WHERE block_id = ? ORDER BY idx`
	getPiece  = `SELECT pack, off, size FROM pieces WHERE id = ?`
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
	if err := db.Prepare(ctx, true, getPlacement, getShards, getPiece); err != nil {
		db.Close()
		return nil, err
	}
	return &SQLitePlacements{db: db}, nil
}

// row runs a prepared single-row query inside a read transaction.
func (s *SQLitePlacements) row(ctx context.Context, tx *sql.Tx, query string, args ...any) *sql.Row {
	if st := s.db.Stmt(ctx, tx, true, query); st != nil {
		return st.QueryRowContext(ctx, args...)
	}
	return tx.QueryRowContext(ctx, query, args...)
}

// getIn reads a placement inside tx.
func (s *SQLitePlacements) getIn(ctx context.Context, tx *sql.Tx, id blockstore.BlockID) (Placement, error) {
	p := Placement{ID: id}
	var created int64
	err := s.row(ctx, tx, getPlacement, id[:]).
		Scan(&p.Size, &p.Profile, &p.Scheme, &p.DataShards, &p.ParityShards, &p.ShardSize, &p.Generation, &created, &p.Pack)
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
	return s.getIn(ctx, tx, id)
}

// Locate implements PlacementStore.
func (s *SQLitePlacements) Locate(ctx context.Context, id blockstore.BlockID) (Placement, *Piece, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Placement{}, nil, err
	}
	defer tx.Rollback()
	p, err := s.getIn(ctx, tx, id)
	if !errors.Is(err, blockstore.ErrNotFound) {
		return p, nil, err
	}
	pc := Piece{ID: id}
	var pack []byte
	err = s.row(ctx, tx, getPiece, id[:]).Scan(&pack, &pc.Offset, &pc.Size)
	if errors.Is(err, sql.ErrNoRows) {
		return Placement{}, nil, fmt.Errorf("placement %s: %w", id, blockstore.ErrNotFound)
	}
	if err != nil {
		return Placement{}, nil, fmt.Errorf("piece %s: %w", id, err)
	}
	copy(pc.Pack[:], pack)
	p, err = s.getIn(ctx, tx, pc.Pack)
	if err != nil {
		return Placement{}, nil, fmt.Errorf("piece %s: its pack: %w", id, err)
	}
	return p, &pc, nil
}

// putIn writes a placement and its shards inside tx, replacing any earlier
// record of the same id. A pack's piece counts and retirement are kept.
func putIn(ctx context.Context, tx *sql.Tx, p Placement) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO placements (id, size, profile, scheme, data_shards, parity_shards, shard_size, generation, created_at, pack)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET
		   size = excluded.size, profile = excluded.profile, scheme = excluded.scheme,
		   data_shards = excluded.data_shards, parity_shards = excluded.parity_shards,
		   shard_size = excluded.shard_size, generation = excluded.generation,
		   created_at = excluded.created_at, pack = excluded.pack`,
		p.ID[:], p.Size, p.Profile, string(p.Scheme), p.DataShards, p.ParityShards, p.ShardSize, p.Generation, p.CreatedAt.UnixNano(), p.Pack)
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
	return nil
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
	if err := putIn(ctx, tx, p); err != nil {
		return err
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

// Reencode implements PlacementStore.
func (s *SQLitePlacements) Reencode(ctx context.Context, p, old Placement, now time.Time) error {
	if err := validatePlacement(p); err != nil {
		return err
	}
	if p.ID != old.ID {
		return fmt.Errorf("placement %s: re-encoded as %s", old.ID, p.ID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var gen int
	err = tx.QueryRowContext(ctx, `SELECT generation FROM placements WHERE id = ?`, p.ID[:]).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) || err == nil && gen != old.Generation {
		return fmt.Errorf("placement %s generation %d: %w", p.ID, old.Generation, blockstore.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("placement %s: %w", p.ID, err)
	}
	if err := putIn(ctx, tx, p); err != nil {
		return err
	}
	for _, l := range old.Shards {
		if l.Missing {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO former_shards (backend, object_id, block_id, size, retired) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (backend, object_id) DO NOTHING`, l.BackendName, string(l.ObjectID), p.ID[:], old.ShardSize, now.UnixNano()); err != nil {
			return fmt.Errorf("placement %s former shards: %w", p.ID, err)
		}
	}
	return tx.Commit()
}

// Former implements PlacementStore.
func (s *SQLitePlacements) Former(ctx context.Context, cutoff time.Time, limit int) ([]FormerShard, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT backend, object_id, block_id, size, retired FROM former_shards
		WHERE retired < ? ORDER BY retired LIMIT ?`, cutoff.UnixNano(), sqlLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FormerShard
	for rows.Next() {
		var f FormerShard
		var obj string
		var id []byte
		var retired int64
		if err := rows.Scan(&f.Backend, &obj, &id, &f.Size, &retired); err != nil {
			return nil, err
		}
		f.Object = backend.ObjectID(obj)
		copy(f.Block[:], id)
		f.Retired = time.Unix(0, retired).UTC()
		out = append(out, f)
	}
	return out, rows.Err()
}

// IsFormer implements PlacementStore.
func (s *SQLitePlacements) IsFormer(ctx context.Context, name string, obj backend.ObjectID) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM former_shards WHERE backend = ? AND object_id = ?`, name, string(obj)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ForgetFormer implements PlacementStore.
func (s *SQLitePlacements) ForgetFormer(ctx context.Context, name string, obj backend.ObjectID) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM former_shards WHERE backend = ? AND object_id = ?`, name, string(obj)); err != nil {
		return fmt.Errorf("former shard %s on %s: %w", obj, name, err)
	}
	return nil
}

// MarkLost implements PlacementStore.
func (s *SQLitePlacements) MarkLost(ctx context.Context, id blockstore.BlockID, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO lost (block_id, since) SELECT id, ? FROM placements WHERE id = ?
		ON CONFLICT (block_id) DO NOTHING`, at.UnixNano(), id[:]); err != nil {
		return fmt.Errorf("lost %s: %w", id, err)
	}
	return nil
}

// MarkFound implements PlacementStore.
func (s *SQLitePlacements) MarkFound(ctx context.Context, id blockstore.BlockID) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM lost WHERE block_id = ?`, id[:]); err != nil {
		return fmt.Errorf("found %s: %w", id, err)
	}
	return nil
}

// ListLost implements PlacementStore.
func (s *SQLitePlacements) ListLost(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.ids(ctx, `SELECT block_id FROM lost WHERE block_id > ? ORDER BY block_id LIMIT ?`, after[:], sqlLimit(limit))
}

// ---- Packs ---------------------------------------------------------------------

// addPiece records a piece inside tx unless it is recorded already, and
// counts it on its pack.
func addPiece(ctx context.Context, tx *sql.Tx, pc Piece) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO pieces (id, pack, off, size) VALUES (?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		pc.ID[:], pc.Pack[:], pc.Offset, pc.Size)
	if err != nil {
		return fmt.Errorf("piece %s: %w", pc.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE placements SET live_pieces = live_pieces + 1, live_bytes = live_bytes + ?, retired = 0 WHERE id = ?`,
		pc.Size, pc.Pack[:])
	return err
}

// retireEmpty retires the listed packs that have no pieces left.
func retireEmpty(ctx context.Context, tx *sql.Tx, packs []blockstore.BlockID, now time.Time) error {
	for _, id := range packs {
		if _, err := tx.ExecContext(ctx, `UPDATE placements SET retired = ? WHERE id = ? AND pack = 1 AND live_pieces = 0 AND retired = 0`,
			now.UnixNano(), id[:]); err != nil {
			return err
		}
	}
	return nil
}

// PutPack implements PlacementStore.
func (s *SQLitePlacements) PutPack(ctx context.Context, pack Placement, pieces []Piece) error {
	pack.Pack = true
	if err := validatePack(pack, pieces); err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM placements WHERE id = ?`, pack.ID[:]).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if err := putIn(ctx, tx, pack); err != nil {
				return err
			}
		}
		for _, pc := range pieces {
			if err := addPiece(ctx, tx, pc); err != nil {
				return err
			}
		}
		return retireEmpty(ctx, tx, []blockstore.BlockID{pack.ID}, pack.CreatedAt)
	})
}

// DeletePiece implements PlacementStore.
func (s *SQLitePlacements) DeletePiece(ctx context.Context, id blockstore.BlockID, now time.Time) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		var pack []byte
		var size int64
		err := tx.QueryRowContext(ctx, `DELETE FROM pieces WHERE id = ? RETURNING pack, size`, id[:]).Scan(&pack, &size)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("piece %s: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE placements SET live_pieces = live_pieces - 1, live_bytes = live_bytes - ? WHERE id = ?`,
			size, pack); err != nil {
			return err
		}
		var p blockstore.BlockID
		copy(p[:], pack)
		return retireEmpty(ctx, tx, []blockstore.BlockID{p}, now)
	})
}

// Pieces implements PlacementStore.
func (s *SQLitePlacements) Pieces(ctx context.Context, pack blockstore.BlockID) ([]Piece, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, off, size FROM pieces WHERE pack = ? ORDER BY off`, pack[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Piece
	for rows.Next() {
		pc := Piece{Pack: pack}
		var raw []byte
		if err := rows.Scan(&raw, &pc.Offset, &pc.Size); err != nil {
			return nil, err
		}
		copy(pc.ID[:], raw)
		out = append(out, pc)
	}
	return out, rows.Err()
}

// MovePieces implements PlacementStore.
func (s *SQLitePlacements) MovePieces(ctx context.Context, pack Placement, moves []Move, now time.Time) (int, error) {
	pack.Pack = true
	pieces := make([]Piece, len(moves))
	for i, m := range moves {
		pieces[i] = m.Piece
	}
	if err := validatePack(pack, pieces); err != nil {
		return 0, err
	}
	moved := 0
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		moved = 0
		if err := putIn(ctx, tx, pack); err != nil {
			return err
		}
		touched := []blockstore.BlockID{pack.ID}
		for _, m := range moves {
			res, err := tx.ExecContext(ctx, `UPDATE pieces SET pack = ?, off = ? WHERE id = ? AND pack = ?`,
				pack.ID[:], m.Offset, m.ID[:], m.From[:])
			if err != nil {
				return fmt.Errorf("piece %s: %w", m.ID, err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue // deleted, or moved by someone else, meanwhile
			}
			moved++
			for _, q := range []struct {
				id   blockstore.BlockID
				sign int64
			}{{m.From, -1}, {pack.ID, 1}} {
				if _, err := tx.ExecContext(ctx, `UPDATE placements SET live_pieces = live_pieces + ?, live_bytes = live_bytes + ? WHERE id = ?`,
					q.sign, q.sign*m.Size, q.id[:]); err != nil {
					return err
				}
			}
			touched = append(touched, m.From)
		}
		return retireEmpty(ctx, tx, touched, now)
	})
	return moved, err
}

// SparsePacks implements PlacementStore.
func (s *SQLitePlacements) SparsePacks(ctx context.Context, fraction float64, limit int) ([]PackUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, size, profile, live_bytes, live_pieces FROM placements
		WHERE pack = 1 AND retired = 0 AND live_bytes < size * ? ORDER BY created_at LIMIT ?`, fraction, sqlLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PackUsage
	for rows.Next() {
		var u PackUsage
		var raw []byte
		if err := rows.Scan(&raw, &u.Size, &u.Profile, &u.LiveBytes, &u.LivePieces); err != nil {
			return nil, err
		}
		copy(u.ID[:], raw)
		out = append(out, u)
	}
	return out, rows.Err()
}

// Retired implements PlacementStore.
func (s *SQLitePlacements) Retired(ctx context.Context, cutoff time.Time, limit int) ([]blockstore.BlockID, error) {
	return s.ids(ctx, `SELECT id FROM placements WHERE pack = 1 AND retired > 0 AND retired < ? ORDER BY retired LIMIT ?`,
		cutoff.UnixNano(), sqlLimit(limit))
}

// ListVisible implements PlacementStore.
func (s *SQLitePlacements) ListVisible(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.ids(ctx, `SELECT id FROM (SELECT id FROM placements WHERE pack = 0 AND id > ?
		UNION ALL SELECT id FROM pieces WHERE id > ?) ORDER BY id LIMIT ?`, after[:], after[:], sqlLimit(limit))
}

// ---- Listings ----------------------------------------------------------------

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
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0),
		COALESCE(SUM(pack), 0), COALESCE(SUM(CASE WHEN pack = 1 THEN size ELSE 0 END), 0), COALESCE(SUM(pack = 1 AND retired > 0), 0)
		FROM placements`).
		Scan(&sum.Blocks, &sum.LogicalBytes, &sum.Packs, &sum.PackBytes, &sum.RetiredPacks); err != nil {
		return Summary{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM pieces`).
		Scan(&sum.Pieces, &sum.PieceBytes); err != nil {
		return Summary{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT block_id) FROM shards WHERE missing = 1`).
		Scan(&sum.DegradedBlocks); err != nil {
		return Summary{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM lost`).Scan(&sum.LostBlocks); err != nil {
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
	rows, err = s.db.QueryContext(ctx, `SELECT backend, COUNT(*), SUM(size) FROM former_shards GROUP BY backend`)
	if err != nil {
		return Summary{}, err
	}
	for rows.Next() {
		var name string
		var n, bytes int64
		if err := rows.Scan(&name, &n, &bytes); err != nil {
			rows.Close()
			return Summary{}, err
		}
		u := sum.Backends[name]
		u.FormerBytes = bytes
		sum.Backends[name] = u
		sum.FormerShards += n
		sum.FormerBytes += bytes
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
