package meta

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/sqlitedb"
)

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
}

// Errors, wrapped with detail. ErrNotExist and ErrExist also match the io/fs
// errors.
var (
	ErrNotExist = fmt.Errorf("meta: %w", fs.ErrNotExist)
	ErrExist    = fmt.Errorf("meta: %w", fs.ErrExist)
	// ErrQuota means a change would take a volume over its quota.
	ErrQuota = errors.New("meta: volume quota exceeded")
	// ErrNotDir means a directory was expected.
	ErrNotDir = errors.New("meta: not a directory")
	// ErrNotEmpty means a directory that must be empty is not.
	ErrNotEmpty = errors.New("meta: directory not empty")
	// ErrCycle means a rename would move a directory below itself.
	ErrCycle = errors.New("meta: cannot move a directory below itself")
)

// Kind is an inode's type.
type Kind int

const (
	Dir  Kind = 1
	File Kind = 2
)

// Volume is one volume's record.
type Volume struct {
	ID      int64
	Name    string
	Profile string
	Quota   int64 // bytes; 0 = no quota
	Used    int64 // bytes of file content
	Root    int64 // the root directory's inode
	Created time.Time
}

// Inode is one directory or file.
type Inode struct {
	ID, Volume, Parent int64
	Name               string
	Kind               Kind
	Mode               uint32
	Size               int64
	MTime, CTime       time.Time
	// Content is the file's encoded Layer 2 metadata; nil for directories
	// and for files that have never been committed.
	Content []byte
}

// BlocksOf decodes a file's content into the blocks it references. The store
// keeps content opaque; the VFS supplies the decoder.
type BlocksOf func(content []byte) ([]blockstore.BlockID, error)

// Store is the metadata database. It is safe for concurrent use.
type Store struct {
	db       *sql.DB
	blocksOf BlocksOf
	now      func() time.Time
}

// Open opens or creates the database at path.
func Open(ctx context.Context, path string, blocksOf BlocksOf) (*Store, error) {
	if blocksOf == nil {
		return nil, errors.New("meta: no content decoder")
	}
	db, err := sqlitedb.Open(path)
	if err != nil {
		return nil, err
	}
	if err := sqlitedb.Migrate(ctx, db, migrations); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, blocksOf: blocksOf, now: time.Now}, nil
}

// SetClock replaces time.Now, for tests.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SnapshotTo writes a consistent copy of the database to path, which must
// not exist.
func (s *Store) SnapshotTo(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("meta: snapshot target %s exists", path)
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("meta: snapshot: %w", err)
	}
	return nil
}

func ts(t time.Time) int64     { return t.UnixNano() }
func fromTS(n int64) time.Time { return time.Unix(0, n).UTC() }
func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// ---- Volumes -------------------------------------------------------------------

// CreateVolume creates a volume and its root directory.
func (s *Store) CreateVolume(ctx context.Context, name, profile string, quota int64) (Volume, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Volume{}, err
	}
	defer tx.Rollback()
	now := s.now()
	res, err := tx.ExecContext(ctx, `INSERT INTO volumes (name, profile, quota, created) VALUES (?, ?, ?, ?)`,
		name, profile, quota, ts(now))
	if isUnique(err) {
		return Volume{}, fmt.Errorf("%w: volume %q", ErrExist, name)
	}
	if err != nil {
		return Volume{}, err
	}
	vid, _ := res.LastInsertId()
	res, err = tx.ExecContext(ctx, `INSERT INTO inodes (volume, parent, name, kind, mode, mtime, ctime) VALUES (?, 0, '', ?, ?, ?, ?)`,
		vid, Dir, 0o755, ts(now), ts(now))
	if err != nil {
		return Volume{}, err
	}
	root, _ := res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `UPDATE volumes SET root = ? WHERE id = ?`, root, vid); err != nil {
		return Volume{}, err
	}
	if err := tx.Commit(); err != nil {
		return Volume{}, err
	}
	return Volume{ID: vid, Name: name, Profile: profile, Quota: quota, Root: root, Created: fromTS(ts(now))}, nil
}

const volumeCols = `id, name, profile, quota, used, root, created`

func scanVolume(row interface{ Scan(...any) error }) (Volume, error) {
	var v Volume
	var created int64
	err := row.Scan(&v.ID, &v.Name, &v.Profile, &v.Quota, &v.Used, &v.Root, &created)
	v.Created = fromTS(created)
	return v, err
}

// Volume returns a volume by name.
func (s *Store) Volume(ctx context.Context, name string) (Volume, error) {
	v, err := scanVolume(s.db.QueryRowContext(ctx, `SELECT `+volumeCols+` FROM volumes WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Volume{}, fmt.Errorf("%w: volume %q", ErrNotExist, name)
	}
	return v, err
}

// VolumeByID returns a volume by id.
func (s *Store) VolumeByID(ctx context.Context, id int64) (Volume, error) {
	v, err := scanVolume(s.db.QueryRowContext(ctx, `SELECT `+volumeCols+` FROM volumes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Volume{}, fmt.Errorf("%w: volume %d", ErrNotExist, id)
	}
	return v, err
}

// Volumes lists every volume by name.
func (s *Store) Volumes(ctx context.Context) ([]Volume, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+volumeCols+` FROM volumes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Volume
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetQuota changes a volume's quota (0 removes it). A quota below current
// usage is allowed: it stops further growth.
func (s *Store) SetQuota(ctx context.Context, id int64, quota int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE volumes SET quota = ? WHERE id = ?`, quota, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: volume %d", ErrNotExist, id)
	}
	return nil
}

// ---- Inodes --------------------------------------------------------------------

const inodeCols = `id, volume, parent, name, kind, mode, size, mtime, ctime, content`

func scanInode(row interface{ Scan(...any) error }) (Inode, error) {
	var n Inode
	var mt, ct int64
	err := row.Scan(&n.ID, &n.Volume, &n.Parent, &n.Name, &n.Kind, &n.Mode, &n.Size, &mt, &ct, &n.Content)
	n.MTime, n.CTime = fromTS(mt), fromTS(ct)
	return n, err
}

func (s *Store) inodes(ctx context.Context, query string, args ...any) ([]Inode, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Inode
	for rows.Next() {
		n, err := scanInode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Get returns an inode by id.
func (s *Store) Get(ctx context.Context, id int64) (Inode, error) {
	n, err := scanInode(s.db.QueryRowContext(ctx, `SELECT `+inodeCols+` FROM inodes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Inode{}, fmt.Errorf("%w: inode %d", ErrNotExist, id)
	}
	return n, err
}

// Lookup returns the entry of directory parent called name.
func (s *Store) Lookup(ctx context.Context, parent int64, name string) (Inode, error) {
	n, err := scanInode(s.db.QueryRowContext(ctx, `SELECT `+inodeCols+` FROM inodes WHERE parent = ? AND name = ?`, parent, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Inode{}, fmt.Errorf("%w: %q", ErrNotExist, name)
	}
	return n, err
}

// Children lists a directory's entries by name.
func (s *Store) Children(ctx context.Context, parent int64) ([]Inode, error) {
	return s.inodes(ctx, `SELECT `+inodeCols+` FROM inodes WHERE parent = ? ORDER BY name`, parent)
}

// VolumeFiles returns every file of a volume that has content.
func (s *Store) VolumeFiles(ctx context.Context, volume int64) ([]Inode, error) {
	return s.inodes(ctx, `SELECT `+inodeCols+` FROM inodes WHERE volume = ? AND content IS NOT NULL`, volume)
}

// checkDir fails unless id is a directory of the volume, inside tx.
func checkDir(ctx context.Context, tx *sql.Tx, volume, id int64) error {
	var kind Kind
	err := tx.QueryRowContext(ctx, `SELECT kind FROM inodes WHERE id = ? AND volume = ?`, id, volume).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: directory %d", ErrNotExist, id)
	}
	if err != nil {
		return err
	}
	if kind != Dir {
		return fmt.Errorf("%w: inode %d", ErrNotDir, id)
	}
	return nil
}

// Create adds an empty inode under the directory parent and returns it.
func (s *Store) Create(ctx context.Context, volume, parent int64, name string, kind Kind, mode uint32) (Inode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Inode{}, err
	}
	defer tx.Rollback()
	if err := checkDir(ctx, tx, volume, parent); err != nil {
		return Inode{}, err
	}
	now := s.now()
	res, err := tx.ExecContext(ctx,
		`INSERT INTO inodes (volume, parent, name, kind, mode, size, mtime, ctime, content) VALUES (?, ?, ?, ?, ?, 0, ?, ?, NULL)`,
		volume, parent, name, kind, mode, ts(now), ts(now))
	if isUnique(err) {
		return Inode{}, fmt.Errorf("%w: %q", ErrExist, name)
	}
	if err != nil {
		return Inode{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE inodes SET mtime = ?, ctime = ? WHERE id = ?`, ts(now), ts(now), parent); err != nil {
		return Inode{}, err
	}
	if err := tx.Commit(); err != nil {
		return Inode{}, err
	}
	id, _ := res.LastInsertId()
	t := fromTS(ts(now))
	return Inode{ID: id, Volume: volume, Parent: parent, Name: name, Kind: kind, Mode: mode, MTime: t, CTime: t}, nil
}

// SetAttr changes an inode's mode and modification time.
func (s *Store) SetAttr(ctx context.Context, id int64, mode uint32, mtime time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE inodes SET mode = ?, mtime = ?, ctime = ? WHERE id = ?`,
		mode, ts(mtime), ts(s.now()), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: inode %d", ErrNotExist, id)
	}
	return nil
}

// ---- Changes that move block references --------------------------------------

// Change is one transactional update to the namespace and block references.
// Everything that decides which blocks lose a reference is read inside the
// transaction, so a change never races a concurrent commit into leaking or
// double-releasing a block.
type Change struct {
	Volume int64
	// Content publishes a new file version: the volume's usage moves by the
	// size difference, checked against the quota when it grows.
	Content *ContentUpdate
	// Delete removes each listed inode with everything below it, releasing
	// every file's blocks and their usage. With RequireEmpty, a listed
	// directory that has entries fails the change with ErrNotEmpty.
	Delete       []int64
	RequireEmpty bool
	// Rename moves an inode, after Delete, so a rename replaces an entry it
	// deletes.
	Rename *RenameUpdate
	// DropVolume removes the volume with all its inodes and their blocks.
	DropVolume bool
	// Added blocks gain a reference and lose their pin. Removed blocks lose
	// a reference; at zero they move to the released list.
	Added, Removed []blockstore.BlockID
}

// ContentUpdate is a new file version. Old is the content the caller based
// it on; if the stored content differs the change fails with ErrConflict, so
// an update never silently overwrites one it did not see.
type ContentUpdate struct {
	Inode   int64
	Old     []byte
	Size    int64
	Content []byte
	MTime   time.Time
}

// RenameUpdate moves an inode.
type RenameUpdate struct {
	Inode, NewParent int64
	NewName          string
}

// ErrConflict means a content update was based on a stale version.
var ErrConflict = errors.New("meta: file changed concurrently")

// Apply performs a change in one transaction. Nothing changes on error.
func (s *Store) Apply(ctx context.Context, c Change) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
	var delta int64
	removed := append([]blockstore.BlockID(nil), c.Removed...)

	if u := c.Content; u != nil {
		var size int64
		var old []byte
		err := tx.QueryRowContext(ctx, `SELECT size, content FROM inodes WHERE id = ? AND volume = ? AND kind = ?`, u.Inode, c.Volume, File).Scan(&size, &old)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: file %d", ErrNotExist, u.Inode)
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(old, u.Old) {
			return fmt.Errorf("%w: inode %d", ErrConflict, u.Inode)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET size = ?, content = ?, mtime = ?, ctime = ? WHERE id = ?`,
			u.Size, u.Content, ts(u.MTime), ts(now), u.Inode); err != nil {
			return err
		}
		delta += u.Size - size
	}

	var gone []Inode
	for _, id := range c.Delete {
		sub, err := s.subtree(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(sub) == 0 {
			return fmt.Errorf("%w: inode %d", ErrNotExist, id)
		}
		if c.RequireEmpty && len(sub) > 1 {
			return fmt.Errorf("%w: inode %d", ErrNotEmpty, id)
		}
		gone = append(gone, sub...)
	}
	if c.DropVolume {
		all, err := s.inodesTx(ctx, tx, `SELECT `+inodeCols+` FROM inodes WHERE volume = ?`, c.Volume)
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
		if n.Kind == File {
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
			return fmt.Errorf("%w: inode %d", ErrCycle, r.Inode)
		}
		var oldParent int64
		if err := tx.QueryRowContext(ctx, `SELECT parent FROM inodes WHERE id = ? AND volume = ?`, r.Inode, c.Volume).Scan(&oldParent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: inode %d", ErrNotExist, r.Inode)
			}
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE inodes SET parent = ?, name = ?, ctime = ? WHERE id = ?`, r.NewParent, r.NewName, ts(now), r.Inode)
		if isUnique(err) {
			return fmt.Errorf("%w: %q", ErrExist, r.NewName)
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
				return fmt.Errorf("%w: volume %d", ErrNotExist, c.Volume)
			}
			return err
		}
		if delta > 0 && quota > 0 && used+delta > quota {
			return fmt.Errorf("%w: %d of %d bytes used, %d more needed", ErrQuota, used, quota, delta)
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
	return tx.Commit()
}

func (s *Store) subtree(ctx context.Context, tx *sql.Tx, id int64) ([]Inode, error) {
	return s.inodesTx(ctx, tx, `WITH RECURSIVE t(id) AS (SELECT ? UNION ALL SELECT i.id FROM inodes i JOIN t ON i.parent = t.id)
		SELECT `+inodeCols+` FROM inodes WHERE id IN (SELECT id FROM t)`, id)
}

func (s *Store) inodesTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]Inode, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Inode
	for rows.Next() {
		n, err := scanInode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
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

// Pin records that a block is about to be stored, so reconciliation leaves
// it alone until expires even though nothing references it yet.
func (s *Store) Pin(ctx context.Context, id blockstore.BlockID, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pins (id, expires) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET expires = MAX(expires, excluded.expires)`,
		id[:], ts(expires))
	return err
}

// Discard gives up blocks that were stored but will never be published (a
// failed or superseded commit): their pins become released entries, deleted
// after the grace period like any other. Referenced blocks are left alone.
func (s *Store) Discard(ctx context.Context, ids []blockstore.BlockID) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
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
	return tx.Commit()
}

// ExpirePins removes pins that ran out before now, and returns how many.
func (s *Store) ExpirePins(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pins WHERE expires < ?`, ts(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Known reports whether a block is referenced, pinned or waiting in the
// released list: anything reconciliation must not delete.
func (s *Store) Known(ctx context.Context, id blockstore.BlockID) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM blocks WHERE id = ?) + (SELECT COUNT(*) FROM pins WHERE id = ?) +
		(SELECT COUNT(*) FROM released WHERE id = ?)`, id[:], id[:], id[:]).Scan(&n)
	return n > 0, err
}

// Refs returns a block's reference count (0 if none).
func (s *Store) Refs(ctx context.Context, id blockstore.BlockID) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT refs FROM blocks WHERE id = ?`, id[:]).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// Released returns up to limit blocks released before cutoff, oldest first.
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

// Forget removes a deleted block from the released list.
func (s *Store) Forget(ctx context.Context, id blockstore.BlockID) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM released WHERE id = ?`, id[:])
	return err
}

// Counts summarises block bookkeeping, for status pages and tests.
type Counts struct {
	Referenced, Pinned, Released int64
}

// Counts returns how many blocks are in each state.
func (s *Store) Counts(ctx context.Context) (Counts, error) {
	var c Counts
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM blocks), (SELECT COUNT(*) FROM pins), (SELECT COUNT(*) FROM released)`).
		Scan(&c.Referenced, &c.Pinned, &c.Released)
	return c, err
}
