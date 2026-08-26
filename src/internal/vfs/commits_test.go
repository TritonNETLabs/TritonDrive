package vfs

import (
	"bytes"
	"os"
	"slices"
	"testing"
	"time"
)

// What commits store: a block is stored once it is complete, not while it
// is still being written.

func TestSpans(t *testing.T) {
	var s spans
	for _, a := range []span{{10, 20}, {30, 40}, {0, 5}, {20, 30}, {5, 10}} {
		s = s.add(a.lo, a.hi)
	}
	if want := (spans{{0, 40}}); !slices.Equal(s, want) {
		t.Fatalf("merged = %v, want %v", s, want)
	}
	if !s.covers(40) || s.covers(41) || !s.covers(0) {
		t.Fatal("covers is wrong")
	}
	s = spans{}.add(50, 60).add(0, 10).add(20, 30).add(25, 55)
	if want := (spans{{0, 10}, {20, 60}}); !slices.Equal(s, want) {
		t.Fatalf("= %v, want %v", s, want)
	}
	if s.covers(10) != true || s.covers(11) {
		t.Fatal("a gap was covered")
	}
	if got, want := s.clip(25), (spans{{0, 10}, {20, 25}}); !slices.Equal(got, want) {
		t.Fatalf("clip = %v, want %v", got, want)
	}
	if got := s.clip(15); !slices.Equal(got, spans{{0, 10}}) {
		t.Fatalf("clip = %v", got)
	}
	if got := s.add(7, 7); !slices.Equal(got, s) {
		t.Fatal("an empty span changed the set")
	}
}

func (x *fixture) storedAgain(cause string) uint64 {
	b := x.fs.WriteStats().Blocks[cause]
	return b[BlockPartial] + b[BlockTail]
}

func TestFullBufferCommitsCompleteBlocksOnly(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 2 })
	v := x.volume("v", 0)
	want := pattern(7*tBlock+tBlock/2, 5)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	// Writes of a third of a block: blocks fill across writes, and every
	// time the buffer is full, one block is still being written.
	step := tBlock/3 + 1
	for off := 0; off < len(want); off += step {
		if _, err := f.WriteAt(want[off:min(off+step, len(want))], int64(off)); err != nil {
			t.Fatal(err)
		}
	}
	ws := x.fs.WriteStats()
	if ws.Commits[CauseFull] == 0 {
		t.Fatal("a full buffer never committed")
	}
	if n := x.storedAgain(CauseFull); n != 0 {
		t.Fatalf("a full buffer stored %d blocks still being written", n)
	}
	// Others see the complete blocks committed so far.
	if e, _ := v.Stat(ctx, "f"); e.Size == 0 || e.Size%tBlock != 0 {
		t.Fatalf("committed size %d, want whole blocks", e.Size)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	if ws := x.fs.WriteStats(); ws.ReadBack != 0 {
		t.Fatalf("%d blocks read back to finish them", ws.ReadBack)
	}
	if puts := x.store.putCount(); puts != 8 {
		t.Fatalf("%d blocks stored for a file of 8", puts)
	}
}

func TestOutOfOrderWritesCompleteABlock(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 1 })
	v := x.volume("v", 0)
	want := pattern(3*tBlock, 9)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	half := tBlock / 2
	f.WriteAt(want[half:tBlock], int64(half)) // the second half of block 0 first
	f.WriteAt(want[tBlock:2*tBlock], tBlock)  // block 1: the buffer is full
	if n := x.storedAgain(CauseFull); n != 0 {
		t.Fatalf("stored %d incomplete blocks", n)
	}
	if e, _ := v.Stat(ctx, "f"); e.Size != 2*tBlock {
		t.Fatalf("committed size %d, want block 1's end", e.Size)
	}
	f.WriteAt(want[2*tBlock:], 2*tBlock) // block 2: full again
	f.WriteAt(want[:half], 0)            // block 0 completes
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	ws := x.fs.WriteStats()
	if n := x.storedAgain(CauseFull) + x.storedAgain(CauseClose); n != 0 || ws.ReadBack != 0 {
		t.Fatalf("%d incomplete blocks stored, %d read back", n, ws.ReadBack)
	}
	if puts := x.store.putCount(); puts != 3 {
		t.Fatalf("%d blocks stored for a file of 3", puts)
	}
}

// Writes scattered over more blocks than a handle may hold are committed
// all the same: the buffer stays bounded.
func TestScatteredWritesStillCommit(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 1 })
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	model := make([]byte, 4*tBlock+1)
	for _, off := range []int{3 * tBlock, 1, 2*tBlock + 5} {
		data := pattern(10, byte(off))
		f.WriteAt(data, int64(off))
		copy(model[off:], data)
	}
	if n := len(f.dirty); n > 2 {
		t.Fatalf("%d blocks buffered with a limit of 1", n)
	}
	if x.fs.WriteStats().Commits[CauseFull] == 0 {
		t.Fatal("scattered writes never committed")
	}
	f.WriteAt([]byte{1}, int64(len(model)-1))
	model[len(model)-1] = 1
	f.Close()
	if got := mustRead(t, v, "f"); !bytes.Equal(got, model) {
		t.Fatal("content differs")
	}
}

// A handle reading what it wrote sees its buffered blocks over a committed
// version shorter than itself.
func TestReadsSpanCommittedAndBufferedBlocks(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 2 })
	v := x.volume("v", 0)
	want := pattern(5*tBlock+tBlock/3, 2)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	f.Write(want)
	if e, _ := v.Stat(ctx, "f"); e.Size >= int64(len(want)) {
		t.Fatalf("committed size %d: the tail should still be buffered", e.Size)
	}
	if f.Size() != int64(len(want)) {
		t.Fatalf("handle size %d, want %d", f.Size(), len(want))
	}
	got := make([]byte, len(want))
	if n, err := f.ReadAt(got, 0); n != len(want) || err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read %d, %v", n, err)
	}
	f.Close()
}

func TestSetModTimeWaitsForTheCommit(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	when := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	if f.SetModTime(when) {
		t.Fatal("a handle with nothing to commit took the time")
	}
	f.Write([]byte("data"))
	if !f.SetModTime(when) {
		t.Fatal("a handle with writes to commit refused the time")
	}
	if n := len(x.fs.WriteStats().Commits); n != 0 {
		t.Fatal("setting the time committed")
	}
	f.Close()
	if e, _ := v.Stat(ctx, "f"); !e.ModTime.Equal(when) {
		t.Fatalf("mtime %v, want %v", e.ModTime, when)
	}

	// A write after it sets its own time, as on POSIX.
	f = mustOpen(t, v, "f", os.O_WRONLY)
	f.Write([]byte("more"))
	f.SetModTime(when)
	x.clock.advance(time.Minute)
	f.WriteAt([]byte("x"), 0)
	f.Close()
	if e, _ := v.Stat(ctx, "f"); !e.ModTime.Equal(x.clock.now()) {
		t.Fatalf("mtime %v, want the last write's %v", e.ModTime, x.clock.now())
	}
}

func TestCommitCauses(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	f.Write(pattern(tBlock+3, 1))
	f.SyncContext(WithCommitCause(ctx, "nfs-commit"))
	f.Write([]byte("tail"))
	f.Sync()
	f.Close() // nothing left: not counted
	ws := x.fs.WriteStats()
	if ws.Commits["nfs-commit"] != 1 || ws.Commits[CauseSync] != 1 || ws.Commits[CauseClose] != 0 {
		t.Fatalf("commits %v", ws.Commits)
	}
	if b := ws.Blocks["nfs-commit"]; b[BlockFull] != 1 || b[BlockTail] != 1 {
		t.Fatalf("nfs-commit blocks %v, want one full and the tail", b)
	}
	if ws.ReadBack != 1 {
		t.Fatalf("read back %d, want the tail once", ws.ReadBack)
	}
}

// The parts of an S3 upload arrive at once through one handle, each synced
// alone: a block is stored once it is complete, and a block two parts share
// once more at most, when the part before it syncs first.
func TestWritersSharingAHandle(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 2 })
	v := x.volume("v", 0)
	const parts, at = 8, 4 // eight parts, four in flight at a time
	part := 2*tBlock + tBlock/3
	want := pattern(parts*part, 3)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	f.KeepWriting(16)
	step := tBlock / 5
	for first := 0; first < parts; first += at {
		// The parts in flight take turns, a step each.
		for off := 0; off < part; off += step {
			for p := first; p < first+at; p++ {
				lo := p*part + off
				if _, err := f.WriteAt(want[lo:lo+min(step, part-off)], int64(lo)); err != nil {
					t.Fatal(err)
				}
			}
		}
		for p := first; p < first+at; p++ {
			if err := f.SyncRangeContext(ctx, int64(p*part), int64(part)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := x.storedAgain(CauseFull); n != 0 {
		t.Fatalf("a full buffer stored %d blocks still being written", n)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	blocks := (len(want) + tBlock - 1) / tBlock
	if puts := x.store.putCount(); puts > blocks+parts/at-1 {
		t.Fatalf("%d blocks stored for a file of %d", puts, blocks)
	}
}

// Syncing a range commits the blocks holding it and no other.
func TestSyncRangeCommitsItsBlocksOnly(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	f.WriteAt(pattern(tBlock/2, 1), 0)
	f.WriteAt(pattern(tBlock/2, 2), 3*tBlock)
	if err := f.SyncRangeContext(ctx, 0, tBlock/2); err != nil {
		t.Fatal(err)
	}
	if puts := x.store.putCount(); puts != 1 {
		t.Fatalf("%d blocks stored, want block 0 alone", puts)
	}
	if e, _ := v.Stat(ctx, "f"); e.Size != tBlock { // block 0, zeros after what was written, as the handle sees it
		t.Fatalf("committed size %d, want block 0's", e.Size)
	}
	if err := f.SyncRangeContext(ctx, 0, tBlock/2); err != nil || x.store.putCount() != 1 {
		t.Fatalf("syncing it again stored more: %v", err)
	}
	f.Close()
	if e, _ := v.Stat(ctx, "f"); e.Size != 3*tBlock+tBlock/2 {
		t.Fatalf("size %d after close", e.Size)
	}
}
