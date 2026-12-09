package vfs

import (
	"bytes"
	"context"
	"os"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Fetching ahead (ADR-0023): a handle's reader asks Layer 1 to fetch the
// next blocks of a file read in order, and the handle ends that when it
// closes or moves to a new version.

// prefetchMem is the test memStore, also a blockstore.Prefetcher that keeps
// the context of each request.
type prefetchMem struct {
	*memStore
	pmu  sync.Mutex
	ctxs []context.Context
}

func (p *prefetchMem) Prefetch(ctx context.Context, ids []blockstore.BlockID) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.ctxs = append(p.ctxs, ctx)
}

// take returns the contexts of the requests since the last call.
func (p *prefetchMem) take() []context.Context {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	out := p.ctxs
	p.ctxs = nil
	return out
}

func withPrefetch(ps **prefetchMem) func(*Options) {
	return func(o *Options) {
		*ps = &prefetchMem{memStore: o.Blocks.(*memStore)}
		o.Blocks = *ps
	}
}

// readInOrder reads f from off for n bytes, 16 at a time, and checks them.
func readInOrder(t *testing.T, f *File, want []byte, off, n int) {
	t.Helper()
	buf := make([]byte, 16)
	for pos := off; pos < off+n; pos += len(buf) {
		if _, err := f.ReadAt(buf, int64(pos)); err != nil || !bytes.Equal(buf, want[pos:pos+16]) {
			t.Fatalf("read at %d: %v", pos, err)
		}
	}
}

func allEnded(ctxs []context.Context) bool {
	for _, c := range ctxs {
		if c.Err() == nil {
			return false
		}
	}
	return true
}

func TestHandlesEndFetchingAhead(t *testing.T) {
	var ps *prefetchMem
	x := newFixture(t, withPrefetch(&ps))
	v := x.volume("v", 0)
	want := pattern(12*tBlock, 3)
	v.WriteFile(ctx, "f", want, 0o644)

	for name, end := range map[string]func(*File){
		"close": func(f *File) { f.Close() },
		"abort": func(f *File) { f.Abort() },
	} {
		f := mustOpen(t, v, "f", os.O_RDONLY)
		readInOrder(t, f, want, 0, 2*tBlock)
		ctxs := ps.take()
		if len(ctxs) == 0 || allEnded(ctxs) {
			t.Fatalf("%s: a file read in order fetched nothing ahead", name)
		}
		end(f)
		if !allEnded(ctxs) {
			t.Fatalf("%s: fetching ahead outlived the handle", name)
		}
	}

	// A commit moves the handle to the new version: fetching ahead for the
	// old one ends, and reads in order fetch ahead for the new one.
	f := mustOpen(t, v, "f", os.O_RDWR)
	defer f.Close()
	readInOrder(t, f, want, 0, 2*tBlock)
	old := ps.take()
	// A whole block, so the sync commits with the write log too (ADR-0054).
	nb := pattern(tBlock, 9)
	copy(want[5*tBlock:], nb)
	if _, err := f.WriteAt(nb, 5*tBlock); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if len(old) == 0 || !allEnded(old) {
		t.Fatal("fetching ahead for the old version outlived the commit")
	}
	readInOrder(t, f, want, 0, 12*tBlock)
	if ctxs := ps.take(); len(ctxs) == 0 || allEnded(ctxs) {
		t.Fatal("reads of the new version fetched nothing ahead")
	}
}
