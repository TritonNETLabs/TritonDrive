package nfs

import (
	"bytes"
	"testing"
	"time"

	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

const (
	procReadlink = 5
	stInval      = 22
	typeLink     = 5 // NF3LNK
	fsfLink      = 0x1
	fsfSymlink   = 0x2
)

// readlink sends one READLINK.
func readlink(t *testing.T, tgt *nfsc.Target, fh []byte) (uint32, string) {
	t.Helper()
	st, res := call(t, tgt, &struct {
		rpc.Header
		FH []byte
	}{header(procReadlink), fh})
	if st != stOK {
		return st, ""
	}
	var r struct {
		Attr   nfsc.PostOpAttr
		Target string
	}
	if err := xdr.Read(res, &r); err != nil {
		t.Fatal(err)
	}
	return st, r.Target
}

// TestSymlinks: NFS clients make and read symbolic links, and follow them
// themselves (ADR-0024).
func TestSymlinks(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/f", []byte("data"), 0o644)
	tgt := e.target()
	info, err := tgt.FSInfo()
	if err != nil {
		t.Fatal(err)
	}
	if info.Properties&fsfSymlink == 0 {
		t.Fatalf("FSINFO properties %#x: no symbolic links", info.Properties)
	}

	if err := tgt.Symlink("f", "sub/l"); err != nil {
		t.Fatal(err)
	}
	if err := tgt.Symlink("../../outside.txt", "out"); err != nil {
		t.Fatal(err)
	}
	if got, err := e.vol.Readlink(ctx, "media/sub/l"); err != nil || got != "f" {
		t.Fatalf("stored link = %q, %v", got, err)
	}
	fh := lookup(t, tgt, "sub/l")
	if st, a := getattr(t, tgt, fh); st != stOK || a.Type != typeLink || a.Filesize != 1 {
		t.Fatalf("link attributes: %d %+v", st, a)
	}
	if st, got := readlink(t, tgt, fh); st != stOK || got != "f" {
		t.Fatalf("READLINK = %d %q", st, got)
	}
	if st, got := readlink(t, tgt, lookup(t, tgt, "out")); st != stOK || got != "../../outside.txt" {
		t.Fatalf("READLINK of a link out = %d %q", st, got)
	}
	if st, _ := readlink(t, tgt, lookup(t, tgt, "f")); st != stInval {
		t.Fatalf("READLINK of a file = %d", st)
	}
	if err := tgt.Symlink("x", "sub/l"); err == nil {
		t.Fatal("a link over an entry")
	}
	if err := tgt.Remove("sub/l"); err != nil {
		t.Fatal(err)
	}
	if got, err := e.vol.ReadFile(ctx, "media/f"); err != nil || string(got) != "data" {
		t.Fatalf("after removing the link: %q, %v", got, err)
	}

	e.hosts.set(e.grant(false))
	ro := e.target()
	if err := ro.Symlink("f", "l2"); err == nil {
		t.Fatal("made a link in a read-only share")
	}
	if st, got := readlink(t, ro, lookup(t, ro, "out")); st != stOK || got != "../../outside.txt" {
		t.Fatalf("READLINK in a read-only share = %d %q", st, got)
	}
}

const (
	procLink = 15
	stXDev   = 18
)

// link sends one LINK.
func link(t *testing.T, tgt *nfsc.Target, file, dir []byte, name string) (uint32, *nfsc.Fattr) {
	t.Helper()
	st, res := call(t, tgt, &struct {
		rpc.Header
		File []byte
		Dir  []byte
		Name string
	}{header(procLink), file, dir, name})
	if st != stOK {
		return st, nil
	}
	var r struct {
		Attr nfsc.PostOpAttr
	}
	if err := xdr.Read(res, &r); err != nil {
		t.Fatal(err)
	}
	return st, &r.Attr.Attr
}

// TestHardLinks: LINK makes another name of a file, and its attributes say
// how many it has (ADR-0025).
func TestHardLinks(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/f", []byte("data"), 0o644)
	tgt := e.target()
	info, err := tgt.FSInfo()
	if err != nil {
		t.Fatal(err)
	}
	if info.Properties&fsfLink == 0 {
		t.Fatalf("FSINFO properties %#x: no hard links", info.Properties)
	}
	fh := lookup(t, tgt, "f")
	st, a := link(t, tgt, fh, lookup(t, tgt, "sub"), "g")
	if st != stOK || a.Nlink != 2 {
		t.Fatalf("LINK = %d, %+v", st, a)
	}
	if got := lookup(t, tgt, "sub/g"); !bytes.Equal(got, fh) {
		t.Fatal("the new name has another handle")
	}
	if st, a := getattr(t, tgt, fh); st != stOK || a.Nlink != 2 {
		t.Fatalf("GETATTR = %d, %+v", st, a)
	}
	if st, _ := link(t, tgt, fh, lookup(t, tgt, "sub"), "g"); st != stExist {
		t.Fatalf("LINK over a name = %d", st)
	}
	if err := tgt.Remove("f"); err != nil {
		t.Fatal(err)
	}
	if got, err := e.vol.ReadFile(ctx, "media/sub/g"); err != nil || string(got) != "data" {
		t.Fatalf("after removing the first name: %q, %v", got, err)
	}
	if st, a := getattr(t, tgt, fh); st != stOK || a.Nlink != 1 {
		t.Fatalf("the handle after removing a name = %d, %+v", st, a)
	}

	// Not across shares, though one volume holds both.
	e.vol.MkdirAll(ctx, "other", 0o755)
	e.hosts.set(e.grant(true), adapter.Grant{ID: 8, Share: "other", Volume: e.vol, Root: "/other", Writable: true})
	ot, err := e.mount("/other")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := link(t, tgt, fh, lookup(t, ot, "."), "g"); st != stXDev {
		t.Fatalf("LINK across shares = %d", st)
	}

	e.hosts.set(e.grant(false))
	ro := e.target()
	if st, _ := link(t, ro, lookup(t, ro, "sub/g"), lookup(t, ro, "sub"), "h"); st != stROFS {
		t.Fatalf("LINK in a read-only share = %d", st)
	}
}
