package sqlitemeta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// The tree: inodes, and the names that place them (ADR-0025).

// ---- Inodes and names -----------------------------------------------------------

const (
	// inodeCols are an inode record's columns, in the inodes and history
	// tables; iCols the same, qualified, for queries that join names. links
	// counts the inode's names, kept with every change to them, so the
	// history has it as snapshots saw it.
	inodeCols = `id, volume, kind, mode, size, mtime, ctime, content, target, xattrs, links, owner, grp, acl`
	histCols  = inodeCols + `, born, died`
	iCols     = `i.id, i.volume, i.kind, i.mode, i.size, i.mtime, i.ctime, i.content, i.target, i.xattrs, i.links, i.owner, i.grp, i.acl`
	// named selects inodes by a name, with that name, for listings.
	named = `SELECT ` + iCols + `, n.parent, n.name FROM names n JOIN inodes i ON i.id = n.inode WHERE `
	// lookupSQL selects the inode a name names. A scalar subquery, not a
	// join: SQLite ran the join four times slower when lookups alternated
	// between directories, as every path lookup does (see getSQL).
	lookupSQL = `SELECT ` + inodeCols + ` FROM inodes WHERE id = (SELECT inode FROM names WHERE parent = ? AND name = ?)`
	// getSQL selects an inode with its first name, if it has one:
	// names_by_inode keeps an inode's names in (parent, name) order.
	//
	// Subqueries, not a join. A parameter in a term the plan does not look
	// up by is weighed as a possible true or false, and SQLite re-prepares
	// the statement whenever it is next bound to 0 or 1 after another
	// value, or the other way round. The first volume's root is inode 1,
	// and finding a path reads the root after its folders: with the join,
	// every such read was re-prepared, four times slower. Hot queries keep
	// every parameter in a term the plan looks up by.
	getSQL = `SELECT ` + iCols + `,
		COALESCE((SELECT parent FROM names WHERE inode = i.id ORDER BY parent, name LIMIT 1), 0),
		COALESCE((SELECT name FROM names WHERE inode = i.id ORDER BY parent, name LIMIT 1), '')
		FROM inodes i WHERE i.id = ?`
)

type scanner interface{ Scan(...any) error }

func scanInode(row scanner, extra ...any) (meta.Inode, error) {
	var n meta.Inode
	var mt, ct int64
	var xattrs []byte
	err := row.Scan(append([]any{&n.ID, &n.Volume, &n.Kind, &n.Mode, &n.Size, &mt, &ct, &n.Content, &n.Target, &xattrs, &n.Links,
		&n.Owner, &n.Group, &n.ACLID}, extra...)...)
	if err != nil {
		return n, err
	}
	n.MTime, n.CTime = fromTS(mt), fromTS(ct)
	if n.Xattrs, err = decodeXattrs(xattrs); err != nil {
		err = fmt.Errorf("meta: inode %d: %w", n.ID, err)
	}
	return n, err
}

// scanNamed scans an inode, then a name.
func scanNamed(row scanner) (meta.Inode, error) {
	var parent int64
	var name string
	n, err := scanInode(row, &parent, &name)
	n.Parent, n.Name = parent, name
	return n, err
}

func inodes(ctx context.Context, q querier, scan func(scanner) (meta.Inode, error), query string, args ...any) ([]meta.Inode, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []meta.Inode
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func plain(row scanner) (meta.Inode, error) { return scanInode(row) }

// nameRow is a name and the inode it names.
type nameRow struct {
	meta.Name
	inode int64
}

func nameRows(ctx context.Context, q querier, query string, args ...any) ([]nameRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []nameRow
	for rows.Next() {
		var r nameRow
		if err := rows.Scan(&r.Parent, &r.Name.Name, &r.inode); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func justNames(rows []nameRow) []meta.Name {
	out := make([]meta.Name, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

// Get implements meta.Store.
func (s *Store) Get(ctx context.Context, id int64) (meta.Inode, error) {
	n, err := scanNamed(s.db.QueryRowContext(ctx, getSQL, id))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Inode{}, fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
	}
	return n, err
}

// Lookup implements meta.Store.
func (s *Store) Lookup(ctx context.Context, parent int64, name string) (meta.Inode, error) {
	return lookup(ctx, s.db, parent, name)
}

// lookupFoldSQL finds a name whatever the case of its ASCII letters, through
// names_by_folded. Named, because asked to order by name the planner reads
// the folder through the primary key instead; the matches come out of the
// index in the primary key's order anyway, so the first is the first by
// name.
const lookupFoldSQL = `SELECT ` + iCols + `, n.parent, n.name
	FROM names n INDEXED BY names_by_folded JOIN inodes i ON i.id = n.inode
	WHERE n.parent = ? AND n.name = ? COLLATE NOCASE LIMIT 1`

// LookupFold implements meta.Store.
func (s *Store) LookupFold(ctx context.Context, parent int64, name string) (meta.Inode, error) {
	n, err := scanNamed(s.db.QueryRowContext(ctx, lookupFoldSQL, parent, name))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Inode{}, fmt.Errorf("%w: %q", meta.ErrNotExist, name)
	}
	return n, err
}

func lookup(ctx context.Context, q querier, parent int64, name string) (meta.Inode, error) {
	n, err := scanInode(q.QueryRowContext(ctx, lookupSQL, parent, name))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Inode{}, fmt.Errorf("%w: %q", meta.ErrNotExist, name)
	}
	n.Parent, n.Name = parent, name
	return n, err
}

// Children implements meta.Store.
func (s *Store) Children(ctx context.Context, parent int64) ([]meta.Inode, error) {
	return inodes(ctx, s.db, scanNamed, named+`n.parent = ? ORDER BY n.name`, parent)
}

// Names implements meta.Store.
func (s *Store) Names(ctx context.Context, id int64) ([]meta.Name, error) {
	var found int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inodes WHERE id = ?`, id).Scan(&found); err != nil {
		return nil, err
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
	}
	rows, err := nameRows(ctx, s.db, `SELECT parent, name, inode FROM names WHERE inode = ? ORDER BY parent, name`, id)
	return justNames(rows), err
}

// namesUpSQL walks up from each of an inode's names, a row for each name on
// the way: the inode's own at depth 0, then the name of the directory each
// is in. A volume's root has no name, so each walk ends in it. Its one
// parameter is looked up by, so binding it never re-prepares it (getSQL).
var namesUpSQL = `WITH RECURSIVE up(first_parent, first_name, depth, volume, parent, name) AS (
		SELECT parent, name, 0, volume, parent, name FROM names WHERE inode = ?
		UNION ALL
		SELECT up.first_parent, up.first_name, up.depth + 1, n.volume, n.parent, n.name
		FROM up JOIN names n ON n.inode = up.parent
		WHERE up.depth < ` + strconv.Itoa(meta.MaxDepth-1) + `
	)
	SELECT depth, volume, parent, name FROM up ORDER BY first_parent, first_name, depth`

// NamesUp implements meta.Store.
func (s *Store) NamesUp(ctx context.Context, id int64) (int64, [][]meta.Name, error) {
	rows, err := s.db.QueryContext(ctx, namesUpSQL, id)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var volume int64
	var up [][]meta.Name
	for rows.Next() {
		var depth, vol int64
		var nm meta.Name
		if err := rows.Scan(&depth, &vol, &nm.Parent, &nm.Name); err != nil {
			return 0, nil, err
		}
		if depth == 0 {
			volume = vol
			up = append(up, nil)
		}
		up[len(up)-1] = append(up[len(up)-1], nm)
	}
	return volume, up, rows.Err()
}

// VolumeFiles implements meta.Store.
func (s *Store) VolumeFiles(ctx context.Context, volume int64) ([]meta.Inode, error) {
	return inodes(ctx, s.db, plain, `SELECT `+inodeCols+` FROM inodes WHERE volume = ? AND content IS NOT NULL`, volume)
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
	return s.CreateNew(ctx, volume, parent, name, meta.New{Kind: kind, Mode: mode})
}

// Symlink implements meta.Store.
func (s *Store) Symlink(ctx context.Context, volume, parent int64, name, target string) (meta.Inode, error) {
	return s.CreateNew(ctx, volume, parent, name, meta.New{Kind: meta.Symlink, Target: target})
}

// CreateNew implements meta.Store.
func (s *Store) CreateNew(ctx context.Context, volume, parent int64, name string, nw meta.New) (meta.Inode, error) {
	n := meta.Inode{Volume: volume, Parent: parent, Name: name, Kind: nw.Kind, Mode: nw.Mode, Owner: nw.Owner, Group: nw.Group}
	if nw.Kind == meta.Symlink {
		n.Mode, n.Size, n.Target = 0o777, int64(len(nw.Target)), nw.Target
	}
	return s.create(ctx, n, nw.ACL)
}

// create adds n under its parent, with the encoded ACL acl, touching the
// parent's times.
func (s *Store) create(ctx context.Context, n meta.Inode, acl []byte) (meta.Inode, error) {
	now := s.now()
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := checkDir(ctx, tx, n.Volume, n.Parent); err != nil {
			return err
		}
		gen, _, err := generation(ctx, tx, n.Volume)
		if err != nil {
			return err
		}
		if n.ACLID, err = aclID(ctx, tx, acl); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO inodes (volume, kind, mode, size, mtime, ctime, content, target, links, born, owner, grp, acl)
			VALUES (?, ?, ?, ?, ?, ?, NULL, ?, 1, ?, ?, ?, ?)`,
			n.Volume, n.Kind, n.Mode, n.Size, ts(now), ts(now), n.Target, gen, n.Owner, n.Group, n.ACLID)
		if err != nil {
			return err
		}
		n.ID, _ = res.LastInsertId()
		if err := s.addName(ctx, tx, n.Volume, meta.Name{Parent: n.Parent, Name: n.Name}, n.ID, gen, now); err != nil {
			return err
		}
		n.MTime = fromTS(ts(now))
		n.CTime, n.Links = n.MTime, 1
		return nil
	})
	if err != nil {
		return meta.Inode{}, err
	}
	return n, nil
}

// insertName gives inode id the name nm, in generation gen.
func insertName(ctx context.Context, tx *sql.Tx, volume int64, nm meta.Name, id, gen int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO names (volume, parent, name, inode, born) VALUES (?, ?, ?, ?, ?)`,
		volume, nm.Parent, nm.Name, id, gen)
	if isUnique(err) {
		return fmt.Errorf("%w: %q", meta.ErrExist, nm.Name)
	}
	return err
}

// addName gives inode id the name nm and touches the directory's times.
func (s *Store) addName(ctx context.Context, tx *sql.Tx, volume int64, nm meta.Name, id, gen int64, now time.Time) error {
	if err := insertName(ctx, tx, volume, nm, id, gen); err != nil {
		return err
	}
	return s.touch(ctx, tx, nm.Parent, now)
}

// dropName removes a name, keeping it in the history if a snapshot can see
// it: one born at or before the newest frozen generation.
func dropName(ctx context.Context, tx *sql.Tx, nm meta.Name, gen, frozen int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO names_history (volume, parent, name, inode, born, died)
		SELECT volume, parent, name, inode, born, ? FROM names WHERE parent = ? AND name = ? AND born <= ?`,
		gen, nm.Parent, nm.Name, frozen); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM names WHERE parent = ? AND name = ?`, nm.Parent, nm.Name)
	return err
}

// touch sets a directory's modification and change times.
func (s *Store) touch(ctx context.Context, tx *sql.Tx, dir int64, now time.Time) error {
	if err := s.preserve(ctx, tx, dir); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE inodes SET mtime = ?, ctime = ? WHERE id = ?`, ts(now), ts(now), dir)
	return err
}

// changed sets an inode's change time, for a name it gained, lost or
// moved, and counts its names again.
func (s *Store) changed(ctx context.Context, tx *sql.Tx, id int64, now time.Time) error {
	if err := s.preserve(ctx, tx, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE inodes SET ctime = ?, links = (SELECT COUNT(*) FROM names WHERE inode = ?) WHERE id = ?`, ts(now), id, id)
	return err
}

// Link implements meta.Store.
func (s *Store) Link(ctx context.Context, volume, id, parent int64, name string) (meta.Inode, error) {
	now := s.now()
	var n meta.Inode
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		var kind meta.Kind
		err := tx.QueryRowContext(ctx, `SELECT kind FROM inodes WHERE id = ? AND volume = ?`, id, volume).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
		}
		if err != nil {
			return err
		}
		if kind == meta.Dir {
			return fmt.Errorf("%w: inode %d", meta.ErrLinkDir, id)
		}
		if err := checkDir(ctx, tx, volume, parent); err != nil {
			return err
		}
		gen, _, err := generation(ctx, tx, volume)
		if err != nil {
			return err
		}
		if err := s.addName(ctx, tx, volume, meta.Name{Parent: parent, Name: name}, id, gen, now); err != nil {
			return err
		}
		if err := s.changed(ctx, tx, id, now); err != nil {
			return err
		}
		n, err = lookup(ctx, tx, parent, name)
		return err
	})
	return n, err
}

// aclID returns the id of the ACL encoded as acl, storing it if no inode
// has it yet; 0 for nil. The triggers count its users.
func aclID(ctx context.Context, tx *sql.Tx, acl []byte) (int64, error) {
	if acl == nil {
		return 0, nil
	}
	sum := sha256.Sum256(acl)
	if _, err := tx.ExecContext(ctx, `INSERT INTO acls (hash, body) VALUES (?, ?) ON CONFLICT (hash) DO NOTHING`, sum[:], acl); err != nil {
		return 0, err
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM acls WHERE hash = ?`, sum[:]).Scan(&id)
	return id, err
}

// SetOwner implements meta.Store.
func (s *Store) SetOwner(ctx context.Context, id, owner, group int64) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := s.preserve(ctx, tx, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE inodes SET owner = ?, grp = ?, ctime = ? WHERE id = ?`, owner, group, ts(s.now()), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
		}
		return nil
	})
}

// SetACL implements meta.Store.
func (s *Store) SetACL(ctx context.Context, id int64, acl []byte) (meta.Inode, error) {
	var n meta.Inode
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := s.preserve(ctx, tx, id); err != nil {
			return err
		}
		aid, err := aclID(ctx, tx, acl)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE inodes SET acl = ?, ctime = ? WHERE id = ?`, aid, ts(s.now()), id)
		if err != nil {
			return err
		}
		if c, _ := res.RowsAffected(); c == 0 {
			return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
		}
		n, err = scanNamed(tx.QueryRowContext(ctx, getSQL, id))
		return err
	})
	return n, err
}

// ACL implements meta.Store.
func (s *Store) ACL(ctx context.Context, id int64) ([]byte, error) {
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT body FROM acls WHERE id = ?`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: ACL %d", meta.ErrNotExist, id)
	}
	return body, err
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
		if err := s.preserve(ctx, tx, u.Inode); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET size = ?, content = ?, mtime = ?, ctime = ? WHERE id = ?`,
			u.Size, u.Content, ts(u.MTime), ts(now), u.Inode); err != nil {
			return err
		}
		delta += u.Size - size
	}

	if (len(c.Unlink) > 0 || len(c.Delete) > 0) && !c.DropVolume {
		gen, frozen, err := generation(ctx, tx, c.Volume)
		if err != nil {
			return err
		}
		targets := append([]meta.Name(nil), c.Unlink...)
		for _, id := range c.Delete {
			rows, err := nameRows(ctx, tx, `SELECT parent, name, inode FROM names WHERE inode = ? AND volume = ? ORDER BY parent, name`, id, c.Volume)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
			}
			targets = append(targets, justNames(rows)...)
		}
		for _, nm := range targets {
			d, rm, err := s.unlink(ctx, tx, c.Volume, nm, c.RequireEmpty, gen, frozen, now)
			if err != nil {
				return err
			}
			delta += d
			removed = append(removed, rm...)
		}
	}

	if r := c.Rename; r != nil {
		if err := s.rename(ctx, tx, c.Volume, r, now); err != nil {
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
			all, err := inodes(ctx, tx, plain, `SELECT `+inodeCols+` FROM `+table+` WHERE volume = ? AND content IS NOT NULL`, c.Volume)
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
			`DELETE FROM names WHERE volume = ?`, `DELETE FROM names_history WHERE volume = ?`,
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

// unlink removes the name nm and, for a directory, every name below it. An
// inode that loses its last name goes; one with a name elsewhere stays. It
// returns how the volume's usage moved and the blocks that lost a
// reference.
func (s *Store) unlink(ctx context.Context, tx *sql.Tx, volume int64, nm meta.Name, requireEmpty bool, gen, frozen int64, now time.Time) (int64, []blockstore.BlockID, error) {
	var id int64
	var kind meta.Kind
	err := tx.QueryRowContext(ctx, `SELECT n.inode, i.kind FROM names n JOIN inodes i ON i.id = n.inode
		WHERE n.parent = ? AND n.name = ? AND n.volume = ?`, nm.Parent, nm.Name, volume).Scan(&id, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, fmt.Errorf("%w: %q", meta.ErrNotExist, nm.Name)
	}
	if err != nil {
		return 0, nil, err
	}
	gone := []meta.Name{nm}
	touched := []int64{id}
	if kind == meta.Dir {
		if requireEmpty {
			var kids int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM names WHERE parent = ?`, id).Scan(&kids); err != nil {
				return 0, nil, err
			}
			if kids > 0 {
				return 0, nil, fmt.Errorf("%w: inode %d", meta.ErrNotEmpty, id)
			}
		}
		below, err := nameRows(ctx, tx, `WITH RECURSIVE t(id) AS (
				SELECT ? UNION SELECT n.inode FROM names n JOIN inodes i ON i.id = n.inode JOIN t ON n.parent = t.id WHERE i.kind = ?)
			SELECT parent, name, inode FROM names WHERE parent IN (SELECT id FROM t)`, id, meta.Dir)
		if err != nil {
			return 0, nil, err
		}
		for _, r := range below {
			gone = append(gone, r.Name)
			touched = append(touched, r.inode)
		}
	}
	for _, g := range gone {
		if err := dropName(ctx, tx, g, gen, frozen); err != nil {
			return 0, nil, err
		}
	}
	var delta int64
	var removed []blockstore.BlockID
	seen := map[int64]bool{}
	for _, t := range touched {
		if seen[t] {
			continue
		}
		seen[t] = true
		var left int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM names WHERE inode = ?`, t).Scan(&left); err != nil {
			return 0, nil, err
		}
		if left > 0 { // a hard link elsewhere keeps it
			if err := s.changed(ctx, tx, t, now); err != nil {
				return 0, nil, err
			}
			continue
		}
		d, rm, err := s.dropInode(ctx, tx, t, frozen, gen)
		if err != nil {
			return 0, nil, err
		}
		delta += d
		removed = append(removed, rm...)
	}
	return delta, removed, nil
}

// dropInode removes an inode that has no name left. If a snapshot can see
// its record, the record moves to the history with its block references;
// otherwise its blocks lose them.
func (s *Store) dropInode(ctx context.Context, tx *sql.Tx, id, frozen, gen int64) (int64, []blockstore.BlockID, error) {
	var kind meta.Kind
	var size, born int64
	var content []byte
	if err := tx.QueryRowContext(ctx, `SELECT kind, size, born, content FROM inodes WHERE id = ?`, id).Scan(&kind, &size, &born, &content); err != nil {
		return 0, nil, err
	}
	var delta int64
	if kind == meta.File {
		delta = -size
	}
	var removed []blockstore.BlockID
	if born <= frozen {
		if _, err := tx.ExecContext(ctx, `INSERT INTO history (`+histCols+`) SELECT `+inodeCols+`, born, ? FROM inodes WHERE id = ?`, gen, id); err != nil {
			return 0, nil, err
		}
	} else if content != nil {
		ids, err := s.blocksOf(content)
		if err != nil {
			return 0, nil, fmt.Errorf("meta: inode %d: %w", id, err)
		}
		removed = ids
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM inodes WHERE id = ?`, id)
	return delta, removed, err
}

// rename moves one name of an inode.
func (s *Store) rename(ctx context.Context, tx *sql.Tx, volume int64, r *meta.RenameUpdate, now time.Time) error {
	if err := checkDir(ctx, tx, volume, r.NewParent); err != nil {
		return err
	}
	var kind meta.Kind
	err := tx.QueryRowContext(ctx, `SELECT kind FROM inodes WHERE id = ? AND volume = ?`, r.Inode, volume).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: inode %d", meta.ErrNotExist, r.Inode)
	}
	if err != nil {
		return err
	}
	old := meta.Name{Parent: r.OldParent, Name: r.OldName}
	if old.Name == "" {
		rows, err := nameRows(ctx, tx, `SELECT parent, name, inode FROM names WHERE inode = ?`, r.Inode)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return fmt.Errorf("meta: inode %d has %d names; say which one moves: %w", r.Inode, len(rows), fs.ErrInvalid)
		}
		old = rows[0].Name
	} else {
		var owner int64
		err := tx.QueryRowContext(ctx, `SELECT inode FROM names WHERE parent = ? AND name = ?`, old.Parent, old.Name).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != r.Inode) {
			return fmt.Errorf("%w: %q is not a name of inode %d", meta.ErrNotExist, old.Name, r.Inode)
		}
		if err != nil {
			return err
		}
	}
	if kind == meta.Dir {
		var cycle int
		if err := tx.QueryRowContext(ctx, `WITH RECURSIVE up(id) AS (SELECT ? UNION SELECT n.parent FROM names n JOIN up ON n.inode = up.id)
			SELECT COUNT(*) FROM up WHERE id = ?`, r.NewParent, r.Inode).Scan(&cycle); err != nil {
			return err
		}
		if cycle > 0 {
			return fmt.Errorf("%w: inode %d", meta.ErrCycle, r.Inode)
		}
	}
	to := meta.Name{Parent: r.NewParent, Name: r.NewName}
	if to == old {
		return nil
	}
	gen, frozen, err := generation(ctx, tx, volume)
	if err != nil {
		return err
	}
	if err := dropName(ctx, tx, old, gen, frozen); err != nil {
		return err
	}
	if err := s.addName(ctx, tx, volume, to, r.Inode, gen, now); err != nil {
		return err
	}
	if err := s.touch(ctx, tx, old.Parent, now); err != nil {
		return err
	}
	return s.changed(ctx, tx, r.Inode, now)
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
	gen, _, err := generation(ctx, tx, volume)
	if err != nil {
		return 0, err
	}
	type item struct {
		src int64 // the inode in the snapshot
		to  meta.Name
	}
	// With As, each copy's group and ACL come from its new directory.
	dirs := map[int64]dirOwn{}
	if r.As != nil {
		d, err := ownDir(ctx, tx, r.Into)
		if err != nil {
			return 0, err
		}
		dirs[r.Into] = d
	}
	var queue []item
	for _, src := range r.Sources {
		id, err := sourceAt(ctx, tx, r.From, src)
		if err != nil {
			return 0, err
		}
		if r.From == meta.Live(volume) {
			if inside, err := under(ctx, tx, volume, r.Into, id); err != nil {
				return 0, err
			} else if inside {
				return 0, fmt.Errorf("%w: a copy of inode %d into itself", meta.ErrCycle, id)
			}
		}
		name := src.Name
		if r.Name != "" {
			name = r.Name
		}
		if name == "" {
			return 0, errors.New("meta: a restored volume root needs a name")
		}
		queue = append(queue, item{id, meta.Name{Parent: r.Into, Name: name}})
	}
	copies := map[int64]int64{} // snapshot inode -> its copy
	made := map[int64]bool{}    // the copies
	var grew int64
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		if c, ok := copies[it.src]; ok { // another name of an inode copied already
			if err := insertName(ctx, tx, volume, it.to, c, gen); err != nil {
				return 0, err
			}
			continue
		}
		n, err := getAt(ctx, tx, r.From, it.src)
		if err != nil {
			return 0, err
		}
		for _, name := range r.Drop {
			delete(n.Xattrs, name)
		}
		xattrs, err := encodeXattrs(n.Xattrs)
		if err != nil {
			return 0, err
		}
		owner, group, aclid := n.Owner, n.Group, n.ACLID
		var body []byte
		if r.As != nil {
			d := dirs[it.to.Parent]
			owner, group = r.As.Owner, d.group
			if body, err = r.As.Inherit(d.acl, n.Kind == meta.Dir, owner, group); err != nil {
				return 0, err
			}
			if aclid, err = aclID(ctx, tx, body); err != nil {
				return 0, err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO inodes (volume, kind, mode, size, mtime, ctime, content, target, xattrs, links, born, owner, grp, acl)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
			volume, n.Kind, n.Mode, n.Size, ts(n.MTime), ts(now), n.Content, n.Target, xattrs, gen, owner, group, aclid)
		if err != nil {
			return 0, err
		}
		c, _ := res.LastInsertId()
		copies[it.src] = c
		made[c] = true
		if r.As != nil && n.Kind == meta.Dir {
			dirs[c] = dirOwn{group, body}
		}
		if err := insertName(ctx, tx, volume, it.to, c, gen); err != nil {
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
		kids, err := namesAt(ctx, tx, r.From, `parent = ?`, n.ID)
		if err != nil {
			return 0, err
		}
		for _, k := range kids {
			if made[k.inode] { // a live copy never copies its own copies
				continue
			}
			queue = append(queue, item{k.inode, meta.Name{Parent: c, Name: k.Name.Name}})
		}
	}
	for _, c := range copies {
		if _, err := tx.ExecContext(ctx, `UPDATE inodes SET links = (SELECT COUNT(*) FROM names WHERE inode = ?) WHERE id = ?`, c, c); err != nil {
			return 0, err
		}
	}
	return grew, s.touch(ctx, tx, r.Into, now)
}

// dirOwn is a directory's group and encoded ACL, for the copies made in it.
type dirOwn struct {
	group int64
	acl   []byte
}

// ownDir reads a live directory's dirOwn.
func ownDir(ctx context.Context, tx *sql.Tx, id int64) (d dirOwn, err error) {
	var aclid int64
	if err = tx.QueryRowContext(ctx, `SELECT grp, acl FROM inodes WHERE id = ?`, id).Scan(&d.group, &aclid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("%w: directory %d", meta.ErrNotExist, id)
		}
		return d, err
	}
	if aclid != 0 {
		err = tx.QueryRowContext(ctx, `SELECT body FROM acls WHERE id = ?`, aclid).Scan(&d.acl)
	}
	return d, err
}

// under reports whether the live directory dir is the inode id or below it.
func under(ctx context.Context, tx *sql.Tx, volume, dir, id int64) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE up(id) AS (SELECT ? UNION SELECT n.parent FROM names n JOIN up ON n.inode = up.id WHERE n.volume = ?)
		SELECT COUNT(*) FROM up WHERE id = ?`, dir, volume, id).Scan(&n)
	return n > 0, err
}

// sourceAt finds a restore's source in a snapshot: a name, or the zero Name
// for the volume's root.
func sourceAt(ctx context.Context, q querier, at meta.View, src meta.Name) (int64, error) {
	if src == (meta.Name{}) {
		var root int64
		if err := q.QueryRowContext(ctx, `SELECT root FROM volumes WHERE id = ?`, at.Volume).Scan(&root); err != nil {
			return 0, fmt.Errorf("%w: volume %d", meta.ErrNotExist, at.Volume)
		}
		return root, nil
	}
	rows, err := namesAt(ctx, q, at, `parent = ? AND name = ?`, src.Parent, src.Name)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, fmt.Errorf("%w: %q in generation %d", meta.ErrNotExist, src.Name, at.Gen)
	}
	return rows[0].inode, nil
}

// ---- Snapshot views ------------------------------------------------------------

// The view of generation g: live records written at or before g, and
// history records alive at g; the same for names.
const (
	atLive     = `SELECT ` + inodeCols + ` FROM inodes WHERE volume = ? AND born <= ? AND `
	atHist     = `SELECT ` + inodeCols + ` FROM history WHERE volume = ? AND born <= ? AND died > ? AND `
	namesAtSQL = `SELECT parent, name, inode FROM names WHERE volume = ? AND born <= ? AND %[1]s
		UNION ALL SELECT parent, name, inode FROM names_history WHERE volume = ? AND born <= ? AND died > ? AND %[1]s
		ORDER BY 1, 2`
)

// namesAt returns the names a view saw that match cond, whose arguments
// are args, in (parent, name) order.
func namesAt(ctx context.Context, q querier, at meta.View, cond string, args ...any) ([]nameRow, error) {
	all := append([]any{at.Volume, at.Gen}, args...)
	all = append(append(all, at.Volume, at.Gen, at.Gen), args...)
	return nameRows(ctx, q, fmt.Sprintf(namesAtSQL, cond), all...)
}

// versionsAt returns the records a view saw of the inodes ids, by id.
func versionsAt(ctx context.Context, q querier, at meta.View, ids []int64) (map[int64]meta.Inode, error) {
	out := make(map[int64]meta.Inode, len(ids))
	const chunk = 400
	for len(ids) > 0 {
		part := ids[:min(chunk, len(ids))]
		ids = ids[len(part):]
		in := "id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(part)), ",") + ")"
		args := []any{at.Volume, at.Gen}
		for _, id := range part {
			args = append(args, id)
		}
		args = append(args, at.Volume, at.Gen, at.Gen)
		for _, id := range part {
			args = append(args, id)
		}
		ns, err := inodes(ctx, q, plain, atLive+in+` UNION ALL `+atHist+in, args...)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			out[n.ID] = n
		}
	}
	return out, nil
}

func getAt(ctx context.Context, q querier, at meta.View, id int64) (meta.Inode, error) {
	vs, err := versionsAt(ctx, q, at, []int64{id})
	if err != nil {
		return meta.Inode{}, err
	}
	n, ok := vs[id]
	if !ok {
		return meta.Inode{}, fmt.Errorf("%w: inode %d in generation %d", meta.ErrNotExist, id, at.Gen)
	}
	rows, err := namesAt(ctx, q, at, `inode = ?`, id)
	if err != nil {
		return meta.Inode{}, err
	}
	if len(rows) > 0 {
		n.Parent, n.Name = rows[0].Parent, rows[0].Name.Name
	}
	return n, nil
}

// GetAt implements meta.Store.
func (s *Store) GetAt(ctx context.Context, at meta.View, id int64) (meta.Inode, error) {
	return getAt(ctx, s.db, at, id)
}

// LookupAt implements meta.Store.
func (s *Store) LookupAt(ctx context.Context, at meta.View, parent int64, name string) (meta.Inode, error) {
	id, err := sourceAt(ctx, s.db, at, meta.Name{Parent: parent, Name: name})
	if err != nil {
		return meta.Inode{}, err
	}
	n, err := getAt(ctx, s.db, at, id)
	if err != nil {
		return meta.Inode{}, err
	}
	n.Parent, n.Name = parent, name
	return n, nil
}

// ChildrenAt implements meta.Store.
func (s *Store) ChildrenAt(ctx context.Context, at meta.View, parent int64) ([]meta.Inode, error) {
	rows, err := namesAt(ctx, s.db, at, `parent = ?`, parent)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.inode)
	}
	vs, err := versionsAt(ctx, s.db, at, ids)
	if err != nil {
		return nil, err
	}
	out := make([]meta.Inode, 0, len(rows))
	for _, r := range rows {
		n, ok := vs[r.inode]
		if !ok {
			return nil, fmt.Errorf("meta: %q names inode %d, which generation %d does not have", r.Name.Name, r.inode, at.Gen)
		}
		n.Parent, n.Name = r.Parent, r.Name.Name
		out = append(out, n)
	}
	return out, nil
}

// NamesAt implements meta.Store.
func (s *Store) NamesAt(ctx context.Context, at meta.View, id int64) ([]meta.Name, error) {
	if _, err := getAt(ctx, s.db, at, id); err != nil {
		return nil, err
	}
	rows, err := namesAt(ctx, s.db, at, `inode = ?`, id)
	return justNames(rows), err
}

// HistoryFiles implements meta.Store.
func (s *Store) HistoryFiles(ctx context.Context, volume int64) ([]meta.Inode, error) {
	return inodes(ctx, s.db, plain, `SELECT `+inodeCols+` FROM history WHERE volume = ? AND content IS NOT NULL`, volume)
}

// Contents implements meta.Store.
func (s *Store) Contents(ctx context.Context, fn func(meta.Version, []byte) error) error {
	return s.db.Read(ctx, func(tx *sql.Tx) error {
		for _, kept := range []bool{false, true} {
			q := `SELECT id, volume, 0, content FROM inodes WHERE content IS NOT NULL ORDER BY id`
			if kept {
				q = `SELECT id, volume, born, content FROM history WHERE content IS NOT NULL ORDER BY id, born`
			}
			rows, err := tx.QueryContext(ctx, q)
			if err != nil {
				return err
			}
			for rows.Next() {
				v := meta.Version{Kept: kept}
				var content []byte
				if err := rows.Scan(&v.Inode, &v.Volume, &v.Born, &content); err != nil {
					rows.Close()
					return err
				}
				if err := fn(v, content); err != nil {
					rows.Close()
					return err
				}
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceContent implements meta.Store.
func (s *Store) ReplaceContent(ctx context.Context, v meta.Version, old, content []byte) error {
	was, err := s.blocksOf(old)
	if err != nil {
		return err
	}
	is, err := s.blocksOf(content)
	if err != nil {
		return err
	}
	if !slices.Equal(was, is) {
		return fmt.Errorf("%w: new content of inode %d names other blocks", meta.ErrConflict, v.Inode)
	}
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		update, exists := `UPDATE inodes SET content = ? WHERE id = ? AND content = ?`, `SELECT COUNT(*) FROM inodes WHERE id = ?`
		args := []any{v.Inode}
		if v.Kept {
			update, exists = `UPDATE history SET content = ? WHERE id = ? AND born = ? AND content = ?`, `SELECT COUNT(*) FROM history WHERE id = ? AND born = ?`
			args = append(args, v.Born)
		}
		res, err := tx.ExecContext(ctx, update, append(append([]any{content}, args...), old)...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 1 {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, exists, args...).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: version of inode %d", meta.ErrNotExist, v.Inode)
		}
		return fmt.Errorf("%w: inode %d changed", meta.ErrConflict, v.Inode)
	})
}
