//go:build linux

package fuse

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// asSystem acts as the server, in the tests' own changes.
var asSystem = vfs.WithActor(ctx, vfs.System)

// aclEnv gives alice and bob writable grants acting as themselves, and
// makes media/d alice's, with full control for her and read for bob,
// passed on to everything below.
func aclEnv(t *testing.T) *env {
	e := newEnv(t)
	for user, uid := range map[string]int64{"alice": alice, "bob": bob} {
		g := e.grant(true)
		g.Actor = vfs.Actor{User: uid}
		e.users.set(user, g)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.vol.Mkdir(asSystem, "media/d", 0o755))
	must(e.vol.Chown(asSystem, "media/d", alice, 0))
	must(e.vol.SetACL(asSystem, "media/d", &acl.ACL{Entries: []acl.Entry{
		{Kind: acl.User, ID: alice, Mask: acl.All, Flags: acl.FileInherit | acl.DirInherit},
		{Kind: acl.User, ID: bob, Mask: acl.ReadExecute, Flags: acl.FileInherit | acl.DirInherit},
	}}))
	return e
}

// TestOwnersAndACLs: through the mount, entries show their owners, and the
// ACLs decide who may do what, for the user each request comes from
// (ADR-0026).
func TestOwnersAndACLs(t *testing.T) {
	e := aclEnv(t)
	e.must(alice, "echo alice > media/d/a && mkdir media/d/sub")
	if got := e.must(alice, "stat -c '%u %g %a' media/d media/d/a media/hello.txt"); got != fmt.Sprintf("%d 65534 777\n%d 65534 666\n65534 65534 666", alice, alice) {
		t.Errorf("owners = %q", got)
	}
	if got := e.must(bob, "cat media/d/a && ls media/d"); got != "alice\na\nsub" {
		t.Errorf("bob reads = %q", got)
	}
	e.refused(bob, "echo bob > media/d/b", "Permission denied")
	// access(2) answers from the ACL: test -r yes, test -w no.
	if got := e.must(bob, "test -r media/d/a && echo r; test -w media/d/a || echo not-w; test -w media/d || echo not-w-dir"); got != "r\nnot-w\nnot-w-dir" {
		t.Errorf("access(2) for bob = %q", got)
	}
	e.refused(bob, "echo bob >> media/d/a", "Permission denied")
	e.refused(bob, "rm media/d/a", "Permission denied")
	e.refused(bob, "mv media/d/a media/d/b", "Permission denied")
	e.refused(bob, "touch media/d/a", "Permission denied")
	e.refused(bob, "ln media/d/a media/a2", "Permission denied")
	if p, err := e.vol.Permissions(asSystem, "media/d/a"); err != nil || p.Owner != alice || len(p.ACL.Entries) != 2 || p.ACL.Entries[0].Flags != acl.Inherited {
		t.Errorf("alice's new file = %+v, %v", p, err)
	}
	// Samba's ACL attribute, read and written through the mount.
	out := e.must(alice, "getfattr -e hex -n user.tritondrive.acl media/d/a")
	_, hx, _ := strings.Cut(out, "=0x")
	b, _ := hex.DecodeString(strings.TrimSpace(hx))
	got, err := acl.FromSamba(b)
	if err != nil || len(got.Entries) != 2 || got.Entries[1].ID != bob || got.Entries[1].Flags != acl.Inherited {
		t.Fatalf("the ACL attribute = %+v, %v (%q)", got, err, out)
	}
	if strings.Contains(e.must(alice, "getfattr -d -m - media/d/a"), "tritondrive") {
		t.Error("the ACL attribute is listed")
	}
	e.refused(alice, "getfattr -n user.tritondrive.acl media/hello.txt", "No such attribute")
	deny := acl.Samba(&acl.ACL{Entries: []acl.Entry{{Deny: true, Kind: acl.User, ID: bob, Mask: acl.ReadData}, got.Entries[0], got.Entries[1]}})
	set := "setfattr -n user.tritondrive.acl -v 0x" + hex.EncodeToString(deny) + " media/d/a"
	e.refused(bob, set, "Permission denied")
	e.must(alice, set)
	e.refused(bob, "cat media/d/a", "Permission denied")
	// Ownership: bob may not take the file; with WriteOwner he may, and
	// only for himself.
	e.refused(bob, fmt.Sprintf("chown %d media/d/sub", bob), "Permission denied")
	p, _ := e.vol.Permissions(asSystem, "media/d/sub")
	p.ACL.Entries = append(p.ACL.Entries, acl.Entry{Kind: acl.User, ID: bob, Mask: acl.WriteOwner})
	if err := e.vol.SetACL(asSystem, "media/d/sub", p.ACL); err != nil {
		t.Fatal(err)
	}
	e.refused(bob, fmt.Sprintf("chown %d media/d/sub", alice+5), "Permission denied")
	e.must(bob, fmt.Sprintf("chown %d media/d/sub", bob))
	if st, _ := e.vol.Stat(ctx, "media/d/sub"); st.Owner != bob {
		t.Errorf("owner after chown = %d", st.Owner)
	}
	// A group change to the caller's own Unix group (Samba makes one when
	// it makes a file) changes nothing.
	e.must(alice, "chgrp 100000 media/d/a")
	if st, _ := e.vol.Stat(ctx, "media/d/a"); st.Group != 0 {
		t.Errorf("group after chgrp to the caller's own = %d", st.Group)
	}
	// The attribute is not a stored one, by any other way in.
	if err := e.vol.SetXattr(asSystem, "media/d/a", acl.SambaAttr, []byte("x"), vfs.XattrAny); err == nil {
		t.Error("the volume stored the ACL attribute as an attribute")
	}
}
