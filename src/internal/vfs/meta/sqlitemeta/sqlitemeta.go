// Package sqlitemeta is the SQLite driver of the namespace store (package
// meta), registered as "sqlite". Lookups, listings and stats run on the
// database's parallel readers; changes are transactions on its single
// writer. Its database file is also the portable snapshot format every
// namespace driver writes and reads.
package sqlitemeta

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/sqlitedb"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/meta"
)

func init() {
	meta.Register("sqlite", meta.Driver{Lifecycle: sqlitedb.Files{}, Open: func(ctx context.Context, path string, opts meta.Options) (meta.Store, error) {
		return Open(ctx, path, opts)
	}})
}

// migrations is the schema history. Append only once a release has shipped.
var migrations = []string{
	`CREATE TABLE volumes (
		id      INTEGER PRIMARY KEY,
		name    TEXT    NOT NULL UNIQUE,
		profile TEXT    NOT NULL,
		quota   INTEGER NOT NULL,
		used    INTEGER NOT NULL DEFAULT 0,
		root    INTEGER NOT NULL DEFAULT 0,
		created INTEGER NOT NULL
	);
	CREATE TABLE inodes (
		id      INTEGER PRIMARY KEY,
		volume  INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
		parent  INTEGER NOT NULL,
		name    TEXT    NOT NULL,
		kind    INTEGER NOT NULL,
		mode    INTEGER NOT NULL,
		size    INTEGER NOT NULL DEFAULT 0,
		mtime   INTEGER NOT NULL,
		ctime   INTEGER NOT NULL,
		content BLOB
	);
	CREATE UNIQUE INDEX inodes_by_name ON inodes (parent, name) WHERE parent <> 0;
	CREATE INDEX inodes_by_volume ON inodes (volume);
	CREATE TABLE blocks   (id BLOB PRIMARY KEY, refs    INTEGER NOT NULL) WITHOUT ROWID;
	CREATE TABLE pins     (id BLOB PRIMARY KEY, expires INTEGER NOT NULL) WITHOUT ROWID;
	CREATE TABLE released (id BLOB PRIMARY KEY, at      INTEGER NOT NULL) WITHOUT ROWID;`,

	// 2: inode ids are never reused. Without AUTOINCREMENT SQLite hands
	// the id of a deleted newest row to the next one, and a file handle a
	// client keeps -- NFS handles name inodes -- would reach the new file.
	`CREATE TABLE inodes_new (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		volume  INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
		parent  INTEGER NOT NULL,
		name    TEXT    NOT NULL,
		kind    INTEGER NOT NULL,
		mode    INTEGER NOT NULL,
		size    INTEGER NOT NULL DEFAULT 0,
		mtime   INTEGER NOT NULL,
		ctime   INTEGER NOT NULL,
		content BLOB
	);
	INSERT INTO inodes_new (id, volume, parent, name, kind, mode, size, mtime, ctime, content)
		SELECT id, volume, parent, name, kind, mode, size, mtime, ctime, content FROM inodes;
	DROP TABLE inodes;
	ALTER TABLE inodes_new RENAME TO inodes;
	CREATE UNIQUE INDEX inodes_by_name ON inodes (parent, name) WHERE parent <> 0;
	CREATE INDEX inodes_by_volume ON inodes (volume);`,
}

// Store is the SQLite namespace store.
type Store struct {
	db       *sqlitedb.DB
	blocksOf meta.BlocksOf
	now      func() time.Time
}

var _ meta.Store = (*Store)(nil)

// Open opens or creates the database at path.
func Open(ctx context.Context, path string, opts meta.Options) (*Store, error) {
	if opts.BlocksOf == nil {
		return nil, errors.New("meta: no content decoder")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	db, err := sqlitedb.Open(path)
	if err != nil {
		return nil, err
	}
	if err := sqlitedb.Migrate(ctx, db, migrations); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, blocksOf: opts.BlocksOf, now: opts.Now}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SnapshotTo implements meta.Store.
func (s *Store) SnapshotTo(ctx context.Context, path string) error {
	if err := s.db.SnapshotTo(ctx, path); err != nil {
		return fmt.Errorf("meta: %w", err)
	}
	return nil
}

func ts(t time.Time) int64     { return t.UnixNano() }
func fromTS(n int64) time.Time { return time.Unix(0, n).UTC() }
func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// ---- Volumes -------------------------------------------------------------------

// CreateVolume implements meta.Store.
func (s *Store) CreateVolume(ctx context.Context, name, profile string, quota int64) (meta.Volume, error) {
	now := s.now()
	var v meta.Volume
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO volumes (name, profile, quota, created) VALUES (?, ?, ?, ?)`,
			name, profile, quota, ts(now))
		if isUnique(err) {
			return fmt.Errorf("%w: volume %q", meta.ErrExist, name)
		}
		if err != nil {
			return err
		}
		vid, _ := res.LastInsertId()
		res, err = tx.ExecContext(ctx, `INSERT INTO inodes (volume, parent, name, kind, mode, mtime, ctime) VALUES (?, 0, '', ?, ?, ?, ?)`,
			vid, meta.Dir, 0o755, ts(now), ts(now))
		if err != nil {
			return err
		}
		root, _ := res.LastInsertId()
		if _, err := tx.ExecContext(ctx, `UPDATE volumes SET root = ? WHERE id = ?`, root, vid); err != nil {
			return err
		}
		v = meta.Volume{ID: vid, Name: name, Profile: profile, Quota: quota, Root: root, Created: fromTS(ts(now))}
		return nil
	})
	return v, err
}

const volumeCols = `id, name, profile, quota, used, root, created`

func scanVolume(row interface{ Scan(...any) error }) (meta.Volume, error) {
	var v meta.Volume
	var created int64
	err := row.Scan(&v.ID, &v.Name, &v.Profile, &v.Quota, &v.Used, &v.Root, &created)
	v.Created = fromTS(created)
	return v, err
}

// Volume implements meta.Store.
func (s *Store) Volume(ctx context.Context, name string) (meta.Volume, error) {
	v, err := scanVolume(s.db.QueryRowContext(ctx, `SELECT `+volumeCols+` FROM volumes WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Volume{}, fmt.Errorf("%w: volume %q", meta.ErrNotExist, name)
	}
	return v, err
}

// VolumeByID implements meta.Store.
func (s *Store) VolumeByID(ctx context.Context, id int64) (meta.Volume, error) {
	v, err := scanVolume(s.db.QueryRowContext(ctx, `SELECT `+volumeCols+` FROM volumes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Volume{}, fmt.Errorf("%w: volume %d", meta.ErrNotExist, id)
	}
	return v, err
}

// Volumes implements meta.Store.
func (s *Store) Volumes(ctx context.Context) ([]meta.Volume, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+volumeCols+` FROM volumes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []meta.Volume
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetQuota implements meta.Store.
func (s *Store) SetQuota(ctx context.Context, id int64, quota int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET quota = ? WHERE id = ?`, quota, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: volume %d", meta.ErrNotExist, id)
	}
	return nil
}

// ---- Inodes --------------------------------------------------------------------

const inodeCols = `id, volume, parent, name, kind, mode, size, mtime, ctime, content`

func scanInode(row interface{ Scan(...any) error }) (meta.Inode, error) {
	var n meta.Inode
	var mt, ct int64
	err := row.Scan(&n.ID, &n.Volume, &n.Parent, &n.Name, &n.Kind, &n.Mode, &n.Size, &mt, &ct, &n.Content)
	n.MTime, n.CTime = fromTS(mt), fromTS(ct)
	return n, err
}

// querier is a reader pool or a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func inodes(ctx context.Context, q querier, query string, args ...any) ([]meta.Inode, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []meta.Inode
	for rows.Next() {
		n, err := scanInode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Get implements meta.Store.
func (s *Store) Get(ctx context.Context, id int64) (meta.Inode, error) {
	n, err := scanInode(s.db.QueryRowContext(ctx, `SELECT `+inodeCols+` FROM inodes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Inode{}, fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
	}
	return n, err
}

// Lookup implements meta.Store.
func (s *Store) Lookup(ctx context.Context, parent int64, name string) (meta.Inode, error) {
	n, err := scanInode(s.db.QueryRowContext(ctx, `SELECT `+inodeCols+` FROM inodes WHERE parent = ? AND name = ?`, parent, name))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Inode{}, fmt.Errorf("%w: %q", meta.ErrNotExist, name)
	}
	return n, err
}

// Children implements meta.Store.
func (s *Store) Children(ctx context.Context, parent int64) ([]meta.Inode, error) {
	return inodes(ctx, s.db, `SELECT `+inodeCols+` FROM inodes WHERE parent = ? ORDER BY name`, parent)
}

// VolumeFiles implements meta.Store.
func (s *Store) VolumeFiles(ctx context.Context, volume int64) ([]meta.Inode, error) {
	return inodes(ctx, s.db, `SELECT `+inodeCols+` FROM inodes WHERE volume = ? AND content IS NOT NULL`, volume)
}

// checkDir fails unless id is a directory of the volume, inside tx.
func checkDir(ctx context.Context, tx *sql.Tx, volume, id int64) error {
	var kind meta.Kind
	err := tx.QueryRowContext(ctx, `SELECT kind FROM inodes WHERE id = ? AND volume = ?`, id, volume).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: directory %d", meta.ErrNotExist, id)
	}
	if err != nil {
		return err
	}
	if kind != meta.Dir {
		return fmt.Errorf("%w: inode %d", meta.ErrNotDir, id)
	}
	return nil
}

// Create implements meta.Store.
func (s *Store) Create(ctx context.Context, volume, parent int64, name string, kind meta.Kind, mode uint32) (meta.Inode, error) {
	now := s.now()
	var n meta.Inode
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := checkDir(ctx, tx, volume, parent); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO inodes (volume, parent, name, kind, mode, size, mtime, ctime, content) VALUES (?, ?, ?, ?, ?, 0, ?, ?, NULL)`,
			volume, parent, name, kind, mode, ts(now), ts(now))
		if isUnique(err) {
			return fmt.Errorf("%w: %q", meta.ErrExist, name)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET mtime = ?, ctime = ? WHERE id = ?`, ts(now), ts(now), parent); err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		t := fromTS(ts(now))
		n = meta.Inode{ID: id, Volume: volume, Parent: parent, Name: name, Kind: kind, Mode: mode, MTime: t, CTime: t}
		return nil
	})
	return n, err
}

// SetAttr implements meta.Store.
func (s *Store) SetAttr(ctx context.Context, id int64, mode uint32, mtime time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE inodes SET mode = ?, mtime = ?, ctime = ? WHERE id = ?`,
		mode, ts(mtime), ts(s.now()), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
	}
	return nil
}

// ---- Changes that move block references --------------------------------------

// Apply implements meta.Store.
func (s *Store) Apply(ctx context.Context, c meta.Change) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error { return s.apply(ctx, tx, c) })
}

func (s *Store) apply(ctx context.Context, tx *sql.Tx, c meta.Change) error {
	now := s.now()
	var delta int64
	removed := append([]blockstore.BlockID(nil), c.Removed...)

	if u := c.Content; u != nil {
		var size int64
		var old []byte
		err := tx.QueryRowContext(ctx, `SELECT size, content FROM inodes WHERE id = ? AND volume = ? AND kind = ?`, u.Inode, c.Volume, meta.File).Scan(&size, &old)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: file %d", meta.ErrNotExist, u.Inode)
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(old, u.Old) {
			return fmt.Errorf("%w: inode %d", meta.ErrConflict, u.Inode)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET size = ?, content = ?, mtime = ?, ctime = ? WHERE id = ?`,
			u.Size, u.Content, ts(u.MTime), ts(now), u.Inode); err != nil {
			return err
		}
		delta += u.Size - size
	}

	var gone []meta.Inode
	for _, id := range c.Delete {
		sub, err := subtree(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(sub) == 0 {
			return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
		}
		if c.RequireEmpty && len(sub) > 1 {
			return fmt.Errorf("%w: inode %d", meta.ErrNotEmpty, id)
		}
		gone = append(gone, sub...)
	}
	if c.DropVolume {
		all, err := inodes(ctx, tx, `SELECT `+inodeCols+` FROM inodes WHERE volume = ?`, c.Volume)
		if err != nil {
			return err
		}
		gone = append(gone, all...)
	}
	for _, n := range gone {
		if n.Content != nil {
			ids, err := s.blocksOf(n.Content)
			if err != nil {
				return fmt.Errorf("meta: inode %d: %w", n.ID, err)
			}
			removed = append(removed, ids...)
		}
		if n.Kind == meta.File {
			delta -= n.Size
		}
	}
	for _, id := range c.Delete {
		if _, err := tx.ExecContext(ctx, `WITH RECURSIVE t(id) AS (SELECT ? UNION ALL SELECT i.id FROM inodes i JOIN t ON i.parent = t.id)
			DELETE FROM inodes WHERE id IN (SELECT id FROM t)`, id); err != nil {
			return err
		}
	}

	if r := c.Rename; r != nil {
		if err := checkDir(ctx, tx, c.Volume, r.NewParent); err != nil {
			return err
		}
		var cycle int
		if err := tx.QueryRowContext(ctx, `WITH RECURSIVE up(id) AS (SELECT ? UNION ALL SELECT i.parent FROM inodes i JOIN up ON i.id = up.id WHERE i.parent <> 0)
			SELECT COUNT(*) FROM up WHERE id = ?`, r.NewParent, r.Inode).Scan(&cycle); err != nil {
			return err
		}
		if cycle > 0 {
			return fmt.Errorf("%w: inode %d", meta.ErrCycle, r.Inode)
		}
		var oldParent int64
		if err := tx.QueryRowContext(ctx, `SELECT parent FROM inodes WHERE id = ? AND volume = ?`, r.Inode, c.Volume).Scan(&oldParent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: inode %d", meta.ErrNotExist, r.Inode)
			}
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE inodes SET parent = ?, name = ?, ctime = ? WHERE id = ?`, r.NewParent, r.NewName, ts(now), r.Inode)
		if isUnique(err) {
			return fmt.Errorf("%w: %q", meta.ErrExist, r.NewName)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET mtime = ?, ctime = ? WHERE id IN (?, ?)`, ts(now), ts(now), oldParent, r.NewParent); err != nil {
			return err
		}
	}

	if c.DropVolume {
		if _, err := tx.ExecContext(ctx, `DELETE FROM volumes WHERE id = ?`, c.Volume); err != nil {
			return err
		}
	} else if delta != 0 {
		var quota, used int64
		if err := tx.QueryRowContext(ctx, `SELECT quota, used FROM volumes WHERE id = ?`, c.Volume).Scan(&quota, &used); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: volume %d", meta.ErrNotExist, c.Volume)
			}
			return err
		}
		if delta > 0 && quota > 0 && used+delta > quota {
			return fmt.Errorf("%w: %d of %d bytes used, %d more needed", meta.ErrQuota, used, quota, delta)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE volumes SET used = MAX(0, used + ?) WHERE id = ?`, delta, c.Volume); err != nil {
			return err
		}
	}

	for _, id := range c.Added {
		if _, err := tx.ExecContext(ctx, `INSERT INTO blocks (id, refs) VALUES (?, 1) ON CONFLICT (id) DO UPDATE SET refs = refs + 1`, id[:]); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pins WHERE id = ?`, id[:]); err != nil {
			return err
		}
	}
	for _, id := range removed {
		var refs int64
		err := tx.QueryRowContext(ctx, `UPDATE blocks SET refs = refs - 1 WHERE id = ? RETURNING refs`, id[:]).Scan(&refs)
		if errors.Is(err, sql.ErrNoRows) {
			continue // never counted: nothing to release
		}
		if err != nil {
			return err
		}
		if refs <= 0 {
			if err := release(ctx, tx, id, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func subtree(ctx context.Context, tx *sql.Tx, id int64) ([]meta.Inode, error) {
	return inodes(ctx, tx, `WITH RECURSIVE t(id) AS (SELECT ? UNION ALL SELECT i.id FROM inodes i JOIN t ON i.parent = t.id)
		SELECT `+inodeCols+` FROM inodes WHERE id IN (SELECT id FROM t)`, id)
}

func release(ctx context.Context, tx *sql.Tx, id blockstore.BlockID, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM blocks WHERE id = ?`, id[:]); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pins WHERE id = ?`, id[:]); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO released (id, at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`, id[:], ts(now))
	return err
}

// ---- Pins and released blocks ---------------------------------------------------

// Pin implements meta.Store.
func (s *Store) Pin(ctx context.Context, id blockstore.BlockID, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pins (id, expires) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET expires = MAX(expires, excluded.expires)`,
		id[:], ts(expires))
	return err
}

// Discard implements meta.Store.
func (s *Store) Discard(ctx context.Context, ids []blockstore.BlockID) error {
	if len(ids) == 0 {
		return nil
	}
	now := s.now()
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			var refs int64
			err := tx.QueryRowContext(ctx, `SELECT refs FROM blocks WHERE id = ?`, id[:]).Scan(&refs)
			if err == nil && refs > 0 {
				continue
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := release(ctx, tx, id, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// ExpirePins implements meta.Store.
func (s *Store) ExpirePins(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pins WHERE expires < ?`, ts(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Known implements meta.Store.
func (s *Store) Known(ctx context.Context, id blockstore.BlockID) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM blocks WHERE id = ?) + (SELECT COUNT(*) FROM pins WHERE id = ?) +
		(SELECT COUNT(*) FROM released WHERE id = ?)`, id[:], id[:], id[:]).Scan(&n)
	return n > 0, err
}

// Refs implements meta.Store.
func (s *Store) Refs(ctx context.Context, id blockstore.BlockID) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT refs FROM blocks WHERE id = ?`, id[:]).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// Released implements meta.Store.
func (s *Store) Released(ctx context.Context, cutoff time.Time, limit int) ([]blockstore.BlockID, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM released WHERE at < ? ORDER BY at LIMIT ?`, ts(cutoff), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []blockstore.BlockID
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var id blockstore.BlockID
		copy(id[:], raw)
		out = append(out, id)
	}
	return out, rows.Err()
}

// Forget implements meta.Store.
func (s *Store) Forget(ctx context.Context, id blockstore.BlockID) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM released WHERE id = ?`, id[:])
	return err
}

// Counts implements meta.Store.
func (s *Store) Counts(ctx context.Context) (meta.Counts, error) {
	var c meta.Counts
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM blocks), (SELECT COUNT(*) FROM pins), (SELECT COUNT(*) FROM released)`).
		Scan(&c.Referenced, &c.Pinned, &c.Released)
	return c, err
}
