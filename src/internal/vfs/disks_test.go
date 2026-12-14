package vfs

import (
	"bytes"
	"errors"
	"io/fs"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// newDisk makes a disk of n pieces on a new volume and opens it.
func newDisk(t *testing.T, x *fixture, n int64) (*Volume, *Disk) {
	t.Helper()
	v := x.volume("v", 0)
	size := n * v.diskPieceSize()
	ok(t, "create the disk", v.CreateDisk(ctx, "d1", size))
	d, err := v.OpenDisk(ctx, "d1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close(ctx) })
	return v, d
}

// pieces lists the pieces of the disk d1 made so far.
func pieces(t *testing.T, v *Volume) []string {
	t.Helper()
	area, err := v.areaView(asAdmin, DiskArea)
	if err != nil {
		t.Fatal(err)
	}
	return names(t, area, "/d1")
}

func randomBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// TestDiskPieceSize: a piece is a whole number of small blocks and of
// sectors, at least pieceBlocks blocks: 64 MiB pieces of 4 MiB blocks.
func TestDiskPieceSize(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	p, b := v.diskPieceSize(), x.fs.engine.SmallBlockPlainSize()
	if p%b != 0 || p%SectorSize != 0 || p/b < pieceBlocks {
		t.Fatalf("piece %d bytes with %d-byte blocks", p, b)
	}
	const block = 4<<20 - 16*16 // 16 frames of 256 KiB, less their tags
	if n := int64(pieceBlocks) * block; n%SectorSize != 0 {
		t.Fatalf("16 production blocks are %d bytes: not whole sectors", n)
	}
}

// TestDiskHidden: no path reaches the disk area, over any operation, as
// with the upload area.
func TestDiskHidden(t *testing.T) {
	x := newFixture(t)
	v, d := newDisk(t, x, 2)
	ok(t, "a file", v.WriteFile(asAdmin, "top.txt", []byte("top"), 0o644))
	ok(t, "a write", d.WriteAt(ctx, []byte("data"), 0, true))
	if got := names(t, v, "/"); !slices.Equal(got, []string{"top.txt"}) {
		t.Errorf("the volume lists %v; the disk area must not show", got)
	}
	area := "/" + DiskArea
	for _, p := range []string{area, area + "/d1", area + "/d1/00000000"} {
		if _, err := v.Stat(asAdmin, p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stat %s: %v; want not found", p, err)
		}
	}
	denied(t, "make the area's name", v.Mkdir(asAdmin, area, 0o755))
	denied(t, "rename onto it", v.Rename(asAdmin, "top.txt", area))
	ok(t, "delete everything", v.RemoveAll(asAdmin, "/"))
	if got := pieces(t, v); !slices.Equal(got, []string{"00000000"}) {
		t.Errorf("after deleting everything, the disk holds %v", got)
	}
}

// TestDiskReadWrite: writes across pieces read back; a piece never
// written reads as zeros and is never made.
func TestDiskReadWrite(t *testing.T) {
	x := newFixture(t)
	v, d := newDisk(t, x, 6)
	p := d.PieceSize()
	r := rand.New(rand.NewPCG(1, 2))
	want := make([]byte, d.Size())
	write := func(off int64, n int, fua bool) {
		t.Helper()
		b := randomBytes(r, n)
		copy(want[off:], b)
		ok(t, "write", d.WriteAt(ctx, b, off, fua))
	}
	write(0, SectorSize, false)
	write(p-SectorSize, 2*SectorSize, false) // across pieces 0 and 1
	write(3*p+SectorSize, int(p), true)      // pieces 3 and 4
	got := make([]byte, d.Size())
	ok(t, "read", d.ReadAt(ctx, got, 0))
	if !bytes.Equal(got, want) {
		t.Fatal("the disk does not read back what was written")
	}
	if got := pieces(t, v); !slices.Equal(got, []string{"00000000", "00000001", "00000003", "00000004"}) {
		t.Errorf("pieces %v; want only those written", got)
	}
	if err := d.WriteAt(ctx, []byte{1}, d.Size(), false); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("a write past the end: %v", err)
	}
	if err := d.ReadAt(ctx, make([]byte, 2), d.Size()-1); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("a read past the end: %v", err)
	}
}

// pieceFile reads piece i of d1 through another handle: what is committed
// or logged, not what the Disk buffers.
func pieceFile(t *testing.T, v *Volume, i int) []byte {
	t.Helper()
	area, err := v.areaView(asAdmin, DiskArea)
	if err != nil {
		t.Fatal(err)
	}
	b, err := area.ReadFile(asAdmin, "/d1/"+[]string{"00000000", "00000001"}[i])
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestDiskFlush: writes are buffered until a flush, or a write with fua,
// makes them durable; other handles then see them.
func TestDiskFlush(t *testing.T) {
	for _, logged := range []bool{false, true} {
		name := "commits"
		if logged {
			name = "write log"
		}
		t.Run(name, func(t *testing.T) {
			var tweak []func(*Options)
			if logged {
				dir := t.TempDir()
				tweak = append(tweak, func(o *Options) { o.WriteLog = &LogOptions{Dir: dir, Tick: time.Hour} })
			}
			x := newFixture(t, tweak...)
			v, d := newDisk(t, x, 2)
			ok(t, "make piece 0", d.WriteAt(ctx, pattern(SectorSize, 1), 0, true))
			ok(t, "a write", d.WriteAt(ctx, pattern(SectorSize, 2), SectorSize, false))
			if got := pieceFile(t, v, 0); bytes.Equal(got[SectorSize:2*SectorSize], pattern(SectorSize, 2)) {
				t.Fatal("a write was seen before a flush")
			}
			ok(t, "flush", d.Flush(ctx))
			if got := pieceFile(t, v, 0); !bytes.Equal(got[SectorSize:2*SectorSize], pattern(SectorSize, 2)) {
				t.Fatal("a flushed write was not seen")
			}
			ok(t, "a write with fua", d.WriteAt(ctx, pattern(SectorSize, 3), 2*SectorSize, true))
			if got := pieceFile(t, v, 0); !bytes.Equal(got[2*SectorSize:3*SectorSize], pattern(SectorSize, 3)) {
				t.Fatal("a write with fua was not seen")
			}
			if st, on := x.fs.LogStats(); logged && (!on || st.Syncs == 0) {
				t.Errorf("write log %v: %+v; want the writes to parts of blocks logged", on, st)
			}
		})
	}
}

// TestDiskZero: zeroing a whole piece empties it, its blocks released; a
// part of a piece is written with zeros; a piece never written stays so.
func TestDiskZero(t *testing.T) {
	x := newFixture(t)
	v, d := newDisk(t, x, 3)
	p := d.PieceSize()
	ok(t, "fill pieces 0 and 1", d.WriteAt(ctx, pattern(int(2*p), 5), 0, true))
	before, _, _ := x.counts()
	ok(t, "zero piece 0 and part of 1", d.Zero(ctx, 0, p+SectorSize))
	ok(t, "zero piece 2, never written", d.Zero(ctx, 2*p, p))
	ok(t, "flush", d.Flush(ctx))
	got := make([]byte, d.Size())
	ok(t, "read", d.ReadAt(ctx, got, 0))
	want := make([]byte, d.Size())
	copy(want[p+SectorSize:], pattern(int(2*p), 5)[p+SectorSize:])
	if !bytes.Equal(got, want) {
		t.Fatal("the disk does not read zeros where zeroed")
	}
	if after, _, _ := x.counts(); after >= before {
		t.Errorf("%d blocks referenced after zeroing, %d before", after, before)
	}
	if got := pieces(t, v); !slices.Equal(got, []string{"00000000", "00000001"}) {
		t.Errorf("pieces %v", got)
	}
}

// TestDiskPiecesClose: past maxOpenPieces the least recently used pieces
// close, committing what they buffered; a flush waits for them.
func TestDiskPiecesClose(t *testing.T) {
	defer func(n int) { maxOpenPieces = n }(maxOpenPieces)
	maxOpenPieces = 2
	x := newFixture(t)
	v, d := newDisk(t, x, 5)
	p := d.PieceSize()
	for i := range int64(5) {
		ok(t, "a write", d.WriteAt(ctx, pattern(SectorSize, byte(i)), i*p, false))
	}
	ok(t, "flush", d.Flush(ctx))
	for i := range int64(5) {
		got := make([]byte, SectorSize)
		ok(t, "read", d.ReadAt(ctx, got, i*p))
		if !bytes.Equal(got, pattern(SectorSize, byte(i))) {
			t.Fatalf("piece %d does not read back", i)
		}
	}
	if got := pieceFile(t, v, 0); !bytes.Equal(got[:SectorSize], pattern(SectorSize, 0)) {
		t.Fatal("a piece closed for room lost its write")
	}
	d.mu.Lock()
	open := len(d.open)
	d.mu.Unlock()
	if open > 2 {
		t.Errorf("%d pieces open; at most 2", open)
	}
}

// TestDiskDelete: deleting a disk removes its pieces; it can't be opened
// again, and its key can be used again.
func TestDiskDelete(t *testing.T) {
	x := newFixture(t)
	v, d := newDisk(t, x, 2)
	ok(t, "a write", d.WriteAt(ctx, pattern(SectorSize, 9), 0, true))
	ok(t, "close", d.Close(ctx))
	if err := v.CreateDisk(ctx, "d1", SectorSize); !errors.Is(err, fs.ErrExist) {
		t.Errorf("making it again: %v", err)
	}
	ok(t, "delete", v.DeleteDisk(ctx, "d1"))
	if _, err := v.OpenDisk(ctx, "d1"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("opening it after: %v", err)
	}
	if err := v.DeleteDisk(ctx, "d1"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("deleting it again: %v", err)
	}
	ok(t, "make it again", v.CreateDisk(ctx, "d1", SectorSize))
	if err := v.CreateDisk(ctx, "d2", SectorSize+1); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("a size of part of a sector: %v", err)
	}
}

// TestDiskInSnapshots: a snapshot keeps the disk as it was, out of the
// snapshot's view too.
func TestDiskInSnapshots(t *testing.T) {
	x := newFixture(t)
	v, d := newDisk(t, x, 1)
	ok(t, "a write", d.WriteAt(ctx, pattern(SectorSize, 1), 0, true))
	snap, err := x.fs.TakeSnapshot(ctx, "v", "before")
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "another write", d.WriteAt(ctx, pattern(SectorSize, 2), 0, true))
	sv, err := v.Snapshot(asAdmin, snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, sv, "/"); len(got) != 0 {
		t.Errorf("the snapshot lists %v", got)
	}
	x.checkInvariants()
}

// TestDiskOfALockedVolume: a locked private volume's disks are neither
// made, opened nor deleted, and one open fails its reads and writes until
// the volume opens again, with what it wrote before still there.
func TestDiskOfALockedVolume(t *testing.T) {
	x := newFixture(t)
	vk := volumeKey(1)
	v := x.privateVolume("p", vk)
	size := 2 * v.diskPieceSize()
	ok(t, "create the disk", v.CreateDisk(ctx, "d1", size))
	d, err := v.OpenDisk(ctx, "d1")
	if err != nil {
		t.Fatal(err)
	}
	data := pattern(2*SectorSize, 3)
	ok(t, "write", d.WriteAt(ctx, data, SectorSize, true))

	if err := x.fs.LockVolume(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	back := make([]byte, len(data))
	isLocked(t, "ReadAt", d.ReadAt(ctx, back, SectorSize))
	isLocked(t, "WriteAt", d.WriteAt(ctx, data, 0, true))
	d.Close(ctx)
	_, err = v.OpenDisk(ctx, "d1")
	isLocked(t, "OpenDisk", err)
	isLocked(t, "CreateDisk", v.CreateDisk(ctx, "d2", size))
	isLocked(t, "DeleteDisk", v.DeleteDisk(ctx, "d1"))

	ok(t, "open the volume", x.fs.OpenVolume(ctx, "p", vk))
	d, err = v.OpenDisk(ctx, "d1")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close(ctx)
	if err := d.ReadAt(ctx, back, SectorSize); err != nil || !bytes.Equal(back, data) {
		t.Fatalf("read back once open: %v", err)
	}
}
