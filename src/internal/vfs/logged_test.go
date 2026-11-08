package vfs

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"testing"
	"time"
)

// Small synced writes go to the write log, every handle reads them at once,
// and they are merged into blocks later (ADR-0054). The fixture's blocks
// hold 192 bytes.

// withLog gives the fixture a write log that merges only when told.
func withLog(t *testing.T) func(*Options) {
	dir := t.TempDir()
	return func(o *Options) { o.WriteLog = &LogOptions{Dir: dir, Tick: time.Hour} }
}

// crash stops the filesystem as a crash would, its logged writes not
// merged, and opens it again.
func (x *fixture) crash() {
	x.t.Helper()
	f := x.fs
	close(f.mergeStop)
	<-f.mergeDone
	f.wlog.Close()
	f.wlog = nil // Close merges nothing
	f.Close()
	nf, err := Open(ctx, x.opts)
	if err != nil {
		x.t.Fatal(err)
	}
	x.fs = nf
}

func (x *fixture) logStats() LogStats {
	x.t.Helper()
	st, ok := x.fs.LogStats()
	if !ok {
		x.t.Fatal("no write log")
	}
	return st
}

func (x *fixture) mustRead(v *Volume, p string, want []byte) {
	x.t.Helper()
	got, err := v.ReadFile(ctx, p)
	if err != nil {
		x.t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		x.t.Fatalf("%s differs: %d bytes, want %d; first difference at %d", p, len(got), len(want), firstDiff(got, want))
	}
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

func writeSync(t *testing.T, f *File, p []byte, off int64) {
	t.Helper()
	if _, err := f.WriteAt(p, off); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

func readHandle(t *testing.T, f *File, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if got, err := f.ReadAt(b, 0); got != n {
		t.Fatalf("read %d of %d: %v", got, n, err)
	}
	return b
}

func TestLoggedSyncIsReadEverywhere(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(1920, 1) // ten blocks
	if err := v.WriteFile(ctx, "f", want, 0o644); err != nil {
		t.Fatal(err)
	}
	before, puts := x.fs.WriteStats(), x.store.putCount()
	w, err := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	early, err := v.Open(ctx, "f") // opened before the write
	if err != nil {
		t.Fatal(err)
	}
	defer early.Close()

	x.clock.advance(time.Minute)
	writeSync(t, w, []byte("hello"), 200) // block 1, at 8
	copy(want[200:], "hello")
	if n := x.store.putCount() - puts; n != 0 {
		t.Fatalf("a logged sync stored %d blocks", n)
	}
	if after := x.fs.WriteStats(); after.Commits[CauseSync] != before.Commits[CauseSync] || after.ReadBack != before.ReadBack {
		t.Fatalf("a logged sync committed or read back: %+v, then %+v", before, after)
	}
	if st := x.logStats(); st.Syncs != 1 || st.Pending != 5 {
		t.Fatalf("log: %+v", st)
	}
	for name, f := range map[string]*File{"the writer": w, "a handle opened before": early} {
		if got := readHandle(t, f, len(want)); !bytes.Equal(got, want) {
			t.Fatalf("%s reads a difference at %d", name, firstDiff(got, want))
		}
	}
	x.mustRead(v, "f", want)
	if e, err := v.Stat(ctx, "f"); err != nil || !e.ModTime.Equal(x.clock.now()) {
		t.Fatalf("stat: %v at %v, want the write's time %v", err, e.ModTime, x.clock.now())
	}

	if err := x.fs.MergeLogged(ctx); err != nil {
		t.Fatal(err)
	}
	if st := x.logStats(); st.Pending != 0 || st.Merges != 1 {
		t.Fatalf("merged: %+v", st)
	}
	for name, f := range map[string]*File{"the writer": w, "a handle opened before": early} {
		if got := readHandle(t, f, len(want)); !bytes.Equal(got, want) {
			t.Fatalf("merged, %s reads a difference at %d", name, firstDiff(got, want))
		}
	}
	x.mustRead(v, "f", want)
	if e, _ := v.Stat(ctx, "f"); !e.ModTime.Equal(x.clock.now()) {
		t.Fatalf("merged, the file's time is %v, want %v", e.ModTime, x.clock.now())
	}
}

func TestLoggedWritesSurviveACrash(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(1920, 2)
	if err := v.WriteFile(ctx, "f", want, 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(4, 4))
	var written int64
	for i := range 40 {
		off := r.Int64N(int64(len(want)) - 40)
		p := pattern(int(r.Int64N(40))+1, byte(i))
		writeSync(t, w, p, off)
		copy(want[off:], p)
		written += int64(len(p))
	}
	w.Abort() // the process dies: nothing more of the handle
	x.crash()

	v, _ = x.fs.Volume(ctx, "v")
	if st := x.logStats(); st.Pending == 0 || st.Lost != 0 || st.Recovered != written {
		t.Fatalf("reopened: %+v, want the %d bytes back", st, written)
	}
	x.mustRead(v, "f", want)
	if err := x.fs.MergeLogged(ctx); err != nil {
		t.Fatal(err)
	}
	x.mustRead(v, "f", want)
	x.reopenWith(x.opts.Keys)
	v, _ = x.fs.Volume(ctx, "v")
	if st := x.logStats(); st.Pending != 0 || st.Segments != 1 {
		t.Fatalf("merged and reopened: %+v, want nothing left", st)
	}
	x.mustRead(v, "f", want)
}

// TestCommitAfterLoggedWriteWins: a logged write, then the same bytes
// written over by a commit -- a whole block -- and a crash: the log's
// record must not come back over the commit.
func TestCommitAfterLoggedWriteWins(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(960, 3)
	if err := v.WriteFile(ctx, "f", want, 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	writeSync(t, w, []byte("logged"), 400) // block 2
	whole := pattern(192, 9)
	writeSync(t, w, whole, 384) // all of block 2: a commit
	copy(want[384:], whole)
	if st := x.logStats(); st.Pending != 0 || st.Merges != 1 {
		t.Fatalf("the commit did not merge first: %+v", st)
	}
	if got := readHandle(t, w, len(want)); !bytes.Equal(got, want) {
		t.Fatalf("the writer reads a difference at %d", firstDiff(got, want))
	}
	w.Abort()
	x.crash()
	v, _ = x.fs.Volume(ctx, "v")
	x.mustRead(v, "f", want)
}

func TestSnapshotHoldsLoggedWrites(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(960, 5)
	v.WriteFile(ctx, "f", want, 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	defer w.Close()
	writeSync(t, w, []byte("in the snapshot"), 300)
	copy(want[300:], "in the snapshot")
	s, err := x.fs.TakeSnapshot(ctx, "v", "s")
	if err != nil {
		t.Fatal(err)
	}
	writeSync(t, w, []byte("after"), 300)
	then, err := v.Snapshot(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	x.mustRead(then, "f", want)
}

// TestTimeSetAfterLoggedWriteStays: merging sets the time of the last
// logged write; a time set after it is not undone.
func TestTimeSetAfterLoggedWriteStays(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(960, 6), 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	defer w.Close()
	x.clock.advance(time.Hour)
	writeSync(t, w, []byte("x"), 10)
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := v.Chtimes(ctx, "f", old); err != nil {
		t.Fatal(err)
	}
	x.fs.MergeLogged(ctx)
	if e, _ := v.Stat(ctx, "f"); !e.ModTime.Equal(old) {
		t.Fatalf("time %v, want the one set, %v", e.ModTime, old)
	}
}

func TestLoggedWritesOfADeletedFileGoNowhere(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(960, 7), 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	writeSync(t, w, []byte("gone"), 10)
	if err := v.Remove(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	if err := x.fs.MergeLogged(ctx); err != nil {
		t.Fatal(err)
	}
	if st := x.logStats(); st.Pending != 0 {
		t.Fatalf("%+v", st)
	}
	w.Close()
	x.crash()
	if st := x.logStats(); st.Pending != 0 || st.Lost != 0 {
		t.Fatalf("reopened: %+v, want nothing to replay", st)
	}
}

// TestLoggedWritesOfAFileDeletedBeforeACrash: the file is deleted, its
// logged writes not merged, and the node dies. At start they go nowhere,
// and are not read back again at the next.
func TestLoggedWritesOfAFileDeletedBeforeACrash(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(960, 7), 0o644)
	v.WriteFile(ctx, "g", pattern(960, 8), 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	writeSync(t, w, []byte("gone"), 10)
	writeSync(t, w, []byte("also gone"), 500)
	w.Abort()
	want := pattern(960, 8)
	g, _ := v.OpenFile(ctx, "g", os.O_RDWR, 0)
	writeSync(t, g, []byte("kept"), 20)
	copy(want[20:], "kept")
	g.Abort()
	if err := v.Remove(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	x.crash()
	if st := x.logStats(); st.Lost != 2 || st.Recovered != 4 {
		t.Fatalf("reopened: %+v, want f's two records lost and g's back", st)
	}
	v, _ = x.fs.Volume(ctx, "v")
	x.mustRead(v, "g", want)
	x.crash()
	if st := x.logStats(); st.Lost != 0 || st.Recovered != 4 {
		t.Fatalf("reopened again: %+v, want only g's record back", st)
	}
	v, _ = x.fs.Volume(ctx, "v")
	x.fs.MergeLogged(ctx)
	x.mustRead(v, "g", want)
}

// TestPatchesLoadNothing: writes to parts of blocks within the file do not
// read the blocks back, synced or not; written in order to the end of a
// block, they become the block.
func TestPatchesLoadNothing(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(1920, 8)
	v.WriteFile(ctx, "f", want, 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	for off := int64(192); off < 384; off += 16 { // block 1, in pieces
		p := pattern(16, byte(off))
		w.WriteAt(p, off)
		copy(want[off:], p)
	}
	writeSync(t, w, []byte("abc"), 1000)
	copy(want[1000:], "abc")
	if rb := x.fs.WriteStats().ReadBack; rb != 0 {
		t.Fatalf("%d blocks read back", rb)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	x.fs.MergeLogged(ctx)
	x.mustRead(v, "f", want)
	if rb := x.fs.WriteStats().ReadBack; rb != 0 {
		t.Fatalf("%d blocks read back", rb)
	}
}

// TestTruncateAfterLoggedWrites: another handle cuts the file; the logged
// writes past the cut go with it.
func TestTruncateAfterLoggedWrites(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(960, 9)
	v.WriteFile(ctx, "f", want, 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	defer w.Close()
	writeSync(t, w, []byte("kept"), 100)
	writeSync(t, w, []byte("cut"), 700)
	if err := v.Truncate(ctx, "f", 500); err != nil {
		t.Fatal(err)
	}
	want = want[:500]
	copy(want[100:], "kept")
	x.mustRead(v, "f", want)
	if got := readHandle(t, w, 500); !bytes.Equal(got, want) {
		t.Fatalf("the writer reads a difference at %d", firstDiff(got, want))
	}
	if n, _ := w.ReadAt(make([]byte, 10), 600); n != 0 {
		t.Fatalf("the writer reads %d bytes past the cut", n)
	}
}

// TestManyWritersShareAHandle: writers sharing one handle, as NFS's
// clients do, each write and sync its own bytes at random while merges run
// and other handles read; every write is there at the end, and after a
// crash.
func TestManyWritersShareAHandle(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	const size = 192 * 32
	want := pattern(size, 10)
	v.WriteFile(ctx, "f", want, 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	const writers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex // the model
	stop := make(chan struct{})
	for k := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(k), 11))
			for i := range 60 {
				// Writer k owns the 8-byte slots k, k+writers, ...
				slot := r.Int64N(size/8/writers)*writers + int64(k)
				p := []byte(fmt.Sprintf("%d%07d", k, i))
				if _, err := w.WriteAt(p, slot*8); err != nil {
					t.Error(err)
					return
				}
				wait, err := w.SyncLater(ctx)
				if err == nil {
					err = wait()
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				copy(want[slot*8:], p)
				mu.Unlock()
			}
		}()
	}
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { // merges, now and then
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(3 * time.Millisecond):
				x.fs.MergeLogged(ctx)
			}
		}
	}()
	go func() { // readers, through handles of their own
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := v.ReadFile(ctx, "f"); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	wg.Wait()
	close(stop)
	bg.Wait()
	if st := x.logStats(); st.Syncs < writers*60/2 || st.Merges == 0 {
		t.Fatalf("log: %+v, want most syncs logged, and merges", st)
	}
	if got := readHandle(t, w, size); !bytes.Equal(got, want) {
		t.Fatalf("the shared handle reads a difference at %d", firstDiff(got, want))
	}
	x.mustRead(v, "f", want)
	w.Abort()
	x.crash()
	v, _ = x.fs.Volume(ctx, "v")
	x.mustRead(v, "f", want)
}

// TestLogTakesNothingPastItsCap: past MaxTotal bytes logged, syncs commit
// as before.
func TestLogTakesNothingPastItsCap(t *testing.T) {
	dir := t.TempDir()
	x := newFixture(t, func(o *Options) { o.WriteLog = &LogOptions{Dir: dir, Tick: time.Hour, MaxTotal: 64} })
	v := x.volume("v", 0)
	want := pattern(960, 12)
	v.WriteFile(ctx, "f", want, 0o644)
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	defer w.Close()
	for i := range 4 {
		p := pattern(30, byte(i))
		writeSync(t, w, p, int64(i)*200+5)
		copy(want[int64(i)*200+5:], p)
	}
	st := x.logStats()
	if st.Syncs == 0 || st.Syncs == 4 {
		t.Fatalf("%d of 4 syncs logged, want some, and the rest committed", st.Syncs)
	}
	x.mustRead(v, "f", want)
}

// TestMergeDropsWhatALostBlockHad: a logged write to a block lost from the
// pool is dropped when merged, as the write would fail without the log;
// the file's other logged writes are merged, and its commits go on.
func TestMergeDropsWhatALostBlockHad(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(960, 13)
	v.WriteFile(ctx, "f", want, 0o644)
	lost := x.blocksOfFile(v, "f")[0]
	w, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	writeSync(t, w, []byte("on the lost block"), 5)
	writeSync(t, w, []byte("kept"), 500)
	copy(want[500:], "kept")
	x.store.Delete(ctx, lost)
	if err := x.fs.MergeLogged(ctx); err != nil {
		t.Fatal(err)
	}
	if st := x.logStats(); st.Pending != 0 || st.LostBlocks != 1 {
		t.Fatalf("%+v", st)
	}
	got := make([]byte, 100)
	if _, err := w.ReadAt(got, 600); err != nil || !bytes.Equal(got, want[600:700]) {
		t.Fatalf("a block not lost: %v", err)
	}
	if _, err := w.ReadAt(got, 0); err == nil {
		t.Fatal("the lost block read")
	}
	writeSync(t, w, pattern(192, 14), 384) // a whole block: a commit
	w.Abort()
	// Repair bookkeeping for the invariant check: forget the lost block.
	v.RemoveAll(ctx, "/")
	x.clock.advance(1 << 62)
	x.fs.Purge(ctx)
}
