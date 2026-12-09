package sftp

import (
	"io"
	"os"
	"testing"

	"github.com/pkg/sftp"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// TestOwnersAndACLs: over SFTP, entries show their owners' ids, the ACLs
// decide what each user may do, and chown follows the volume's rules
// (ADR-0026).
func TestOwnersAndACLs(t *testing.T) {
	e := newEnv(t)
	e.dir.Revoke("alice")
	e.dir.Revoke("bob")
	e.dir.Grant("alice", adapter.Grant{Share: "docs", Volume: e.vol, Root: "/docs", Writable: true, Actor: vfs.Actor{User: 100001}})
	e.dir.Grant("bob", adapter.Grant{Share: "docs", Volume: e.vol, Root: "/docs", Writable: true, Actor: vfs.Actor{User: 100002, Groups: []int64{200001}}})
	sys := vfs.WithActor(ctx, vfs.System)
	if err := e.vol.SetACL(sys, "docs", &acl.ACL{Entries: []acl.Entry{
		{Kind: acl.User, ID: 100001, Mask: acl.All, Flags: acl.FileInherit | acl.DirInherit},
		{Kind: acl.Group, ID: 200001, Mask: acl.ReadExecute | acl.WriteOwner, Flags: acl.FileInherit | acl.DirInherit},
	}}); err != nil {
		t.Fatal(err)
	}
	alice, bob := e.client("alice", "pw-a"), e.client("bob", "pw-b")
	f, err := alice.Create("/docs/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("alice's"))
	f.Close()
	fi, err := bob.Stat("/docs/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*sftp.FileStat); st.UID != 100001 || st.GID != 0 || fi.Mode().Perm() != 0o700 {
		t.Errorf("a.txt = uid %d gid %d mode %o", st.UID, st.GID, fi.Mode().Perm())
	}
	r, err := bob.Open("/docs/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(r); string(b) != "alice's" {
		t.Errorf("bob reads %q", b)
	}
	r.Close()
	if _, err := bob.OpenFile("/docs/a.txt", os.O_WRONLY); err == nil {
		t.Error("bob opened a.txt for writing")
	}
	if _, err := bob.Create("/docs/b.txt"); err == nil {
		t.Error("bob made a file")
	}
	if err := bob.Remove("/docs/a.txt"); err == nil {
		t.Error("bob removed a.txt")
	}
	if err := bob.Chmod("/docs/a.txt", 0o777); err == nil {
		t.Error("bob changed a.txt's mode")
	}
	// Chown: bob may take a.txt (WriteOwner), not give it to anyone else.
	if err := bob.Chown("/docs/a.txt", 100003, 0); err == nil {
		t.Error("bob gave a.txt away")
	}
	if err := bob.Chown("/docs/a.txt", 100002, 200001); err != nil {
		t.Errorf("bob takes a.txt: %v", err)
	}
	if st, _ := e.vol.Stat(ctx, "docs/a.txt"); st.Owner != 100002 || st.Group != 200001 {
		t.Errorf("after bob took it: %+v", st)
	}
	// Alice keeps her rights, and chmod is accepted and changes nothing.
	if err := alice.Chmod("/docs/a.txt", 0o600); err != nil {
		t.Errorf("alice's chmod: %v", err)
	}
	// The mode is what the ACL amounts to: bob, the owner now, and staff
	// may read; nobody else.
	if fi, _ := alice.Stat("/docs/a.txt"); fi.Mode().Perm() != 0o550 {
		t.Errorf("mode after chmod = %o", fi.Mode().Perm())
	}
	if f, err := alice.OpenFile("/docs/a.txt", os.O_WRONLY|os.O_TRUNC); err != nil {
		t.Errorf("alice writes after bob took the file: %v", err)
	} else {
		f.Close()
	}
}
