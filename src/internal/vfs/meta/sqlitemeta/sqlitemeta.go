// Package sqlitemeta is the SQLite driver of the namespace store (package
// meta), registered as "sqlite". Lookups, listings and stats run on the
// database's parallel readers; changes are transactions on its single
// writer. Its database file is also the portable snapshot format every
// namespace driver writes and reads.
//
// Volume snapshots (ADR-0021) are generations. Every live inode records the
// generation its record was written in (born); a snapshot freezes its
// volume's current generation, and the volume moves to the next. Before a
// record a snapshot can see -- born at or before the newest frozen
// generation -- changes, it is copied to the history table with the
// generation it died in, and its blocks gain a reference; a deleted inode
// moves there with the references it had. A snapshot's view of generation g
// is the live records born at or before g, plus the history records alive
// at g. Deleting a snapshot drops the history no remaining snapshot falls
// within, and its references.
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

	// 3: volume snapshots (ADR-0021). The schedule's defaults are
	// meta.DefaultPolicy, for existing volumes too.
	`ALTER TABLE volumes ADD COLUMN gen          INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE volumes ADD COLUMN keep_hourly  INTEGER NOT NULL DEFAULT 24;
	ALTER TABLE volumes ADD COLUMN keep_daily   INTEGER NOT NULL DEFAULT 14;
	ALTER TABLE volumes ADD COLUMN keep_weekly  INTEGER NOT NULL DEFAULT 8;
	ALTER TABLE volumes ADD COLUMN keep_monthly INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE volumes ADD COLUMN lock_days    INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE inodes  ADD COLUMN born         INTEGER NOT NULL DEFAULT 1;
	CREATE TABLE snapshots (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		volume       INTEGER NOT NULL,
		gen          INTEGER NOT NULL,
		name         TEXT    NOT NULL,
		auto         INTEGER NOT NULL,
		created      INTEGER NOT NULL,
		locked_until INTEGER NOT NULL
	);
	CREATE UNIQUE INDEX snapshots_by_gen ON snapshots (volume, gen);
	CREATE TABLE history (
		id      INTEGER NOT NULL,
		volume  INTEGER NOT NULL,
		parent  INTEGER NOT NULL,
		name    TEXT    NOT NULL,
		kind    INTEGER NOT NULL,
		mode    INTEGER NOT NULL,
		size    INTEGER NOT NULL,
		mtime   INTEGER NOT NULL,
		ctime   INTEGER NOT NULL,
		content BLOB,
		born    INTEGER NOT NULL,
		died    INTEGER NOT NULL,
		UNIQUE (id, born)
	);
	CREATE INDEX history_by_name   ON history (parent, name);
	CREATE INDEX history_by_volume ON history (volume, died);`,

	// 4: symbolic links and extended attributes (ADR-0024). Both live in
	// the record, so the history keeps them as snapshots saw them.
	`ALTER TABLE inodes  ADD COLUMN target TEXT NOT NULL DEFAULT '';
	ALTER TABLE inodes  ADD COLUMN xattrs BLOB;
	ALTER TABLE history ADD COLUMN target TEXT NOT NULL DEFAULT '';
	ALTER TABLE history ADD COLUMN xattrs BLOB;`,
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

// lockTS and fromLockTS store a lock time, zero for none.
func lockTS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ts(t)
}

func fromLockTS(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return fromTS(n)
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// querier is a reader pool or a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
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
		v, err = scanVolume(tx.QueryRowContext(ctx, `SELECT `+volumeCols+` FROM volumes WHERE id = ?`, vid))
		return err
	})
	return v, err
}

const volumeCols = `id, name, profile, quota, used, root, created, keep_hourly, keep_daily, keep_weekly, keep_monthly, lock_days`

func scanVolume(row interface{ Scan(...any) error }) (meta.Volume, error) {
	var v meta.Volume
	var created int64
	p := &v.Policy
	err := row.Scan(&v.ID, &v.Name, &v.Profile, &v.Quota, &v.Used, &v.Root, &created, &p.Hourly, &p.Daily, &p.Weekly, &p.Monthly, &p.LockDays)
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

// SetPolicy implements meta.Store.
func (s *Store) SetPolicy(ctx context.Context, id int64, p meta.Policy) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET keep_hourly = ?, keep_daily = ?, keep_weekly = ?, keep_monthly = ?, lock_days = ? WHERE id = ?`,
		p.Hourly, p.Daily, p.Weekly, p.Monthly, p.LockDays, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: volume %d", meta.ErrNotExist, id)
	}
	return nil
}

// ---- Inodes --------------------------------------------------------------------

const (
	inodeCols = `id, volume, parent, name, kind, mode, size, mtime, ctime, content, target, xattrs`
	histCols  = inodeCols + `, born, died`
)

func scanInode(row interface{ Scan(...any) error }, extra ...any) (meta.Inode, error) {
	var n meta.Inode
	var mt, ct int64
	var xattrs []byte
	err := row.Scan(append([]any{&n.ID, &n.Volume, &n.Parent, &n.Name, &n.Kind, &n.Mode, &n.Size, &mt, &ct, &n.Content, &n.Target, &xattrs}, extra...)...)
	if err != nil {
		return n, err
	}
	n.MTime, n.CTime = fromTS(mt), fromTS(ct)
	if n.Xattrs, err = decodeXattrs(xattrs); err != nil {
		err = fmt.Errorf("meta: inode %d: %w", n.ID, err)
	}
	return n, err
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
	return s.create(ctx, meta.Inode{Volume: volume, Parent: parent, Name: name, Kind: kind, Mode: mode})
}

// Symlink implements meta.Store.
func (s *Store) Symlink(ctx context.Context, volume, parent int64, name, target string) (meta.Inode, error) {
	return s.create(ctx, meta.Inode{Volume: volume, Parent: parent, Name: name, Kind: meta.Symlink, Mode: 0o777,
		Size: int64(len(target)), Target: target})
}

// create adds n under its parent, touching the parent's times.
func (s *Store) create(ctx context.Context, n meta.Inode) (meta.Inode, error) {
	now := s.now()
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := checkDir(ctx, tx, n.Volume, n.Parent); err != nil {
			return err
		}
		if err := s.preserve(ctx, tx, n.Parent); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO inodes (volume, parent, name, kind, mode, size, mtime, ctime, content, target, born)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, (SELECT gen FROM volumes WHERE id = ?))`,
			n.Volume, n.Parent, n.Name, n.Kind, n.Mode, n.Size, ts(now), ts(now), n.Target, n.Volume)
		if isUnique(err) {
			return fmt.Errorf("%w: %q", meta.ErrExist, n.Name)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET mtime = ?, ctime = ? WHERE id = ?`, ts(now), ts(now), n.Parent); err != nil {
			return err
		}
		n.ID, _ = res.LastInsertId()
		n.MTime = fromTS(ts(now))
		n.CTime = n.MTime
		return nil
	})
	if err != nil {
		return meta.Inode{}, err
	}
	return n, nil
}

// SetAttr implements meta.Store.
func (s *Store) SetAttr(ctx context.Context, id int64, mode uint32, mtime time.Time) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := s.preserve(ctx, tx, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE inodes SET mode = ?, mtime = ?, ctime = ? WHERE id = ?`,
			mode, ts(mtime), ts(s.now()), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
		}
		return nil
	})
}

// ---- Generations -----------------------------------------------------------------

// preserve readies inode id for a change. If a snapshot can see its record
// -- written in a generation at or before the newest one frozen -- the
// record is first copied to the history, dying in the current generation,
// and its blocks gain a reference for the copy. Either way the live record
// then belongs to the current generation, so further changes before the
// next snapshot skip all this. A missing inode is left to the caller.
func (s *Store) preserve(ctx context.Context, tx *sql.Tx, id int64) error {
	var born, gen, frozen int64
	err := tx.QueryRowContext(ctx, `SELECT i.born, v.gen, COALESCE((SELECT MAX(gen) FROM snapshots WHERE volume = i.volume), 0)
		FROM inodes i JOIN volumes v ON v.id = i.volume WHERE i.id = ?`, id).Scan(&born, &gen, &frozen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || born == gen {
		return err
	}
	if born <= frozen {
		var content []byte
		if err := tx.QueryRowContext(ctx, `SELECT content FROM inodes WHERE id = ?`, id).Scan(&content); err != nil {
			return err
		}
		if content != nil {
			ids, err := s.blocksOf(content)
			if err != nil {
				return fmt.Errorf("meta: inode %d: %w", id, err)
			}
			if err := addRefs(ctx, tx, ids); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO history (`+histCols+`) SELECT `+inodeCols+`, born, ? FROM inodes WHERE id = ?`, gen, id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE inodes SET born = ? WHERE id = ?`, gen, id)
	return err
}

// generation returns a volume's current generation and the newest frozen
// one (0 if no snapshot), inside tx.
func generation(ctx context.Context, tx *sql.Tx, volume int64) (gen, frozen int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT gen, COALESCE((SELECT MAX(gen) FROM snapshots WHERE volume = ?), 0) FROM volumes WHERE id = ?`,
		volume, volume).Scan(&gen, &frozen)
	if errors.Is(err, sql.ErrNoRows) {
		err = fmt.Errorf("%w: volume %d", meta.ErrNotExist, volume)
	}
	return gen, frozen, err
}

func addRefs(ctx context.Context, tx *sql.Tx, ids []blockstore.BlockID) error {
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO blocks (id, refs) VALUES (?, 1) ON CONFLICT (id) DO UPDATE SET refs = refs + 1`, id[:]); err != nil {
			return err
		}
	}
	return nil
}

// dropRefs takes a reference from each block; blocks left with none move to
// the released list.
func dropRefs(ctx context.Context, tx *sql.Tx, ids []blockstore.BlockID, now time.Time) error {
	for _, id := range ids {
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

// ---- Changes that move block references --------------------------------------

// Apply implements meta.Store.
func (s *Store) Apply(ctx context.Context, c meta.Change) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error { return s.apply(ctx, tx, c) })
}

// rec is an inode with the generation its record was written in.
type rec struct {
	meta.Inode
	born int64
}

func subtree(ctx context.Context, tx *sql.Tx, id int64) ([]rec, error) {
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE t(id) AS (SELECT ? UNION ALL SELECT i.id FROM inodes i JOIN t ON i.parent = t.id)
		SELECT `+inodeCols+`, born FROM inodes WHERE id IN (SELECT id FROM t)`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rec
	for rows.Next() {
		var r rec
		if r.Inode, err = scanInode(rows, &r.born); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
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
		if err := s.preserve(ctx, tx, u.Inode); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET size = ?, content = ?, mtime = ?, ctime = ? WHERE id = ?`,
			u.Size, u.Content, ts(u.MTime), ts(now), u.Inode); err != nil {
			return err
		}
		delta += u.Size - size
	}

	if len(c.Delete) > 0 && !c.DropVolume {
		gen, frozen, err := generation(ctx, tx, c.Volume)
		if err != nil {
			return err
		}
		for _, id := range c.Delete {
			sub, err := subtree(ctx, tx, id)
			if err != nil {
				return err
			}
			if len(sub) == 0 || sub[0].Volume != c.Volume {
				return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
			}
			if c.RequireEmpty && len(sub) > 1 {
				return fmt.Errorf("%w: inode %d", meta.ErrNotEmpty, id)
			}
			for _, n := range sub {
				if n.Kind == meta.File {
					delta -= n.Size
				}
				if n.born <= frozen {
					// A snapshot sees it: it moves to the history, with
					// its references.
					if _, err := tx.ExecContext(ctx, `INSERT INTO history (`+histCols+`) SELECT `+inodeCols+`, born, ? FROM inodes WHERE id = ?`, gen, n.ID); err != nil {
						return err
					}
					continue
				}
				if n.Content != nil {
					ids, err := s.blocksOf(n.Content)
					if err != nil {
						return fmt.Errorf("meta: inode %d: %w", n.ID, err)
					}
					removed = append(removed, ids...)
				}
			}
			if _, err := tx.ExecContext(ctx, `WITH RECURSIVE t(id) AS (SELECT ? UNION ALL SELECT i.id FROM inodes i JOIN t ON i.parent = t.id)
				DELETE FROM inodes WHERE id IN (SELECT id FROM t)`, id); err != nil {
				return err
			}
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
		for _, id := range []int64{r.Inode, oldParent, r.NewParent} {
			if err := s.preserve(ctx, tx, id); err != nil {
				return err
			}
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

	if r := c.Restore; r != nil {
		grew, err := s.restore(ctx, tx, c.Volume, r, now)
		if err != nil {
			return err
		}
		delta += grew
	}

	if c.DropVolume {
		var locked int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshots WHERE volume = ? AND locked_until > ?`, c.Volume, ts(now)).Scan(&locked); err != nil {
			return err
		}
		if locked > 0 {
			return fmt.Errorf("%w: volume %d has %d locked snapshots", meta.ErrLocked, c.Volume, locked)
		}
		for _, table := range []string{"inodes", "history"} {
			all, err := inodes(ctx, tx, `SELECT `+inodeCols+` FROM `+table+` WHERE volume = ? AND content IS NOT NULL`, c.Volume)
			if err != nil {
				return err
			}
			for _, n := range all {
				ids, err := s.blocksOf(n.Content)
				if err != nil {
					return fmt.Errorf("meta: inode %d: %w", n.ID, err)
				}
				removed = append(removed, ids...)
			}
		}
		for _, q := range []string{`DELETE FROM inodes WHERE volume = ?`, `DELETE FROM history WHERE volume = ?`,
			`DELETE FROM snapshots WHERE volume = ?`, `DELETE FROM volumes WHERE id = ?`} {
			if _, err := tx.ExecContext(ctx, q, c.Volume); err != nil {
				return err
			}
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
	return dropRefs(ctx, tx, removed, now)
}

// restore copies snapshot entries into a directory, and returns how many
// bytes of file content the copies add.
func (s *Store) restore(ctx context.Context, tx *sql.Tx, volume int64, r *meta.RestoreUpdate, now time.Time) (int64, error) {
	if r.From.Volume != volume {
		return 0, fmt.Errorf("%w: snapshot of volume %d restored into volume %d", meta.ErrNotExist, r.From.Volume, volume)
	}
	if r.Name != "" && len(r.Sources) != 1 {
		return 0, errors.New("meta: a restore name needs exactly one source")
	}
	if err := checkDir(ctx, tx, volume, r.Into); err != nil {
		return 0, err
	}
	if err := s.preserve(ctx, tx, r.Into); err != nil {
		return 0, err
	}
	gen, _, err := generation(ctx, tx, volume)
	if err != nil {
		return 0, err
	}
	var grew int64
	type item struct {
		src    meta.Inode
		parent int64
		name   string
	}
	var queue []item
	for _, id := range r.Sources {
		n, err := getAt(ctx, tx, r.From, id)
		if err != nil {
			return 0, err
		}
		name := n.Name
		if r.Name != "" {
			name = r.Name
		}
		if name == "" {
			return 0, errors.New("meta: a restored volume root needs a name")
		}
		queue = append(queue, item{n, r.Into, name})
	}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		n := it.src
		xattrs, err := encodeXattrs(n.Xattrs)
		if err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO inodes (volume, parent, name, kind, mode, size, mtime, ctime, content, target, xattrs, born)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			volume, it.parent, it.name, n.Kind, n.Mode, n.Size, ts(n.MTime), ts(now), n.Content, n.Target, xattrs, gen)
		if isUnique(err) {
			return 0, fmt.Errorf("%w: %q", meta.ErrExist, it.name)
		}
		if err != nil {
			return 0, err
		}
		if n.Content != nil {
			ids, err := s.blocksOf(n.Content)
			if err != nil {
				return 0, fmt.Errorf("meta: inode %d: %w", n.ID, err)
			}
			if err := addRefs(ctx, tx, ids); err != nil {
				return 0, err
			}
		}
		if n.Kind == meta.File {
			grew += n.Size
		}
		if n.Kind != meta.Dir {
			continue
		}
		id, _ := res.LastInsertId()
		kids, err := childrenAt(ctx, tx, r.From, n.ID)
		if err != nil {
			return 0, err
		}
		for _, k := range kids {
			queue = append(queue, item{k, id, k.Name})
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE inodes SET mtime = ?, ctime = ? WHERE id = ?`, ts(now), ts(now), r.Into)
	return grew, err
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

// ---- Snapshots -------------------------------------------------------------------

const snapCols = `id, volume, gen, name, auto, created, locked_until`

func scanSnapshot(row interface{ Scan(...any) error }) (meta.Snapshot, error) {
	var sn meta.Snapshot
	var created, locked int64
	err := row.Scan(&sn.ID, &sn.Volume, &sn.Gen, &sn.Name, &sn.Auto, &created, &locked)
	sn.Created, sn.LockedUntil = fromTS(created), fromLockTS(locked)
	return sn, err
}

// TakeSnapshot implements meta.Store.
func (s *Store) TakeSnapshot(ctx context.Context, volume int64, name string, auto bool, lockedUntil time.Time) (meta.Snapshot, error) {
	now := s.now()
	var sn meta.Snapshot
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		gen, _, err := generation(ctx, tx, volume)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO snapshots (volume, gen, name, auto, created, locked_until) VALUES (?, ?, ?, ?, ?, ?)`,
			volume, gen, name, auto, ts(now), lockTS(lockedUntil))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE volumes SET gen = gen + 1 WHERE id = ?`, volume); err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		sn = meta.Snapshot{ID: id, Volume: volume, Gen: gen, Name: name, Auto: auto, Created: fromTS(ts(now)), LockedUntil: fromLockTS(lockTS(lockedUntil))}
		return nil
	})
	return sn, err
}

// Snapshots implements meta.Store.
func (s *Store) Snapshots(ctx context.Context, volume int64) ([]meta.Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+snapCols+` FROM snapshots WHERE volume = ? ORDER BY gen`, volume)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []meta.Snapshot
	for rows.Next() {
		sn, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// SnapshotByID implements meta.Store.
func (s *Store) SnapshotByID(ctx context.Context, id int64) (meta.Snapshot, error) {
	sn, err := scanSnapshot(s.db.QueryRowContext(ctx, `SELECT `+snapCols+` FROM snapshots WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Snapshot{}, fmt.Errorf("%w: snapshot %d", meta.ErrNotExist, id)
	}
	return sn, err
}

// DeleteSnapshot implements meta.Store.
func (s *Store) DeleteSnapshot(ctx context.Context, id int64) error {
	now := s.now()
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		sn, err := scanSnapshot(tx.QueryRowContext(ctx, `SELECT `+snapCols+` FROM snapshots WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: snapshot %d", meta.ErrNotExist, id)
		}
		if err != nil {
			return err
		}
		if sn.LockedUntil.After(now) {
			return fmt.Errorf("%w: snapshot %d until %s", meta.ErrLocked, id, sn.LockedUntil.Format(time.RFC3339))
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, id); err != nil {
			return err
		}
		// Only records alive at this snapshot's generation can have lost
		// their last snapshot.
		rows, err := tx.QueryContext(ctx, `SELECT id, born, content FROM history h
			WHERE volume = ? AND born <= ? AND died > ?
			AND NOT EXISTS (SELECT 1 FROM snapshots s WHERE s.volume = h.volume AND s.gen >= h.born AND s.gen < h.died)`,
			sn.Volume, sn.Gen, sn.Gen)
		if err != nil {
			return err
		}
		type key struct{ id, born int64 }
		var gone []key
		var removed []blockstore.BlockID
		for rows.Next() {
			var k key
			var content []byte
			if err := rows.Scan(&k.id, &k.born, &content); err != nil {
				rows.Close()
				return err
			}
			if content != nil {
				ids, err := s.blocksOf(content)
				if err != nil {
					rows.Close()
					return fmt.Errorf("meta: inode %d: %w", k.id, err)
				}
				removed = append(removed, ids...)
			}
			gone = append(gone, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, k := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM history WHERE id = ? AND born = ?`, k.id, k.born); err != nil {
				return err
			}
		}
		return dropRefs(ctx, tx, removed, now)
	})
}

// The view of generation g: live records written at or before g, and
// history records alive at g.
const (
	atLive = `SELECT ` + inodeCols + ` FROM inodes WHERE volume = ? AND born <= ? AND `
	atHist = `SELECT ` + inodeCols + ` FROM history WHERE volume = ? AND born <= ? AND died > ? AND `
)

func getAt(ctx context.Context, q querier, at meta.View, id int64) (meta.Inode, error) {
	ns, err := inodes(ctx, q, atLive+`id = ? UNION ALL `+atHist+`id = ?`, at.Volume, at.Gen, id, at.Volume, at.Gen, at.Gen, id)
	if err != nil {
		return meta.Inode{}, err
	}
	if len(ns) == 0 {
		return meta.Inode{}, fmt.Errorf("%w: inode %d in generation %d", meta.ErrNotExist, id, at.Gen)
	}
	return ns[0], nil
}

func childrenAt(ctx context.Context, q querier, at meta.View, parent int64) ([]meta.Inode, error) {
	return inodes(ctx, q, atLive+`parent = ? UNION ALL `+atHist+`parent = ? ORDER BY name`,
		at.Volume, at.Gen, parent, at.Volume, at.Gen, at.Gen, parent)
}

// GetAt implements meta.Store.
func (s *Store) GetAt(ctx context.Context, at meta.View, id int64) (meta.Inode, error) {
	return getAt(ctx, s.db, at, id)
}

// LookupAt implements meta.Store.
func (s *Store) LookupAt(ctx context.Context, at meta.View, parent int64, name string) (meta.Inode, error) {
	ns, err := inodes(ctx, s.db, atLive+`parent = ? AND name = ? UNION ALL `+atHist+`parent = ? AND name = ?`,
		at.Volume, at.Gen, parent, name, at.Volume, at.Gen, at.Gen, parent, name)
	if err != nil {
		return meta.Inode{}, err
	}
	if len(ns) == 0 {
		return meta.Inode{}, fmt.Errorf("%w: %q", meta.ErrNotExist, name)
	}
	return ns[0], nil
}

// ChildrenAt implements meta.Store.
func (s *Store) ChildrenAt(ctx context.Context, at meta.View, parent int64) ([]meta.Inode, error) {
	return childrenAt(ctx, s.db, at, parent)
}

// HistoryFiles implements meta.Store.
func (s *Store) HistoryFiles(ctx context.Context, volume int64) ([]meta.Inode, error) {
	return inodes(ctx, s.db, `SELECT `+inodeCols+` FROM history WHERE volume = ? AND content IS NOT NULL`, volume)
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
