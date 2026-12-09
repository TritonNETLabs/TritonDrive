package nfsv4_test

import (
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
)

// TestReadDirFirstPageWithHandles (TritonDrive): a listing's first page,
// when the client asks for the entries' handles, holds at most
// FirstPageWithHandles entries; the pages after it, and a first page
// without handles, as many as fit.
func TestReadDirFirstPageWithHandles(t *testing.T) {
	fs := newTestTree()
	c := newSessionClient(t, &nfsv4.Server{FS: fs}, false)
	page := func(cookie uint64, attrs ...nfsv4.Attr) (n int, last uint64, eof bool) {
		t.Helper()
		b, slot := c.Seq()
		lookupPath(b, "many")
		e := b.Op(nfsv4.OpReadDir)
		e.Uint64(cookie)
		e.Uint64(0)
		e.Uint32(0)
		e.Uint32(32768)
		encodeBitmap(e, attrs...)
		r, err := c.DoSeq(b, slot)
		if err != nil {
			t.Fatal(err)
		}
		skipLookups(t, r, 1)
		must(t, r, nfsv4.OpReadDir)
		r.D.Uint64()
		for r.D.Bool() {
			last = r.D.Uint64()
			r.D.String(255)
			skipBitmap(r.D)
			r.D.Opaque(1024)
			n++
		}
		eof = r.D.Bool()
		if err := r.D.Err(); err != nil {
			t.Fatal(err)
		}
		return n, last, eof
	}
	n, last, eof := page(0, nfsv4.AttrType, nfsv4.AttrFileHandle)
	if n != nfsv4.FirstPageWithHandles || eof {
		t.Fatalf("first page with handles: %d entries (eof %v), want %d", n, eof, nfsv4.FirstPageWithHandles)
	}
	if n, _, _ := page(last, nfsv4.AttrType, nfsv4.AttrFileHandle); n <= nfsv4.FirstPageWithHandles {
		t.Errorf("second page with handles: %d entries", n)
	}
	if n, _, _ := page(0, nfsv4.AttrType); n <= nfsv4.FirstPageWithHandles {
		t.Errorf("first page without handles: %d entries", n)
	}
}
