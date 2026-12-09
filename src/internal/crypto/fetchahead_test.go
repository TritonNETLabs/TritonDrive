package crypto

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Fetching ahead for files read in order (ADR-0023).

// prefetchStore is a memStore that is also a blockstore.Prefetcher: it
// records the blocks asked for and the context each request came with.
type prefetchStore struct {
	*memStore
	pmu   sync.Mutex
	asked []blockstore.BlockID
	ctxs  []context.Context
}

func (p *prefetchStore) Prefetch(ctx context.Context, ids []blockstore.BlockID) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.asked = append(p.asked, ids...)
	p.ctxs = append(p.ctxs, ctx)
}

func (p *prefetchStore) take() (asked []blockstore.BlockID, ctxs []context.Context) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	asked, ctxs = p.asked, p.ctxs
	p.asked, p.ctxs = nil, nil
	return asked, ctxs
}

func newPrefetchFixture(t *testing.T, opts ...fixOpt) (*fixture, *prefetchStore) {
	t.Helper()
	ps := &prefetchStore{memStore: newMemStore()}
	f := newFixture(t, append([]fixOpt{func(o *Options) { o.Store = ps }}, opts...)...)
	f.store = ps.memStore
	return f, ps
}

// blockIDs returns the ids of blocks first..last of m, holes left out.
func blockIDs(m FileMeta, first, last int) []blockstore.BlockID {
	var out []blockstore.BlockID
	for i := first; i <= last; i++ {
		if !m.Blocks[i].IsHole() {
			out = append(out, m.Blocks[i].ID)
		}
	}
	return out
}

func TestFetchAheadForSequentialReads(t *testing.T) {
	f, ps := newPrefetchFixture(t)
	data := payload(10, 12*tBlock-7)
	clear(data[6*tBlock : 7*tBlock]) // block 6 is a hole
	m := f.write(data)
	if !m.Blocks[6].IsHole() {
		t.Fatal("block 6 is not a hole")
	}
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()
	defer r.Close()

	if got := readAll(t, r, 0, 16); !bytes.Equal(got, data) {
		t.Fatal("wrong data")
	}
	// Every block after the first is asked for once, in order, the hole
	// left out, nothing past the end.
	asked, _ := ps.take()
	if want := blockIDs(m, 1, 11); !slices.Equal(asked, want) {
		t.Fatalf("asked for %d blocks ahead, want %d: blocks 1 to 11 but the hole", len(asked), len(want))
	}
	if st := f.e.Stats(); st.BlocksAhead != 10 {
		t.Fatalf("BlocksAhead = %d, want 10", st.BlocksAhead)
	}
}

func TestFetchAheadStartsAfterABlockInOrder(t *testing.T) {
	f, ps := newPrefetchFixture(t)
	data := payload(11, 12*tBlock)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()
	defer r.Close()

	// Two frames in order: the window has not grown to a block yet.
	buf := make([]byte, 16)
	for off := int64(0); off < 2*tPlain; off += 16 {
		r.ReadAtContext(ctx, buf, off)
	}
	if asked, _ := ps.take(); len(asked) != 0 {
		t.Fatalf("asked for %d blocks after two frames", len(asked))
	}
	// The rest of the first block: the next four are asked for.
	for off := int64(2 * tPlain); off < tBlock; off += 16 {
		r.ReadAtContext(ctx, buf, off)
	}
	if asked, _ := ps.take(); !slices.Equal(asked, blockIDs(m, 1, 4)) {
		t.Fatalf("asked for %d blocks after the first, want blocks 1 to 4", len(asked))
	}
}

func TestNoFetchAheadForRandomReads(t *testing.T) {
	f, ps := newPrefetchFixture(t)
	data := payload(12, 20*tBlock)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()
	defer r.Close()
	for _, off := range []int64{19*tBlock + 5, 15*tBlock + 40, 11 * tBlock, 7*tBlock + 100, 3*tBlock + 7, 30} {
		buf := make([]byte, tBlock-10) // nearly a block's worth, but far apart
		if _, err := r.ReadAtContext(ctx, buf, off); err != nil {
			t.Fatal(err)
		}
	}
	if asked, _ := ps.take(); len(asked) != 0 {
		t.Fatalf("random reads asked for %d blocks ahead", len(asked))
	}
}

func TestFetchAheadAgainAfterASeek(t *testing.T) {
	f, ps := newPrefetchFixture(t)
	data := payload(13, 12*tBlock)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()
	defer r.Close()
	buf := make([]byte, 16)
	for off := int64(0); off < 4*tBlock; off += 16 {
		r.ReadAtContext(ctx, buf, off)
	}
	ps.take()
	// Back to the start and in order again: blocks fetched ahead may have
	// been evicted since, so they are asked for again.
	r.ReadAtContext(ctx, buf, 10*tBlock)
	for off := int64(0); off < tBlock; off += 16 {
		r.ReadAtContext(ctx, buf, off)
	}
	if asked, _ := ps.take(); !slices.Equal(asked, blockIDs(m, 1, 4)) {
		t.Fatalf("after a seek, asked for %d blocks, want blocks 1 to 4 again", len(asked))
	}
}

func TestFetchAheadDepth(t *testing.T) {
	for _, tc := range []struct {
		depth int
		want  int // blocks asked for after reading the first
	}{{0, 4}, {2, 2}, {-1, 0}} {
		f, ps := newPrefetchFixture(t, func(o *Options) { o.PrefetchBlocks = tc.depth })
		m := f.write(payload(14, 12*tBlock))
		file, _ := f.e.Open(ctx, m)
		r := file.ReadAhead()
		buf := make([]byte, 16)
		for off := int64(0); off < tBlock; off += 16 {
			r.ReadAtContext(ctx, buf, off)
		}
		r.Close()
		if asked, _ := ps.take(); !slices.Equal(asked, blockIDs(m, 1, tc.want)) {
			t.Errorf("PrefetchBlocks %d: asked for %d blocks, want %d", tc.depth, len(asked), tc.want)
		}
	}
}

func TestCloseCancelsFetchingAhead(t *testing.T) {
	f, ps := newPrefetchFixture(t)
	data := payload(15, 12*tBlock)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()

	// The fetches outlive the read that asked for them ...
	rctx, cancel := context.WithCancel(ctx)
	buf := make([]byte, 16)
	for off := int64(0); off < 2*tBlock; off += 16 {
		if _, err := r.ReadAtContext(rctx, buf, off); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	asked, ctxs := ps.take()
	if len(asked) == 0 {
		t.Fatal("nothing asked for")
	}
	for _, c := range ctxs {
		if c.Err() != nil {
			t.Fatal("fetching ahead ended with the read")
		}
	}
	// ... and end when the reader is closed.
	r.Close()
	for _, c := range ctxs {
		if c.Err() == nil {
			t.Fatal("fetching ahead outlived the reader")
		}
	}
	// A closed reader still reads, without fetching ahead.
	if got := readAll(t, r, 2*tBlock, 16); !bytes.Equal(got, data[2*tBlock:]) {
		t.Fatal("wrong data after Close")
	}
	if asked, _ := ps.take(); len(asked) != 0 {
		t.Fatalf("a closed reader asked for %d blocks", len(asked))
	}
}
