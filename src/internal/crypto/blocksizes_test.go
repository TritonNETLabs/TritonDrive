package crypto

import (
	"slices"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// Bigger blocks (ADR-0071).

// TestBlockSizesByDefault: new files' blocks are 16 MiB on the wire, small
// ones 4 MiB; an engine of fewer frames has small blocks no bigger than
// its own.
func TestBlockSizesByDefault(t *testing.T) {
	ring, err := keys.NewRing(keys.NewMock("kek-1"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(Options{Store: newMemStore(), Keys: ring})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := e.BlockPlainSize(), int64(64*FramePlaintextSize); got != want {
		t.Errorf("blocks of %d bytes, want %d", got, want)
	}
	if got, want := e.SmallBlockPlainSize(), int64(16*FramePlaintextSize); got != want {
		t.Errorf("small blocks of %d bytes, want %d", got, want)
	}
	if got := newFixture(t).e.SmallBlockPlainSize(); got != tBlock {
		t.Errorf("an engine of %d-byte blocks has small ones of %d", tBlock, got)
	}
}

// TestNewFileBlockSizes: a new file takes the blocks asked for; files of
// either size are written, changed and read alike, each by its own blocks:
// a change stores one block of the file's size. Blocks that are not a
// whole number of frames, or too big, are refused.
func TestNewFileBlockSizes(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.BlockFrames, o.SmallBlockFrames = 8, 2 })
	big, small := f.e.BlockPlainSize(), f.e.SmallBlockPlainSize()
	if big != 4*small {
		t.Fatalf("blocks of %d and %d bytes", big, small)
	}
	data := payload(1, int(3*big+17))
	for _, block := range []int64{big, small} {
		m, err := f.e.NewFile(ctx, block)
		if err != nil {
			t.Fatal(err)
		}
		if m.Size != 0 || len(m.Blocks) != 0 || m.BlockPlainSize() != block {
			t.Fatalf("a new file of %d-byte blocks: %d bytes, %d blocks, blocks of %d", block, m.Size, len(m.Blocks), m.BlockPlainSize())
		}
		up, err := f.e.WriteAt(ctx, m, data, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.mustEqual(up.Meta, data)
		if want := (int64(len(data)) + block - 1) / block; int64(len(up.Meta.Blocks)) != want {
			t.Fatalf("%d bytes in %d blocks of %d, want %d", len(data), len(up.Meta.Blocks), block, want)
		}

		changed := append([]byte(nil), data...)
		changed[big+5] ^= 0xff
		up2, err := f.e.WriteAt(ctx, up.Meta, changed[big+5:big+6], big+5)
		if err != nil {
			t.Fatal(err)
		}
		f.mustEqual(up2.Meta, changed)
		if len(up2.Added) != 1 {
			t.Fatalf("a one-byte change stored %d blocks", len(up2.Added))
		}
		stored, err := f.store.Get(ctx, up2.Added[0], 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		if want := f.e.geom.framesIn(block) * tFrame; int64(len(stored)) != want {
			t.Fatalf("a change to a file of %d-byte blocks stored %d bytes, want %d", block, len(stored), want)
		}
	}
	for _, block := range []int64{0, -tPlain, tPlain + 1, blockstore.MaxBlockSize / tFrame * tPlain * 2} {
		if _, err := f.e.NewFile(ctx, block); err == nil {
			t.Errorf("a new file of %d-byte blocks", block)
		}
	}
}

// TestFetchAheadInBytes: a file of bigger blocks fetches as many bytes
// ahead as one of small blocks: PrefetchBlocks counts small blocks.
func TestFetchAheadInBytes(t *testing.T) {
	f, ps := newPrefetchFixture(t, func(o *Options) { o.BlockFrames, o.SmallBlockFrames = 4*tFrames, tFrames })
	big, small := f.e.BlockPlainSize(), f.e.SmallBlockPlainSize()
	for _, c := range []struct {
		block int64
		want  int // blocks asked for after reading the first
	}{{small, 4}, {big, 1}} {
		m, err := f.e.NewFile(ctx, c.block)
		if err != nil {
			t.Fatal(err)
		}
		up, err := f.e.WriteAt(ctx, m, payload(16, int(12*big)), 0)
		if err != nil {
			t.Fatal(err)
		}
		ps.take()
		file, _ := f.e.Open(ctx, up.Meta)
		r := file.ReadAhead()
		buf := make([]byte, 16)
		for off := int64(0); off < c.block; off += 16 {
			r.ReadAtContext(ctx, buf, off)
		}
		r.Close()
		if asked, _ := ps.take(); !slices.Equal(asked, blockIDs(up.Meta, 1, c.want)) {
			t.Errorf("blocks of %d bytes: asked for %d blocks ahead, want %d", c.block, len(asked), c.want)
		}
	}
}
