package sqlitemeta

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Extended attributes are one column of the inode's record (ADR-0024), so
// the history keeps them with the rest of the record and a snapshot shows
// them as they were. The column is NULL when there are none; otherwise it
// is xattrsFormat followed by each attribute in name order: the name's
// length as a uvarint, the name, the value's length as a uvarint, the
// value. The encoding is part of the portable snapshot format.
const xattrsFormat = 1

func encodeXattrs(m map[string][]byte) ([]byte, error) {
	if len(m) == 0 {
		return nil, nil
	}
	if space(m) > meta.XattrSpace {
		return nil, fmt.Errorf("%w: %d bytes", meta.ErrAttrSpace, space(m))
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	b := []byte{xattrsFormat}
	for _, name := range names {
		b = binary.AppendUvarint(b, uint64(len(name)))
		b = append(b, name...)
		b = binary.AppendUvarint(b, uint64(len(m[name])))
		b = append(b, m[name]...)
	}
	return b, nil
}

var errBadXattrs = errors.New("undecodable extended attributes")

func decodeXattrs(b []byte) (map[string][]byte, error) {
	if b == nil {
		return nil, nil
	}
	if len(b) == 0 || b[0] != xattrsFormat {
		return nil, errBadXattrs
	}
	b = b[1:]
	next := func() ([]byte, bool) {
		n, k := binary.Uvarint(b)
		if k <= 0 || n > uint64(len(b)-k) {
			return nil, false
		}
		v := b[k : k+int(n) : k+int(n)]
		b = b[k+int(n):]
		return v, true
	}
	m := map[string][]byte{}
	for len(b) > 0 {
		name, ok := next()
		if !ok || len(name) == 0 {
			return nil, errBadXattrs
		}
		value, ok := next()
		if !ok {
			return nil, errBadXattrs
		}
		m[string(name)] = append([]byte{}, value...)
	}
	return m, nil
}

// space is the room attributes take, as meta.XattrSpace counts it.
func space(m map[string][]byte) int {
	n := 0
	for name, v := range m {
		n += len(name) + 1 + len(v)
	}
	return n
}

// SetXattr implements meta.Store.
func (s *Store) SetXattr(ctx context.Context, id int64, name string, value []byte, how meta.XattrHow) error {
	return s.changeXattrs(ctx, id, func(m map[string][]byte) error {
		_, had := m[name]
		switch {
		case how == meta.XattrCreate && had:
			return fmt.Errorf("%w: attribute %q", meta.ErrExist, name)
		case how == meta.XattrReplace && !had:
			return fmt.Errorf("%w: %q", meta.ErrNoAttr, name)
		}
		m[name] = append([]byte{}, value...)
		return nil
	})
}

// RemoveXattr implements meta.Store.
func (s *Store) RemoveXattr(ctx context.Context, id int64, name string) error {
	return s.changeXattrs(ctx, id, func(m map[string][]byte) error {
		if _, had := m[name]; !had {
			return fmt.Errorf("%w: %q", meta.ErrNoAttr, name)
		}
		delete(m, name)
		return nil
	})
}

// changeXattrs applies fn to inode id's attributes in one transaction,
// keeping the record a snapshot can see.
func (s *Store) changeXattrs(ctx context.Context, id int64, fn func(map[string][]byte) error) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT xattrs FROM inodes WHERE id = ?`, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: inode %d", meta.ErrNotExist, id)
		}
		if err != nil {
			return err
		}
		m, err := decodeXattrs(raw)
		if err != nil {
			return fmt.Errorf("meta: inode %d: %w", id, err)
		}
		if m == nil {
			m = map[string][]byte{}
		}
		if err := fn(m); err != nil {
			return err
		}
		enc, err := encodeXattrs(m)
		if err != nil {
			return err
		}
		if err := s.preserve(ctx, tx, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE inodes SET xattrs = ?, ctime = ? WHERE id = ?`, enc, ts(s.now()), id)
		return err
	})
}
