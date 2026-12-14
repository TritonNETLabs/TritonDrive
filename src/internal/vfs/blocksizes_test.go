package vfs

import (
	"bytes"
	"os"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
)

// Bigger blocks (ADR-0071).

// bigBlocks gives the fixture's engine blocks four times its small ones,
// as 16 MiB to 4 MiB.
func bigBlocks(o *Options) { o.Crypto.BlockFrames, o.Crypto.SmallBlockFrames = 16, 4 }

// blockOf returns the block size of the file at p.
func (x *fixture) blockOf(v *Volume, p string) int64 {
	x.t.Helper()
	n, err := v.lookup(ctx, p)
	if err != nil {
		x.t.Fatal(err)
	}
	var m crypto.FileMeta
	if err := m.UnmarshalBinary(n.Content); err != nil {
		x.t.Fatal(err)
	}
	return m.BlockPlainSize()
}

// TestNewFilesBlockSizes: a new file has the engine's blocks, unless the
// context asks for small ones; a file keeps the blocks it was made with,
// whoever writes it next; a disk's pieces have small blocks.
func TestNewFilesBlockSizes(t *testing.T) {
	x := newFixture(t, bigBlocks)
	v := x.volume("v", 0)
	big, small := x.fs.engine.BlockPlainSize(), x.fs.engine.SmallBlockPlainSize()
	data := pattern(int(3*big+7), 1)
	ok(t, "write f", v.WriteFile(ctx, "f", data, 0o644))
	ok(t, "write s", v.WriteFile(WithSmallBlocks(ctx), "s", data, 0o644))
	for p, want := range map[string]int64{"/f": big, "/s": small} {
		if got := x.blockOf(v, p); got != want {
			t.Errorf("%s has blocks of %d bytes, want %d", p, got, want)
		}
		if got := mustRead(t, v, p[1:]); !bytes.Equal(got, data) {
			t.Errorf("%s: content differs", p)
		}
	}

	changed := bytes.Clone(data)
	copy(changed[big+3:], "changed")
	f := mustOpen(t, v, "s", os.O_RDWR)
	if _, err := f.WriteAt([]byte("changed"), big+3); err != nil {
		t.Fatal(err)
	}
	ok(t, "close s", f.Close())
	ok(t, "write f again", v.WriteFile(WithSmallBlocks(ctx), "f", changed, 0o644))
	for p, want := range map[string]int64{"/f": big, "/s": small} {
		if got := x.blockOf(v, p); got != want {
			t.Errorf("written again, %s has blocks of %d bytes, want %d", p, got, want)
		}
		if got := mustRead(t, v, p[1:]); !bytes.Equal(got, changed) {
			t.Errorf("%s: content differs", p)
		}
	}

	if p := v.diskPieceSize(); p%small != 0 || p%SectorSize != 0 || p/small < pieceBlocks {
		t.Fatalf("disk pieces of %d bytes, with %d-byte small blocks", p, small)
	}
	ok(t, "create the disk", v.CreateDisk(ctx, "d1", v.diskPieceSize()))
	d, err := v.OpenDisk(ctx, "d1")
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "write the disk", d.WriteAt(ctx, pattern(SectorSize, 2), SectorSize, false))
	ok(t, "flush the disk", d.Flush(ctx))
	if got := x.blockOf(d.v, d.path(0)); got != small {
		t.Errorf("a disk's piece has blocks of %d bytes, want %d", got, small)
	}
	ok(t, "close the disk", d.Close(ctx))
}

// TestBufferInBytes: a handle buffers as many bytes whatever its file's
// blocks: of blocks four times bigger, a quarter as many.
func TestBufferInBytes(t *testing.T) {
	x := newFixture(t, bigBlocks, func(o *Options) { o.MaxDirtyBlocks = 8 })
	v := x.volume("v", 0)
	big, small := x.fs.engine.BlockPlainSize(), x.fs.engine.SmallBlockPlainSize()
	for _, c := range []struct {
		open  func() *File
		block int64
		holds int64 // blocks buffered before a commit
	}{
		{func() *File { return mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE) }, big, 2},
		{func() *File {
			f, err := v.OpenFile(WithSmallBlocks(ctx), "s", os.O_WRONLY|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}, small, 8},
	} {
		f := c.open()
		before := x.fs.WriteStats().Commits[CauseFull]
		data := pattern(int((c.holds+1)*c.block), 3)
		if _, err := f.WriteAt(data[:c.holds*c.block], 0); err != nil {
			t.Fatal(err)
		}
		if got := x.fs.WriteStats().Commits[CauseFull]; got != before {
			t.Fatalf("blocks of %d bytes: %d buffered committed", c.block, c.holds)
		}
		if _, err := f.WriteAt(data[c.holds*c.block:], c.holds*c.block); err != nil {
			t.Fatal(err)
		}
		if got := x.fs.WriteStats().Commits[CauseFull]; got != before+1 {
			t.Fatalf("blocks of %d bytes: %d full commits for %d buffered, want 1", c.block, got-before, c.holds+1)
		}
		ok(t, "close", f.Close())
	}
}
