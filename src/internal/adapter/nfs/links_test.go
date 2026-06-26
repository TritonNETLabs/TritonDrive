package nfs

import (
	"testing"
	"time"

	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"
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
// themselves; there are no hard links (ADR-0024).
func TestSymlinks(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/f", []byte("data"), 0o644)
	tgt := e.target()
	info, err := tgt.FSInfo()
	if err != nil {
		t.Fatal(err)
	}
	if info.Properties&fsfSymlink == 0 || info.Properties&fsfLink != 0 {
		t.Fatalf("FSINFO properties %#x: want symbolic links and no hard ones", info.Properties)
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
