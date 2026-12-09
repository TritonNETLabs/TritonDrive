package cache

import (
	"bytes"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// A reader's first read fetches just its range (ADR-0034): a thumbnailer
// reading the heads of many files must not fetch them whole.

func TestFirstReadFetchesItsRangeOnly(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(1)
	below.store(id, data)
	first := blockstore.WithFirstRead(ctx)

	got, err := c.Get(first, id, 100, 50)
	if err != nil || !bytes.Equal(got, data[100:150]) {
		t.Fatalf("first read = %d bytes, %v", len(got), err)
	}
	if r := below.getRanges[len(below.getRanges)-1]; r != [2]int64{100, 50} {
		t.Fatalf("fetched %v from below, want just the range", r)
	}
	if cached, _ := c.Contains(id); cached {
		t.Fatal("a range was cached as the block")
	}
	if st := c.Stats(); st.RangeFetched != 1 || st.Misses != 1 {
		t.Fatalf("range fetched %d, misses %d", st.RangeFetched, st.Misses)
	}

	// A second first read of the block: read often enough to keep.
	if got, err := c.Get(first, id, 0, 50); err != nil || !bytes.Equal(got, data[:50]) {
		t.Fatalf("second first read = %d bytes, %v", len(got), err)
	}
	if r := below.getRanges[len(below.getRanges)-1]; r != [2]int64{0, -1} {
		t.Fatalf("second first read fetched %v, want the whole block", r)
	}
	if cached, _ := c.Contains(id); !cached {
		t.Fatal("the block was not cached the second time")
	}
	gets := below.getsOf(id)
	if got, err := c.Get(first, id, 500, 10); err != nil || !bytes.Equal(got, data[500:510]) || below.getsOf(id) != gets {
		t.Fatalf("a hit went below: %v", err)
	}
}

func TestReadsThatGoOnFetchWholeBlocks(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, nil)
	id, data := block(2)
	below.store(id, data)
	// Without the mark, as for a reader past its first fetch.
	if got, err := c.Get(ctx, id, 100, 50); err != nil || !bytes.Equal(got, data[100:150]) {
		t.Fatalf("= %d bytes, %v", len(got), err)
	}
	if cached, _ := c.Contains(id); !cached {
		t.Fatal("a read that goes on did not cache the block")
	}

	// A first read of a whole block is checked and kept.
	id2, data2 := block(3)
	below.store(id2, data2)
	if got, err := c.Get(blockstore.WithFirstRead(ctx), id2, 0, int64(len(data2))); err != nil || !bytes.Equal(got, data2) {
		t.Fatalf("= %d bytes, %v", len(got), err)
	}
	if cached, _ := c.Contains(id2); !cached {
		t.Fatal("a first read of the whole block did not cache it")
	}
	if st := c.Stats(); st.RangeFetched != 0 {
		t.Fatalf("range fetched %d, want 0", st.RangeFetched)
	}
}

func TestFirstReadWindowOff(t *testing.T) {
	below := newFakeBelow()
	c := open(t, t.TempDir(), below, func(o *Options) { o.FirstReadWindow = -1 })
	id, data := block(4)
	below.store(id, data)
	if _, err := c.Get(blockstore.WithFirstRead(ctx), id, 100, 50); err != nil {
		t.Fatal(err)
	}
	if cached, _ := c.Contains(id); !cached {
		t.Fatal("with the window off a first read did not fetch the block")
	}
}

func TestFirstReadsAreBounded(t *testing.T) {
	c := open(t, t.TempDir(), newFakeBelow(), nil)
	for i := range maxFirstReads + 10 {
		c.firstMiss(blockstore.BlockID{byte(i), byte(i >> 8), 1})
	}
	if n := len(c.firstReads); n > maxFirstReads {
		t.Fatalf("%d blocks remembered, want at most %d", n, maxFirstReads)
	}
}

// A small block of a pack is fetched whole on a first read too, with its
// neighbours: reading many small files cold costs a pack read for most of
// them, not a request each (ADR-0023).
func TestFirstReadOfAPackedBlockFetchesItWhole(t *testing.T) {
	below := newNeighbourBelow()
	c := open(t, t.TempDir(), below, nil)
	ids, data := below.pack(1, 2, 3)
	first := blockstore.WithFirstRead(ctx)
	if got, err := c.Get(first, ids[0], 0, 50); err != nil || !bytes.Equal(got, data[0][:50]) {
		t.Fatalf("first read = %d bytes, %v", len(got), err)
	}
	if r := below.getRanges[len(below.getRanges)-1]; r != [2]int64{0, -1} {
		t.Fatalf("fetched %v from below, want the whole piece", r)
	}
	for _, id := range ids {
		if cached, _ := c.Contains(id); !cached {
			t.Fatal("the piece or its neighbours were not kept")
		}
	}
	if st := c.Stats(); st.RangeFetched != 0 {
		t.Fatalf("range fetched %d", st.RangeFetched)
	}
}
