package writelog

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func data(ino, off int64, s string) Record {
	return Record{Kind: KindData, Ino: ino, Off: off, Time: 7, Data: []byte(s)}
}

func open(t *testing.T, dir string, opts Options) (*Log, []Record) {
	t.Helper()
	l, recs, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, recs
}

func appendWait(t *testing.T, l *Log, recs ...Record) uint64 {
	t.Helper()
	seq, err := l.Append(recs...)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Wait(seq); err != nil {
		t.Fatal(err)
	}
	return seq
}

func describe(recs []Record) string {
	var b bytes.Buffer
	for _, r := range recs {
		fmt.Fprintf(&b, "%d:%d@%d=%s ", r.Seq, r.Ino, r.Off, r.Data)
	}
	return b.String()
}

func TestReopenReturnsWhatIsNotMerged(t *testing.T) {
	dir := t.TempDir()
	l, recs := open(t, dir, Options{})
	if len(recs) != 0 {
		t.Fatalf("a new log holds %s", describe(recs))
	}
	appendWait(t, l, data(5, 0, "aa"), data(6, 10, "bb"))
	s3 := appendWait(t, l, data(5, 4, "cc"))
	appendWait(t, l, data(7, 0, "dd"))
	seq, _ := l.Mark(5, s3)
	if err := l.Wait(seq); err != nil {
		t.Fatal(err)
	}
	appendWait(t, l, data(5, 8, "ee")) // after the mark: not merged
	l.Close()

	_, recs = open(t, dir, Options{})
	if got, want := describe(recs), "2:6@10=bb 4:7@0=dd 6:5@8=ee "; got != want {
		t.Fatalf("reopened: %s, want %s", got, want)
	}
	if recs[0].Time != 7 {
		t.Fatalf("time %d, want 7", recs[0].Time)
	}
}

func TestTornTailIsDropped(t *testing.T) {
	dir := t.TempDir()
	l, _ := open(t, dir, Options{})
	appendWait(t, l, data(5, 0, "kept"))
	appendWait(t, l, data(5, 4, "torn"))
	l.Close()
	names, _ := segmentNames(dir)
	p := filepath.Join(dir, names[len(names)-1])
	b, _ := os.ReadFile(p)
	os.WriteFile(p, b[:len(b)-2], 0o600) // a crash in the middle of the last write

	l2, recs := open(t, dir, Options{})
	if got, want := describe(recs), "1:5@0=kept "; got != want {
		t.Fatalf("reopened: %s, want %s", got, want)
	}
	if st := l2.Stats(); st.Damaged != 0 {
		t.Fatalf("a torn tail counted as damage: %+v", st)
	}
	// Appends go on after the torn tail, numbered after what was read.
	if seq := appendWait(t, l2, data(5, 8, "next")); seq != 2 {
		t.Fatalf("next seq %d, want 2", seq)
	}
	l2.Close()
	_, recs = open(t, dir, Options{})
	if got, want := describe(recs), "1:5@0=kept 2:5@8=next "; got != want {
		t.Fatalf("reopened again: %s, want %s", got, want)
	}
}

func TestSegmentsGoOnceMerged(t *testing.T) {
	dir := t.TempDir()
	l, _ := open(t, dir, Options{SegmentSize: 200})
	var last [3]uint64
	for i := range 12 {
		ino := int64(i % 3)
		last[ino] = appendWait(t, l, data(ino, int64(i), "0123456789012345678901234567890123456789"))
	}
	if n := l.Stats().Segments; n < 4 {
		t.Fatalf("%d segments, want several", n)
	}
	// Files 0 and 1 merged: segments still holding file 2's records stay.
	for _, ino := range []int64{0, 1} {
		seq, _ := l.Mark(ino, last[ino])
		l.Wait(seq)
	}
	if n := l.Stats().Segments; n < 4 {
		t.Fatalf("%d segments left, with file 2 not merged in the first", n)
	}
	seq, _ := l.Mark(2, last[2])
	if err := l.Wait(seq); err != nil {
		t.Fatal(err)
	}
	if n := l.Stats().Segments; n != 1 {
		t.Fatalf("%d segments left once all is merged, want the one being written", n)
	}
	l.Close()
	_, recs := open(t, dir, Options{})
	if len(recs) != 0 {
		t.Fatalf("reopened: %s", describe(recs))
	}
	if names, _ := segmentNames(dir); len(names) != 1 {
		t.Fatalf("segments on disk: %v", names)
	}
}

func TestWaitersShareAnFsync(t *testing.T) {
	l, _ := open(t, t.TempDir(), Options{})
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				seq, err := l.Append(data(int64(w), int64(i), "x"))
				if err == nil {
					err = l.Wait(seq)
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	st := l.Stats()
	if st.Appended != 320 || st.Syncs == 0 || st.Syncs > 320 {
		t.Fatalf("%+v", st)
	}
	t.Logf("320 records, %d fsyncs", st.Syncs)
}

func TestBrokenLogRefuses(t *testing.T) {
	l, _ := open(t, t.TempDir(), Options{})
	l.Close()
	if _, err := l.Append(data(1, 0, "x")); err == nil {
		t.Fatal("a closed log took a record")
	}
	if l.Broken() == nil {
		t.Fatal("a closed log is not broken")
	}
}
