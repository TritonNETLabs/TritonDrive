package nfs

import (
	"io"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5"
	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// TestOwnersAndACLs: NFS clients act as the user their network names
// (ADR-0026), whatever ids they send: entries with owners show them, ACCESS
// and every operation answer from the ACLs, and chown takes effect only
// for the user's own id and groups.
func TestOwnersAndACLs(t *testing.T) {
	e := newEnv(t, time.Minute)
	sys := vfs.WithActor(ctx, vfs.System)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.vol.Mkdir(sys, "media/d", 0o755))
	must(e.vol.Chown(sys, "media/d", 100001, 200001))
	must(e.vol.SetACL(sys, "media/d", &acl.ACL{Entries: []acl.Entry{
		{Kind: acl.User, ID: 100001, Mask: acl.All, Flags: acl.FileInherit | acl.DirInherit},
		{Kind: acl.Group, ID: 200001, Mask: acl.ReadExecute, Flags: acl.FileInherit | acl.DirInherit},
	}}))
	as := func(a vfs.Actor) *nfsc.Target {
		g := e.grant(true)
		g.Actor = a
		e.hosts.set(g)
		return e.target()
	}
	access := func(tgt *nfsc.Target, p string) uint32 {
		st, res := call(t, tgt, &struct {
			rpc.Header
			FH   []byte
			Mask uint32
		}{header(4), lookup(t, tgt, p), 0x3f})
		var r struct {
			Attr nfsc.PostOpAttr
			Mask uint32
		}
		if st != stOK {
			t.Fatalf("ACCESS %s: %d", p, st)
		}
		if err := xdr.Read(res, &r); err != nil {
			t.Fatal(err)
		}
		return r.Mask
	}

	// Alice: everything; what she makes is hers, in d's group.
	tgt := as(vfs.Actor{User: 100001})
	w, err := tgt.OpenFile("d/a.txt", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("alice's"))
	w.Close()
	if st, a := getattr(t, tgt, lookup(t, tgt, "d/a.txt")); st != stOK || a.UID != 100001 || a.GID != 200001 || a.Mode()&0o777 != 0o750 {
		t.Fatalf("a.txt's attributes = %+v (%v)", a, st)
	}
	if st, a := getattr(t, tgt, lookup(t, tgt, "/")); st != stOK || a.UID != 1000 {
		t.Fatalf("a folder without an owner shows the client's user: %+v", a)
	}
	if m := access(tgt, "d/a.txt"); m != 0x2f {
		t.Fatalf("alice's ACCESS on a.txt = %#x", m)
	}
	// Bob, in the group: reads, nothing else.
	tgt = as(vfs.Actor{User: 100002, Groups: []int64{200001}})
	if m := access(tgt, "d/a.txt"); m != 0x23 {
		t.Fatalf("bob's ACCESS on a.txt = %#x; want read, lookup, execute", m)
	}
	if m := access(tgt, "d"); m != 0x23 {
		t.Fatalf("bob's ACCESS on d = %#x", m)
	}
	// Alice's write left a.txt open for writing, shared by every client:
	// bob may not write through it.
	if st, _ := write(t, tgt, lookup(t, tgt, "d/a.txt"), 0, []byte("bob"), 2); st != stAcces {
		t.Errorf("bob writes through alice's open a.txt: %d", st)
	}
	r, err := tgt.Open("d/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(r); string(b) != "alice's" {
		t.Fatalf("bob reads %q", b)
	}
	r.Close()
	if _, err := tgt.OpenFile("d/b.txt", 0o644); err == nil {
		t.Error("bob made a file in d")
	}
	if err := tgt.Remove("d/a.txt"); err == nil {
		t.Error("bob removed a.txt")
	}
	if st, _ := write(t, tgt, lookup(t, tgt, "d/a.txt"), 0, []byte("bob"), 2); st != stAcces {
		t.Errorf("bob writes a.txt: %d", st)
	}
	// Nobody: not even reading.
	tgt = as(vfs.Actor{})
	if m := access(tgt, "d/a.txt"); m != 0x2 {
		t.Fatalf("nobody's ACCESS = %#x", m)
	}
	if r, err := tgt.Open("d/a.txt"); err == nil { // a lookup: the read is refused
		if b, err := io.ReadAll(r); err == nil {
			t.Errorf("nobody read a.txt: %q", b)
		}
	}
	// Chown: the clients' own ids change nothing; the user's own id does,
	// by the volume's rules.
	p, _ := e.vol.Permissions(sys, "media/d/a.txt")
	p.ACL.Entries = append(p.ACL.Entries, acl.Entry{Kind: acl.User, ID: 100002, Mask: acl.WriteOwner})
	must(e.vol.SetACL(sys, "media/d/a.txt", p.ACL))
	shareFS := func(a vfs.Actor) billy.Change {
		g := e.grant(true)
		g.Actor = a
		return (&handler{}).fs(ctx, g)
	}
	bob := shareFS(vfs.Actor{User: 100002, Groups: []int64{200001}})
	if err := bob.Lchown("d/a.txt", 1000, 1000); err != nil {
		t.Fatalf("a chown to the client's own ids: %v", err)
	}
	if st, _ := e.vol.Stat(ctx, "media/d/a.txt"); st.Owner != 100001 {
		t.Fatalf("owner after the client's chown = %d", st.Owner)
	}
	if err := bob.Lchown("d/a.txt", 100002, 200001); err != nil {
		t.Fatalf("bob takes a.txt: %v", err)
	}
	if st, _ := e.vol.Stat(ctx, "media/d/a.txt"); st.Owner != 100002 || st.Group != 200001 {
		t.Fatalf("after bob took it: %+v", st)
	}
	if err := shareFS(vfs.Actor{User: 100003}).Lchown("d", 100003, 0); err == nil {
		t.Error("carol took d without WriteOwner")
	}
}
