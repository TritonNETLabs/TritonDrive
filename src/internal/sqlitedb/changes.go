package sqlitedb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Changes are what a Cut read: the touched rows of each table as they are
// now, and the rows gone. Apply writes them to a copy of the database.
type Changes struct {
	Tables    []TableChanges
	Sequences []Sequence // AUTOINCREMENT counters, all of them
}

// TableChanges are the changed rows of one table.
type TableChanges struct {
	Name    string
	Columns []string
	// Key lists the columns, by index into Columns, that identify a row.
	// Nil means only all of them do: the table may hold the same row twice,
	// and Counts says how many copies of each of Rows there are.
	Key    []int
	Rows   [][]any // whole rows, in Columns' order
	Counts []int64 // with a nil Key: copies of each row; 0 means none left
	Gone   [][]any // with a Key: the keys of rows deleted
}

// Sequence is one AUTOINCREMENT counter.
type Sequence struct {
	Table string
	Seq   int64
}

// Empty reports whether the Changes change no row. Their counters may
// still have moved; the next Changes have them too.
func (c *Changes) Empty() bool { return c == nil || len(c.Tables) == 0 }

// Rows counts the rows the Changes write or delete.
func (c *Changes) Rows() int {
	if c == nil {
		return 0
	}
	n := 0
	for _, t := range c.Tables {
		n += len(t.Rows) + len(t.Gone)
	}
	return n
}

// The encoding: a version byte, then
//
//	tables:    count, then each: name, columns (count, names), key (count+1,
//	           0 for none, then indexes), rows (count, values each), counts
//	           (with no key), gone (count, key values each)
//	sequences: count, then each: table, value
//
// Counts are uvarints, strings a uvarint length and bytes. A value is a tag
// byte -- null, integer (zigzag varint), real (8 bytes), text or blob
// (length and bytes).
const changesVersion = 1

const (
	tagNull byte = iota
	tagInt
	tagReal
	tagText
	tagBlob
)

var errCorruptChanges = errors.New("sqlitedb: changes: corrupt")

// MarshalBinary encodes the Changes.
func (c *Changes) MarshalBinary() ([]byte, error) {
	b := []byte{changesVersion}
	b = binary.AppendUvarint(b, uint64(len(c.Tables)))
	for _, t := range c.Tables {
		b = appendString(b, t.Name)
		b = binary.AppendUvarint(b, uint64(len(t.Columns)))
		for _, col := range t.Columns {
			b = appendString(b, col)
		}
		if t.Key == nil {
			b = binary.AppendUvarint(b, 0)
		} else {
			b = binary.AppendUvarint(b, uint64(len(t.Key))+1)
			for _, k := range t.Key {
				b = binary.AppendUvarint(b, uint64(k))
			}
		}
		b = binary.AppendUvarint(b, uint64(len(t.Rows)))
		for _, row := range t.Rows {
			if len(row) != len(t.Columns) {
				return nil, fmt.Errorf("sqlitedb: changes: table %s: a row of %d values for %d columns", t.Name, len(row), len(t.Columns))
			}
			var err error
			if b, err = appendValues(b, row); err != nil {
				return nil, fmt.Errorf("sqlitedb: changes: table %s: %w", t.Name, err)
			}
		}
		if t.Key == nil {
			if len(t.Counts) != len(t.Rows) {
				return nil, fmt.Errorf("sqlitedb: changes: table %s: %d counts for %d rows", t.Name, len(t.Counts), len(t.Rows))
			}
			for _, n := range t.Counts {
				b = binary.AppendUvarint(b, uint64(n))
			}
		}
		b = binary.AppendUvarint(b, uint64(len(t.Gone)))
		for _, key := range t.Gone {
			if len(key) != len(t.Key) {
				return nil, fmt.Errorf("sqlitedb: changes: table %s: a key of %d values for %d columns", t.Name, len(key), len(t.Key))
			}
			var err error
			if b, err = appendValues(b, key); err != nil {
				return nil, fmt.Errorf("sqlitedb: changes: table %s: %w", t.Name, err)
			}
		}
	}
	b = binary.AppendUvarint(b, uint64(len(c.Sequences)))
	for _, s := range c.Sequences {
		b = appendString(b, s.Table)
		b = binary.AppendVarint(b, s.Seq)
	}
	return b, nil
}

// UnmarshalBinary decodes Changes MarshalBinary encoded.
func (c *Changes) UnmarshalBinary(data []byte) error {
	r := &reader{b: data}
	if v := r.byte(); r.err == nil && v != changesVersion {
		return fmt.Errorf("sqlitedb: changes: version %d, want %d", v, changesVersion)
	}
	var out Changes
	nt := r.count()
	for i := 0; i < nt && r.err == nil; i++ {
		var t TableChanges
		t.Name = r.string()
		nc := r.count()
		for j := 0; j < nc && r.err == nil; j++ {
			t.Columns = append(t.Columns, r.string())
		}
		if nk := r.count(); nk > 0 {
			t.Key = make([]int, 0, nk-1)
			for j := 0; j < nk-1 && r.err == nil; j++ {
				k := r.count()
				if k >= nc {
					r.fail()
				}
				t.Key = append(t.Key, k)
			}
		}
		nr := r.count()
		for j := 0; j < nr && r.err == nil; j++ {
			t.Rows = append(t.Rows, r.values(nc))
		}
		if t.Key == nil {
			for j := 0; j < nr && r.err == nil; j++ {
				n := r.uvarint()
				if n > math.MaxInt64 {
					r.fail()
				}
				t.Counts = append(t.Counts, int64(n))
			}
		}
		ng := r.count()
		for j := 0; j < ng && r.err == nil; j++ {
			t.Gone = append(t.Gone, r.values(len(t.Key)))
		}
		out.Tables = append(out.Tables, t)
	}
	ns := r.count()
	for i := 0; i < ns && r.err == nil; i++ {
		out.Sequences = append(out.Sequences, Sequence{Table: r.string(), Seq: r.varint()})
	}
	if r.err == nil && len(r.b) != 0 {
		r.fail()
	}
	if r.err != nil {
		return r.err
	}
	*c = out
	return nil
}

func appendString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

// appendValues encodes SQLite values: what the driver reads from a column
// or a change.
func appendValues(b []byte, vals []any) ([]byte, error) {
	for _, v := range vals {
		switch v := v.(type) {
		case nil:
			b = append(b, tagNull)
		case int64:
			b = binary.AppendVarint(append(b, tagInt), v)
		case float64:
			b = binary.BigEndian.AppendUint64(append(b, tagReal), math.Float64bits(v))
		case string:
			b = appendString(append(b, tagText), v)
		case []byte:
			b = binary.AppendUvarint(append(b, tagBlob), uint64(len(v)))
			b = append(b, v...)
		default:
			return nil, fmt.Errorf("a value of type %T", v)
		}
	}
	return b, nil
}

type reader struct {
	b   []byte
	err error
}

func (r *reader) fail() {
	if r.err == nil {
		r.err = errCorruptChanges
	}
	r.b = nil
}

func (r *reader) byte() byte {
	if r.err != nil || len(r.b) == 0 {
		r.fail()
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

func (r *reader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) varint() int64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Varint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

// count reads a length, which cannot be more than the bytes left: every
// item takes at least one.
func (r *reader) count() int {
	v := r.uvarint()
	if v > uint64(len(r.b))+1 {
		r.fail()
		return 0
	}
	return int(v)
}

func (r *reader) bytes() []byte {
	n := r.uvarint()
	if r.err != nil || n > uint64(len(r.b)) {
		r.fail()
		return nil
	}
	v := r.b[:n:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) string() string { return string(r.bytes()) }

func (r *reader) values(n int) []any {
	vals := make([]any, 0, n)
	for i := 0; i < n && r.err == nil; i++ {
		switch r.byte() {
		case tagNull:
			vals = append(vals, nil)
		case tagInt:
			vals = append(vals, r.varint())
		case tagReal:
			if len(r.b) < 8 {
				r.fail()
				return nil
			}
			vals = append(vals, math.Float64frombits(binary.BigEndian.Uint64(r.b)))
			r.b = r.b[8:]
		case tagText:
			vals = append(vals, r.string())
		case tagBlob:
			vals = append(vals, append([]byte{}, r.bytes()...))
		default:
			r.fail()
		}
	}
	return vals
}
