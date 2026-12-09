package nfs

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv3"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

const (
	procReaddir     = 16
	procReaddirPlus = 17
	stBadCookie     = 10003
)

// page is one READDIR or READDIRPLUS reply.
type page struct {
	status   uint32
	names    []string
	cookies  []uint64
	handles  int
	verifier uint64
	eof      bool
	size     int64 // the reply, from its status on
}

// readdir sends one READDIR, or READDIRPLUS with plus, asking for at most
// count bytes -- dircount an eighth of it, as Linux's client asks.
func readdir(t *testing.T, tgt *nfsc.Target, fh []byte, plus bool, cookie, verf uint64, count uint32) page {
	t.Helper()
	var st uint32
	var res io.ReadSeeker
	if plus {
		st, res = call(t, tgt, &struct {
			rpc.Header
			FH                 []byte
			Cookie, Verf       uint64
			DirCount, MaxCount uint32
		}{header(procReaddirPlus), fh, cookie, verf, max(count/8, 512), count})
	} else {
		st, res = call(t, tgt, &struct {
			rpc.Header
			FH           []byte
			Cookie, Verf uint64
			Count        uint32
		}{header(procReaddir), fh, cookie, verf, count})
	}
	p := page{status: st}
	if st != stOK {
		return p
	}
	cur, _ := res.Seek(0, io.SeekCurrent) // after the status
	end, _ := res.Seek(0, io.SeekEnd)
	res.Seek(cur, io.SeekStart)
	p.size = end - cur + 4
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// opaque reads opaque data and the padding after it, which
	// xdr.ReadOpaque leaves.
	opaque := func() []byte {
		t.Helper()
		b, err := xdr.ReadOpaque(res)
		must(err)
		if pad := (4 - len(b)%4) % 4; pad > 0 {
			_, err := res.Seek(int64(pad), io.SeekCurrent)
			must(err)
		}
		return b
	}
	attrs := func() {
		t.Helper()
		if follows, err := xdr.ReadUint32(res); err != nil {
			t.Fatal(err)
		} else if follows == 1 {
			var a nfsc.Fattr
			must(xdr.Read(res, &a))
		}
	}
	attrs()
	must(xdr.Read(res, &p.verifier))
	for {
		follows, err := xdr.ReadUint32(res)
		must(err)
		if follows == 0 {
			break
		}
		var id, ck uint64
		must(xdr.Read(res, &id))
		name := opaque()
		must(xdr.Read(res, &ck))
		if plus {
			attrs()
			if has, err := xdr.ReadUint32(res); err != nil {
				t.Fatal(err)
			} else if has == 1 {
				opaque()
				p.handles++
			}
		}
		p.names, p.cookies = append(p.names, string(name)), append(p.cookies, ck)
	}
	eof, err := xdr.ReadUint32(res)
	must(err)
	p.eof = eof == 1
	return p
}

// listAll pages through a directory as a client does, checking each page.
func listAll(t *testing.T, tgt *nfsc.Target, fh []byte, plus bool, count uint32) (names []string, pages int, verifier uint64) {
	t.Helper()
	cookie, verf := uint64(0), uint64(0)
	for {
		p := readdir(t, tgt, fh, plus, cookie, verf, count)
		if p.status != stOK {
			t.Fatalf("page %d: status %d", pages+1, p.status)
		}
		if p.size > int64(count) {
			t.Fatalf("page %d: %d bytes, asked for at most %d", pages+1, p.size, count)
		}
		if verf != 0 && p.verifier != verf {
			t.Fatalf("page %d: the verifier changed", pages+1)
		}
		if plus && p.handles != len(p.names)-dots(p.names) {
			t.Fatalf("page %d: %d handles for %d names", pages+1, p.handles, len(p.names))
		}
		pages++
		names = append(names, p.names...)
		if p.eof {
			return names, pages, p.verifier
		}
		if len(p.cookies) == 0 || p.cookies[len(p.cookies)-1] <= cookie {
			t.Fatalf("page %d: no further entries and not the end: %v", pages, p.cookies)
		}
		cookie, verf = p.cookies[len(p.cookies)-1], p.verifier
	}
}

func dots(names []string) int {
	n := 0
	for _, name := range names {
		if name == "." || name == ".." {
			n++
		}
	}
	return n
}

func (e *env) kept() int {
	l := &e.srv.h.listings
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.kept)
}

// TestListingInPages: a directory listed page by page, as clients do,
// gives every name once, in order, each page within what the client asked
// for -- read once, not once a page (ADR-0039).
func TestListingInPages(t *testing.T) {
	e := newEnv(t, 0)
	var want []string
	for i := range 1500 {
		name := fmt.Sprintf("f-%04d-%s", i, strings.Repeat("x", i%200))
		want = append(want, name)
		if err := e.vol.WriteFile(ctx, "media/big/"+name, nil, 0o644); err != nil {
			if err := e.vol.MkdirAll(ctx, "media/big", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := e.vol.WriteFile(ctx, "media/big/"+name, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	slices.Sort(want)
	want = append([]string{".", ".."}, want...)
	tgt := e.target()
	fh := lookup(t, tgt, "big")
	for _, c := range []struct {
		plus  bool
		count uint32
	}{{false, 1024}, {false, 64 << 10}, {true, 4096}, {true, 64 << 10}} {
		names, pages, _ := listAll(t, tgt, fh, c.plus, c.count)
		if !slices.Equal(names, want) {
			t.Fatalf("plus %v, %d bytes: %d names, want %d", c.plus, c.count, len(names), len(want))
		}
		if pages < 2 {
			t.Fatalf("plus %v, %d bytes: one page", c.plus, c.count)
		}
		t.Logf("plus %v, %d bytes: %d pages", c.plus, c.count, pages)
	}
	if e.kept() != 1 {
		t.Fatalf("%d listings kept", e.kept())
	}
}

// TestListingVerifiers: a page carries on only the listing its verifier
// names -- for the same directory, and as it was on its first page.
func TestListingVerifiers(t *testing.T) {
	e := newEnv(t, 0)
	for _, d := range []string{"a", "b"} {
		e.vol.MkdirAll(ctx, "media/"+d, 0o755)
		for i := range 300 {
			e.vol.WriteFile(ctx, fmt.Sprintf("media/%s/%s-%03d", d, d, i), nil, 0o644)
		}
	}
	tgt := e.target()
	a, b := lookup(t, tgt, "a"), lookup(t, tgt, "b")
	first := readdir(t, tgt, a, true, 0, 0, 4096)
	if first.eof {
		t.Fatal("a fits one page")
	}
	next := first.cookies[len(first.cookies)-1]

	// Another directory's verifier.
	if p := readdir(t, tgt, b, true, next, first.verifier, 4096); p.status != stBadCookie {
		t.Fatalf("b with a's verifier: status %d", p.status)
	}
	// A change after the first page: the listing goes on as it was, and the
	// next one shows it.
	e.vol.WriteFile(ctx, "media/a/a-new", nil, 0o644)
	if p := readdir(t, tgt, a, true, next, first.verifier, 4096); p.status != stOK || slices.Contains(p.names, "a-new") {
		t.Fatalf("a page after a change: status %d", p.status)
	}
	if names, _, _ := listAll(t, tgt, a, true, 4096); !slices.Contains(names, "a-new") {
		t.Fatal("a new listing does not show the change")
	}
	// A listing no longer kept is read again: unchanged, it has the same
	// verifier and the client carries on; changed, the client starts again.
	defer func(n int) { maxListings = n }(maxListings)
	maxListings = 1
	first = readdir(t, tgt, a, true, 0, 0, 4096)
	next = first.cookies[len(first.cookies)-1]
	listAll(t, tgt, b, true, 4096) // pushes a's out
	p := readdir(t, tgt, a, true, next, first.verifier, 4096)
	if p.status != stOK || len(p.names) == 0 || p.names[0] <= first.names[len(first.names)-1] {
		t.Fatalf("a page of a listing no longer kept: status %d, %v", p.status, p.names)
	}
	listAll(t, tgt, b, true, 4096)
	e.vol.Remove(ctx, "media/a/a-new")
	if p := readdir(t, tgt, a, true, next, first.verifier, 4096); p.status != stBadCookie {
		t.Fatalf("a page of a changed listing no longer kept: status %d", p.status)
	}
	// Listings are kept for whoever read them -- the same reader whatever
	// value the control plane opened the volume as.
	maxListings = 64
	vol, err := e.fs.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	g := e.grant(true)
	g.Volume = vol
	e.hosts.set(g)
	listAll(t, tgt, a, true, 4096)
	before := e.kept()
	g.Volume = e.vol
	e.hosts.set(g)
	listAll(t, tgt, a, true, 4096)
	if e.kept() != before {
		t.Fatalf("%d listings kept, want %d: the volume opened again made another reader", e.kept(), before)
	}
	g = e.grant(true)
	g.Actor = vfs.Actor{User: 100001}
	e.hosts.set(g)
	n := e.kept()
	listAll(t, tgt, a, true, 4096)
	if e.kept() != n+1 {
		t.Fatalf("%d listings kept, want %d: another actor's was used", e.kept(), n+1)
	}
}

// TestListingFirstPagePlus: a listing's first READDIRPLUS reply holds at
// most nfsv3.FirstPagePlus entries, "." and ".." among them; the replies
// after it, and READDIR's, as many as fit.
func TestListingFirstPagePlus(t *testing.T) {
	e := newEnv(t, 0)
	e.vol.MkdirAll(ctx, "media/big", 0o755)
	for i := range 300 {
		e.vol.WriteFile(ctx, fmt.Sprintf("media/big/f-%03d", i), nil, 0o644)
	}
	tgt := e.target()
	fh := lookup(t, tgt, "big")
	first := readdir(t, tgt, fh, true, 0, 0, 64<<10)
	if first.status != stOK || len(first.names) != nfsv3.FirstPagePlus || dots(first.names) != 2 || first.eof {
		t.Fatalf("first READDIRPLUS: status %d, %d entries (eof %v), want %d", first.status, len(first.names), first.eof, nfsv3.FirstPagePlus)
	}
	next := readdir(t, tgt, fh, true, first.cookies[len(first.cookies)-1], first.verifier, 64<<10)
	if next.status != stOK || len(next.names) <= nfsv3.FirstPagePlus {
		t.Errorf("second READDIRPLUS: status %d, %d entries", next.status, len(next.names))
	}
	if p := readdir(t, tgt, fh, false, 0, 0, 64<<10); p.status != stOK || len(p.names) <= nfsv3.FirstPagePlus {
		t.Errorf("first READDIR: status %d, %d entries", p.status, len(p.names))
	}
}

// page4 is one NFSv4 READDIR reply.
type page4 struct {
	names   []string
	cookies []uint64
	eof     bool
}

// readdir sends one NFSv4 READDIR of the folder fh from cookie, asking for
// at most count bytes and, with handles, the entries' types and handles,
// as Linux's client does for READDIRPLUS.
func (c *client4) readdir(fh []byte, cookie uint64, handles bool, count uint32) page4 {
	c.t.Helper()
	r := c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpReadDir)
		e.Uint64(cookie)
		e.Uint64(0)
		e.Uint32(count)
		e.Uint32(count)
		if handles {
			e.Uint32(1)
			e.Uint32(1<<nfsv4.AttrType | 1<<nfsv4.AttrFileHandle)
		} else {
			e.Uint32(0)
		}
	})
	c.ok(r, nfsv4.OpReadDir)
	r.D.Uint64() // the verifier
	var p page4
	for r.D.Bool() {
		p.cookies = append(p.cookies, r.D.Uint64())
		p.names = append(p.names, r.D.String(1024))
		for range r.D.Uint32() {
			r.D.Uint32() // the attributes' bitmap
		}
		r.D.Opaque(1024)
	}
	p.eof = r.D.Bool()
	if err := r.D.Err(); err != nil {
		c.t.Fatal(err)
	}
	return p
}

// listPages pages through the folder fh as a client does.
func (c *client4) listPages(fh []byte, handles bool, count uint32) (names []string, pages int) {
	c.t.Helper()
	cookie := uint64(0)
	for {
		p := c.readdir(fh, cookie, handles, count)
		pages++
		names = append(names, p.names...)
		if p.eof {
			return names, pages
		}
		if len(p.cookies) == 0 || p.cookies[len(p.cookies)-1] <= cookie {
			c.t.Fatalf("page %d: no further entries and not the end: %v", pages, p.cookies)
		}
		cookie = p.cookies[len(p.cookies)-1]
	}
}

// TestNFSv4ListingInPages: over NFSv4 too, a folder listed page by page
// gives every name once, in order of the entries' ids, from one read of
// it kept while the client pages through it: a change after the first
// page shows in the next listing; a listing no longer kept is read again
// and the client carries on; listings are kept apart by reader
// (ADR-0039).
func TestNFSv4ListingInPages(t *testing.T) {
	e := newEnv(t, 0)
	e.vol.MkdirAll(ctx, "media/big", 0o755)
	var want []string
	for i := range 1500 {
		name := fmt.Sprintf("f-%04d-%s", i, strings.Repeat("x", i%200))
		if err := e.vol.WriteFile(ctx, "media/big/"+name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		want = append(want, name) // made in order, so in order of id
	}
	c := e.v4client("one", 2)
	dir := c.fh("/media/big")
	for _, p := range []struct {
		handles bool
		count   uint32
	}{{false, 1024}, {false, 64 << 10}, {true, 4096}, {true, 64 << 10}} {
		names, pages := c.listPages(dir, p.handles, p.count)
		if !slices.Equal(names, want) {
			t.Fatalf("handles %v, %d bytes: %d names, want %d", p.handles, p.count, len(names), len(want))
		}
		if pages < 2 {
			t.Fatalf("handles %v, %d bytes: one page", p.handles, p.count)
		}
		t.Logf("handles %v, %d bytes: %d pages", p.handles, p.count, pages)
	}
	if e.kept() != 1 {
		t.Fatalf("%d listings kept", e.kept())
	}

	// A change after the first page: the listing goes on as it was, and the
	// next one shows it.
	first := c.readdir(dir, 0, true, 4096)
	e.vol.WriteFile(ctx, "media/big/new", nil, 0o644)
	for cookie := first.cookies[len(first.cookies)-1]; ; {
		p := c.readdir(dir, cookie, true, 64<<10)
		if slices.Contains(p.names, "new") {
			t.Fatal("a page after a change shows it")
		}
		if p.eof {
			break
		}
		cookie = p.cookies[len(p.cookies)-1]
	}
	if names, _ := c.listPages(dir, true, 64<<10); !slices.Contains(names, "new") {
		t.Fatal("a new listing does not show the change")
	}

	// A listing no longer kept is read again, and the client carries on
	// from its cookie.
	defer func(n int) { maxListings = n }(maxListings)
	maxListings = 1
	first = c.readdir(dir, 0, true, 4096)
	c.list("/media/sub") // pushes big's out
	p := c.readdir(dir, first.cookies[len(first.cookies)-1], true, 4096)
	if len(p.names) == 0 || slices.Contains(first.names, p.names[0]) || p.cookies[0] <= first.cookies[len(first.cookies)-1] {
		t.Fatalf("a page of a listing no longer kept: %v after %v", p.names, first.names)
	}

	// Listings are kept for whoever read them.
	maxListings = 64
	c.listPages(dir, true, 4096)
	n := e.kept()
	g := e.grant(true)
	g.Actor = vfs.Actor{User: 100001}
	e.hosts.set(g)
	c.listPages(dir, true, 4096)
	if e.kept() != n+1 {
		t.Fatalf("%d listings kept, want %d: another actor's was used", e.kept(), n+1)
	}
}
