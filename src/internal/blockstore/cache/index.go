package cache

import (
	"context"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

// indexMigrations is the schema history of the cache index. Append only.
var indexMigrations = []string{
	`CREATE TABLE entries (
		id        BLOB    PRIMARY KEY,
		size      INTEGER NOT NULL,
		dirty     INTEGER NOT NULL,
		profile   TEXT    NOT NULL,
		protected INTEGER NOT NULL DEFAULT 0,
		rank      INTEGER NOT NULL DEFAULT 0
	) WITHOUT ROWID;`,
}

// index is the cache's bookkeeping database. The dirty flag is the
// write-back journal: a row with dirty = 1 is a block acknowledged to the
// caller and not yet uploaded, so the index keeps full syncing.
type index struct {
	db *sqlitedb.DB
}

type indexRow struct {
	id        blockstore.BlockID
	size      int64
	dirty     bool
	profile   string
	protected bool
	rank      int64
}

func openIndex(ctx context.Context, path string) (*index, error) {
	db, err := sqlitedb.Open(path)
	if err != nil {
		return nil, err
	}
	if err := sqlitedb.Migrate(ctx, db, indexMigrations); err != nil {
		db.Close()
		return nil, err
	}
	return &index{db: db}, nil
}

func (x *index) close() error { return x.db.Close() }

func (x *index) insert(ctx context.Context, r indexRow) error {
	_, err := x.db.ExecContext(ctx,
		`INSERT INTO entries (id, size, dirty, profile, protected, rank) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET size = excluded.size, dirty = excluded.dirty,
		   profile = excluded.profile, protected = excluded.protected, rank = excluded.rank`,
		r.id[:], r.size, r.dirty, r.profile, r.protected, r.rank)
	return err
}

func (x *index) markClean(ctx context.Context, id blockstore.BlockID) error {
	_, err := x.db.ExecContext(ctx, `UPDATE entries SET dirty = 0 WHERE id = ?`, id[:])
	return err
}

// insertAll records many rows in one transaction.
func (x *index) insertAll(ctx context.Context, rows []indexRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO entries (id, size, dirty, profile, protected, rank) VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET size = excluded.size, dirty = excluded.dirty,
			   profile = excluded.profile, protected = excluded.protected, rank = excluded.rank`,
			r.id[:], r.size, r.dirty, r.profile, r.protected, r.rank); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// markCleanAll marks a pack's worth of blocks clean in one transaction.
func (x *index) markCleanAll(ctx context.Context, ids []blockstore.BlockID) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE entries SET dirty = 0 WHERE id = ?`, id[:]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (x *index) remove(ctx context.Context, id blockstore.BlockID) error {
	_, err := x.db.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, id[:])
	return err
}

// all returns every row, least recently used first within each segment.
func (x *index) all(ctx context.Context) ([]indexRow, error) {
	rows, err := x.db.QueryContext(ctx,
		`SELECT id, size, dirty, profile, protected, rank FROM entries ORDER BY protected, rank`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []indexRow
	for rows.Next() {
		var r indexRow
		var raw []byte
		if err := rows.Scan(&raw, &r.size, &r.dirty, &r.profile, &r.protected, &r.rank); err != nil {
			return nil, err
		}
		copy(r.id[:], raw)
		out = append(out, r)
	}
	return out, rows.Err()
}

// saveOrder records recency so eviction order survives a restart. It is
// written on Close only: losing it in a crash costs some hit ratio, nothing
// more.
func (x *index) saveOrder(ctx context.Context, rows []indexRow) error {
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `UPDATE entries SET protected = ?, rank = ? WHERE id = ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, r.protected, r.rank, r.id[:]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
