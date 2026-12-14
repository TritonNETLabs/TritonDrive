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
//
// Names live apart from inodes (ADR-0025): the names table maps a
// directory and a name to an inode, so a file can have several (hard
// links); a directory has one, a volume's root none. Names keep generations
// too: a name a snapshot can see moves to names_history when it goes, and a
// rename is a name going and another coming. An inode goes when its last
// name does.
package sqlitemeta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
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

	// 5: names apart from inodes, so a file can have several (ADR-0025).
	// Every record's name becomes a name with the record's generations --
	// the history's too, so snapshots see the names they saw -- and inodes
	// lose theirs, keeping a count of them instead (links), so a lookup
	// counts nothing. The inode table is rebuilt keeping its AUTOINCREMENT
	// sequence, so no deleted inode's id comes back.
	`CREATE TABLE names (
		volume INTEGER NOT NULL,
		parent INTEGER NOT NULL,
		name   TEXT    NOT NULL,
		inode  INTEGER NOT NULL,
		born   INTEGER NOT NULL,
		PRIMARY KEY (parent, name)
	) WITHOUT ROWID;
	INSERT INTO names (volume, parent, name, inode, born)
		SELECT volume, parent, name, id, born FROM inodes WHERE parent <> 0;
	CREATE INDEX names_by_inode  ON names (inode, parent, name);
	CREATE INDEX names_by_volume ON names (volume);
	CREATE TABLE names_history (
		volume INTEGER NOT NULL,
		parent INTEGER NOT NULL,
		name   TEXT    NOT NULL,
		inode  INTEGER NOT NULL,
		born   INTEGER NOT NULL,
		died   INTEGER NOT NULL
	);
	INSERT INTO names_history (volume, parent, name, inode, born, died)
		SELECT volume, parent, name, id, born, died FROM history WHERE parent <> 0;
	CREATE INDEX names_history_by_name   ON names_history (parent, name);
	CREATE INDEX names_history_by_inode  ON names_history (inode);
	CREATE INDEX names_history_by_volume ON names_history (volume, died);

	CREATE TABLE inodes_new (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		volume  INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
		kind    INTEGER NOT NULL,
		mode    INTEGER NOT NULL,
		size    INTEGER NOT NULL DEFAULT 0,
		mtime   INTEGER NOT NULL,
		ctime   INTEGER NOT NULL,
		content BLOB,
		target  TEXT    NOT NULL DEFAULT '',
		xattrs  BLOB,
		links   INTEGER NOT NULL DEFAULT 0,
		born    INTEGER NOT NULL DEFAULT 1
	);
	INSERT INTO inodes_new (id, volume, kind, mode, size, mtime, ctime, content, target, xattrs, links, born)
		SELECT id, volume, kind, mode, size, mtime, ctime, content, target, xattrs, parent <> 0, born FROM inodes;
	INSERT INTO sqlite_sequence (name, seq)
		SELECT 'inodes_new', seq FROM sqlite_sequence WHERE name = 'inodes'
		AND NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'inodes_new');
	UPDATE sqlite_sequence SET seq = MAX(seq, COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'inodes'), 0))
		WHERE name = 'inodes_new';
	DROP TABLE inodes;
	ALTER TABLE inodes_new RENAME TO inodes;
	CREATE INDEX inodes_by_volume ON inodes (volume);

	CREATE TABLE history_new (
		id      INTEGER NOT NULL,
		volume  INTEGER NOT NULL,
		kind    INTEGER NOT NULL,
		mode    INTEGER NOT NULL,
		size    INTEGER NOT NULL,
		mtime   INTEGER NOT NULL,
		ctime   INTEGER NOT NULL,
		content BLOB,
		target  TEXT    NOT NULL DEFAULT '',
		xattrs  BLOB,
		links   INTEGER NOT NULL DEFAULT 0,
		born    INTEGER NOT NULL,
		died    INTEGER NOT NULL,
		UNIQUE (id, born)
	);
	INSERT INTO history_new (id, volume, kind, mode, size, mtime, ctime, content, target, xattrs, links, born, died)
		SELECT id, volume, kind, mode, size, mtime, ctime, content, target, xattrs, parent <> 0, born, died FROM history;
	DROP TABLE history;
	ALTER TABLE history_new RENAME TO history;
	CREATE INDEX history_by_volume ON history (volume, died);`,

	// 6: owners and ACLs (ADR-0026). Each distinct ACL is stored once, and
	// counted: triggers keep the count for every inode and history record
	// that names it, and remove it with the last. AUTOINCREMENT keeps a
	// removed ACL's id from naming another, so readers may keep an ACL by
	// its id.
	`ALTER TABLE inodes  ADD COLUMN owner INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE inodes  ADD COLUMN grp   INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE inodes  ADD COLUMN acl   INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE history ADD COLUMN owner INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE history ADD COLUMN grp   INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE history ADD COLUMN acl   INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE acls (
		id   INTEGER PRIMARY KEY AUTOINCREMENT,
		hash BLOB    NOT NULL UNIQUE,
		body BLOB    NOT NULL,
		refs INTEGER NOT NULL DEFAULT 0
	);
	CREATE TRIGGER acls_inode_insert AFTER INSERT ON inodes WHEN NEW.acl <> 0 BEGIN
		UPDATE acls SET refs = refs + 1 WHERE id = NEW.acl;
	END;
	CREATE TRIGGER acls_inode_update AFTER UPDATE OF acl ON inodes WHEN OLD.acl <> NEW.acl BEGIN
		UPDATE acls SET refs = refs + 1 WHERE id = NEW.acl;
		UPDATE acls SET refs = refs - 1 WHERE id = OLD.acl;
		DELETE FROM acls WHERE id = OLD.acl AND refs <= 0;
	END;
	CREATE TRIGGER acls_inode_delete AFTER DELETE ON inodes WHEN OLD.acl <> 0 BEGIN
		UPDATE acls SET refs = refs - 1 WHERE id = OLD.acl;
		DELETE FROM acls WHERE id = OLD.acl AND refs <= 0;
	END;
	CREATE TRIGGER acls_history_insert AFTER INSERT ON history WHEN NEW.acl <> 0 BEGIN
		UPDATE acls SET refs = refs + 1 WHERE id = NEW.acl;
	END;
	CREATE TRIGGER acls_history_delete AFTER DELETE ON history WHEN OLD.acl <> 0 BEGIN
		UPDATE acls SET refs = refs - 1 WHERE id = OLD.acl;
		DELETE FROM acls WHERE id = OLD.acl AND refs <= 0;
	END;`,

	// 7: names found whatever the case of their ASCII letters (ADR-0033),
	// with SQLite's own NOCASE, so the portable snapshot stays readable by
	// any SQLite.
	`CREATE INDEX names_by_folded ON names (parent, name COLLATE NOCASE);`,

	// 8: a private volume's own key, which wraps its files' keys
	// (ADR-0045).
	`ALTER TABLE volumes ADD COLUMN key TEXT NOT NULL DEFAULT '';`,

	// 9: a volume's description, a note for administrators.
	`ALTER TABLE volumes ADD COLUMN description TEXT NOT NULL DEFAULT '';`,

	// 10: faster saves, which return before they are in the clouds
	// (ADR-0067). Off: every volume's saves wait for the clouds.
	`ALTER TABLE volumes ADD COLUMN fast_saves INTEGER NOT NULL DEFAULT 0;`,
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
func (s *Store) CreateVolume(ctx context.Context, name, profile string, quota int64, key string) (meta.Volume, error) {
	now := s.now()
	var v meta.Volume
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO volumes (name, profile, quota, created, key) VALUES (?, ?, ?, ?, ?)`,
			name, profile, quota, ts(now), key)
		if isUnique(err) {
			return fmt.Errorf("%w: volume %q", meta.ErrExist, name)
		}
		if err != nil {
			return err
		}
		vid, _ := res.LastInsertId()
		res, err = tx.ExecContext(ctx, `INSERT INTO inodes (volume, kind, mode, mtime, ctime) VALUES (?, ?, ?, ?, ?)`,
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

const volumeCols = `id, name, profile, quota, used, root, created, keep_hourly, keep_daily, keep_weekly, keep_monthly, lock_days, key, description, fast_saves`

func scanVolume(row interface{ Scan(...any) error }) (meta.Volume, error) {
	var v meta.Volume
	var created int64
	p := &v.Policy
	err := row.Scan(&v.ID, &v.Name, &v.Profile, &v.Quota, &v.Used, &v.Root, &created, &p.Hourly, &p.Daily, &p.Weekly, &p.Monthly, &p.LockDays, &v.Key, &v.Description, &v.FastSaves)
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

// SetDescription implements meta.Store.
func (s *Store) SetDescription(ctx context.Context, id int64, text string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET description = ? WHERE id = ?`, text, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: volume %d", meta.ErrNotExist, id)
	}
	return nil
}

// SetFastSaves implements meta.Store.
func (s *Store) SetFastSaves(ctx context.Context, id int64, on bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET fast_saves = ? WHERE id = ?`, on, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: volume %d", meta.ErrNotExist, id)
	}
	return nil
}

// SetVolumeKey implements meta.Store.
func (s *Store) SetVolumeKey(ctx context.Context, id int64, key string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET key = ? WHERE id = ?`, key, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: volume %d", meta.ErrNotExist, id)
	}
	return nil
}

// SetProfile implements meta.Store.
func (s *Store) SetProfile(ctx context.Context, id int64, profile string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET profile = ? WHERE id = ?`, profile, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: volume %d", meta.ErrNotExist, id)
	}
	return nil
}

// RenameVolume implements meta.Store.
func (s *Store) RenameVolume(ctx context.Context, id int64, name string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET name = ? WHERE id = ?`, name, id)
	if isUnique(err) {
		return fmt.Errorf("%w: volume %q", meta.ErrExist, name)
	}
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
		if _, err := tx.ExecContext(ctx, `DELETE FROM names_history
			WHERE volume = ? AND born <= ? AND died > ?
			AND NOT EXISTS (SELECT 1 FROM snapshots s WHERE s.volume = names_history.volume AND s.gen >= names_history.born AND s.gen < names_history.died)`,
			sn.Volume, sn.Gen, sn.Gen); err != nil {
			return err
		}
		return dropRefs(ctx, tx, removed, now)
	})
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
