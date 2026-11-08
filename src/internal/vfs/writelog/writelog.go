// Package writelog is the write log (ADR-0054): small synced writes,
// sealed by the caller, appended to segment files on the node's own disk.
// Records written at once are made durable together: Wait fsyncs once for
// every record appended before it, so writers syncing at the same time
// share one fsync.
//
// A file's records stay until the caller marks the file merged through
// them, once their bytes are in its blocks. Segments are deleted oldest
// first, once every record in them is merged. Open reads back what is not
// merged yet, after a crash; a record torn by it was never acknowledged,
// and is dropped.
package writelog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Record kinds.
const (
	// KindData holds bytes written to a file at Off, sealed by the caller.
	KindData byte = 1
	// KindMark says the file's records up to Off (a seq) are merged.
	KindMark byte = 2
)

// Record is one entry of the log.
type Record struct {
	Kind byte
	Seq  uint64 // set by Append
	Ino  int64
	Off  int64 // data: the file offset; mark: the last seq merged
	Time int64 // data: when the bytes were written, Unix nanoseconds
	Data []byte
}

// Options tunes the log.
type Options struct {
	// SegmentSize is how large a segment grows before the next begins.
	// Default 64 MiB.
	SegmentSize int64
}

// Stats describes the log.
type Stats struct {
	Bytes    int64  `json:"bytes"`    // in every segment
	Segments int    `json:"segments"` // files
	Appended uint64 `json:"appended"` // records since it opened
	Syncs    uint64 `json:"syncs"`    // fsyncs since it opened
	Damaged  int    `json:"damaged"`  // records Open could not read, in a segment before the last
}

// ErrBroken means a write or fsync of the log failed: it takes nothing
// more, and what it holds is merged as before.
var ErrBroken = errors.New("writelog: broken")

const (
	magic      = "TDWLOG01"
	headerSize = 4 + 4 + 1 + 8 + 8 + 8 + 8 // crc, length, kind, seq, ino, off, time
	suffix     = ".log"
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Log is an open write log. It is safe for concurrent use.
type Log struct {
	dir  string
	opts Options

	mu     sync.Mutex
	seq    uint64 // the last assigned
	segs   []*segment
	next   uint64           // the next segment's number
	merged map[int64]uint64 // per file, the seq merged through, by durable marks
	marks  []mark           // marks not durable yet, in order
	broken error
	stats  Stats

	smu     sync.Mutex // one fsync at a time
	durable atomic.Uint64
}

type segment struct {
	path string
	f    *os.File // nil for one read back at Open, until deleted
	size int64
	inos map[int64]uint64 // per file, its last data record's seq here
}

type mark struct {
	seq, through uint64
	ino          int64
}

// Open opens the log in dir, creating it if needed. It returns the data
// records not merged yet, in the order they were appended.
func Open(dir string, opts Options) (*Log, []Record, error) {
	if opts.SegmentSize <= 0 {
		opts.SegmentSize = 64 << 20
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("writelog: %w", err)
	}
	l := &Log{dir: dir, opts: opts, merged: map[int64]uint64{}}
	names, err := segmentNames(dir)
	if err != nil {
		return nil, nil, err
	}
	var data []Record
	for i, name := range names {
		s := &segment{path: filepath.Join(dir, name), inos: map[int64]uint64{}}
		b, err := os.ReadFile(s.path)
		if err != nil {
			return nil, nil, fmt.Errorf("writelog: %w", err)
		}
		recs, damaged := decode(b)
		if damaged && i < len(names)-1 {
			// Only the last segment's tail can be torn by a crash.
			l.stats.Damaged++
		}
		s.size = int64(len(b))
		for _, r := range recs {
			l.seq = max(l.seq, r.Seq)
			switch r.Kind {
			case KindData:
				s.inos[r.Ino] = r.Seq
				data = append(data, r)
			case KindMark:
				l.merged[r.Ino] = max(l.merged[r.Ino], uint64(r.Off))
			}
		}
		l.segs = append(l.segs, s)
		num, _ := segmentNumber(name)
		l.next = max(l.next, num+1)
	}
	live := data[:0]
	for _, r := range data {
		if r.Seq > l.merged[r.Ino] {
			live = append(live, r)
		}
	}
	l.durable.Store(l.seq)
	// Appends go to a segment of their own, never after a torn tail.
	if err := l.rotate(); err != nil {
		l.Close()
		return nil, nil, err
	}
	l.collect()
	return l, slices.Clone(live), nil
}

// Append adds records, numbering them, and returns the last one's seq:
// they are durable once Wait returns for it. A data record's Data is kept
// by the log only until Append returns.
func (l *Log) Append(recs ...Record) (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken != nil {
		return 0, l.broken
	}
	size := 0
	for _, r := range recs {
		size += headerSize + len(r.Data)
	}
	buf := make([]byte, 0, size)
	cur := l.segs[len(l.segs)-1]
	for _, r := range recs {
		l.seq++
		r.Seq = l.seq
		buf = encode(buf, r)
		switch r.Kind {
		case KindData:
			cur.inos[r.Ino] = r.Seq
		case KindMark:
			l.marks = append(l.marks, mark{seq: r.Seq, ino: r.Ino, through: uint64(r.Off)})
		}
	}
	if _, err := cur.f.Write(buf); err != nil {
		l.broken = fmt.Errorf("%w: %v", ErrBroken, err)
		return 0, l.broken
	}
	cur.size += int64(len(buf))
	l.stats.Appended += uint64(len(recs))
	if cur.size >= l.opts.SegmentSize {
		// The full segment is synced as it closes: Wait syncs only the
		// last one.
		if err := cur.f.Sync(); err != nil {
			l.broken = fmt.Errorf("%w: %v", ErrBroken, err)
			return 0, l.broken
		}
		if err := l.rotate(); err != nil {
			l.broken = fmt.Errorf("%w: %v", ErrBroken, err)
			return 0, l.broken
		}
	}
	return l.seq, nil
}

// Mark records that a file's records up to seq through are merged. Once
// the mark is durable, segments holding nothing else are deleted.
func (l *Log) Mark(ino int64, through uint64) (uint64, error) {
	return l.Append(Record{Kind: KindMark, Ino: ino, Off: int64(through)})
}

// Wait returns once every record up to seq is durable: it fsyncs, unless
// another Wait's fsync covered seq.
func (l *Log) Wait(seq uint64) error {
	if l.durable.Load() >= seq {
		return nil
	}
	l.smu.Lock()
	defer l.smu.Unlock()
	if l.durable.Load() >= seq {
		return nil
	}
	l.mu.Lock()
	hi, f, broken := l.seq, l.segs[len(l.segs)-1].f, l.broken
	l.mu.Unlock()
	if broken != nil {
		return broken
	}
	if err := f.Sync(); err != nil {
		l.mu.Lock()
		l.broken = fmt.Errorf("%w: %v", ErrBroken, err)
		l.mu.Unlock()
		return l.broken
	}
	l.durable.Store(hi)
	l.mu.Lock()
	l.stats.Syncs++
	l.markDurable(hi)
	l.mu.Unlock()
	return nil
}

// markDurable applies the marks up to seq hi. Called with mu held.
func (l *Log) markDurable(hi uint64) {
	n := 0
	for _, m := range l.marks {
		if m.seq > hi {
			break
		}
		l.merged[m.ino] = max(l.merged[m.ino], m.through)
		n++
	}
	if n == 0 {
		return
	}
	l.marks = l.marks[n:]
	l.collect()
}

// collect deletes segments, oldest first, whose every record is merged;
// never the one being appended to. Called with mu held, or before the log
// is shared.
func (l *Log) collect() {
	for len(l.segs) > 1 {
		s := l.segs[0]
		for ino, seq := range s.inos {
			if l.merged[ino] < seq {
				return
			}
		}
		if s.f != nil {
			s.f.Close()
		}
		if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return
		}
		l.segs = l.segs[1:]
		// Marks for files no segment holds records of are not needed.
		for ino := range l.merged {
			if !l.holds(ino) {
				delete(l.merged, ino)
			}
		}
	}
}

// holds reports whether a segment holds a data record of ino. Called with
// mu held.
func (l *Log) holds(ino int64) bool {
	for _, s := range l.segs {
		if _, ok := s.inos[ino]; ok {
			return true
		}
	}
	return false
}

// rotate starts the next segment. Called with mu held, or before the log is
// shared.
func (l *Log) rotate() error {
	p := filepath.Join(l.dir, fmt.Sprintf("%016x%s", l.next, suffix))
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("writelog: %w", err)
	}
	if _, err := f.Write([]byte(magic)); err != nil {
		f.Close()
		return fmt.Errorf("writelog: %w", err)
	}
	err = f.Sync()
	if err == nil {
		err = syncDir(l.dir)
	}
	if err != nil {
		f.Close()
		os.Remove(p)
		return fmt.Errorf("writelog: %w", err)
	}
	l.next++
	l.segs = append(l.segs, &segment{path: p, f: f, size: int64(len(magic)), inos: map[int64]uint64{}})
	return nil
}

// Stats returns the log's figures.
func (l *Log) Stats() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.stats
	st.Segments = len(l.segs)
	for _, s := range l.segs {
		st.Bytes += s.size
	}
	return st
}

// Broken returns why the log takes nothing more, or nil.
func (l *Log) Broken() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.broken
}

// Close syncs and closes the log.
func (l *Log) Close() error {
	l.smu.Lock()
	defer l.smu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	var err error
	if l.broken == nil {
		// Earlier segments were synced as they closed.
		err = l.segs[len(l.segs)-1].f.Sync()
		if err == nil {
			l.durable.Store(l.seq)
			l.markDurable(l.seq)
		}
		l.broken = fmt.Errorf("%w: closed", ErrBroken)
	}
	for _, s := range l.segs {
		if s.f != nil {
			s.f.Close()
			s.f = nil
		}
	}
	return err
}

// ---- Encoding ------------------------------------------------------------------

// encode appends r: a CRC-32C of the rest, the data's length, kind, seq,
// file, offset and time, then the data.
func encode(b []byte, r Record) []byte {
	start := len(b)
	b = append(b, 0, 0, 0, 0)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(r.Data)))
	b = append(b, r.Kind)
	b = binary.LittleEndian.AppendUint64(b, r.Seq)
	b = binary.LittleEndian.AppendUint64(b, uint64(r.Ino))
	b = binary.LittleEndian.AppendUint64(b, uint64(r.Off))
	b = binary.LittleEndian.AppendUint64(b, uint64(r.Time))
	b = append(b, r.Data...)
	binary.LittleEndian.PutUint32(b[start:], crc32.Checksum(b[start+4:], crcTable))
	return b
}

// decode reads a segment's records. It stops at the first record that is
// short or whose checksum is wrong, reporting damaged.
func decode(b []byte) (recs []Record, damaged bool) {
	if len(b) < len(magic) || string(b[:len(magic)]) != magic {
		return nil, len(b) > 0
	}
	n := len(magic)
	for n < len(b) {
		rest := b[n:]
		if len(rest) < headerSize {
			return recs, true
		}
		size := int(binary.LittleEndian.Uint32(rest[4:]))
		if size > len(rest)-headerSize {
			return recs, true
		}
		end := headerSize + size
		if crc32.Checksum(rest[4:end], crcTable) != binary.LittleEndian.Uint32(rest) {
			return recs, true
		}
		r := Record{
			Kind: rest[8],
			Seq:  binary.LittleEndian.Uint64(rest[9:]),
			Ino:  int64(binary.LittleEndian.Uint64(rest[17:])),
			Off:  int64(binary.LittleEndian.Uint64(rest[25:])),
			Time: int64(binary.LittleEndian.Uint64(rest[33:])),
		}
		if r.Kind == KindData {
			r.Data = slices.Clone(rest[headerSize:end])
		}
		recs = append(recs, r)
		n += end
	}
	return recs, false
}

func segmentNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("writelog: %w", err)
	}
	var names []string
	for _, e := range ents {
		if _, ok := segmentNumber(e.Name()); ok && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // fixed-width hex: by number
	return names, nil
}

func segmentNumber(name string) (uint64, bool) {
	hex, ok := strings.CutSuffix(name, suffix)
	if !ok || len(hex) != 16 {
		return 0, false
	}
	var n uint64
	if _, err := fmt.Sscanf(hex, "%016x", &n); err != nil {
		return 0, false
	}
	return n, true
}

// syncDir makes a new file's name in dir durable. Windows cannot fsync a
// directory and does not need to; the daemon's supported platform is Linux.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
