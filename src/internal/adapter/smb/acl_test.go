//go:build linux

package smb

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/acl"
)

const staffGID = 200001

// aclEnv gives alice and bob writable access to media, each acting as
// themselves, both in the group staff.
func aclEnv(t *testing.T) *env {
	return newEnv(t, func(e *env) {
		e.port = 445 // smbcacls has no other; no other test uses it
		media := adapter.Grant{ID: 1, Share: "media", Volume: e.vol, Root: "/media", Writable: true}
		a, b := media, media
		a.Actor = vfs.Actor{User: 100001, Groups: []int64{staffGID}}
		b.Actor = vfs.Actor{User: 100002, Groups: []int64{staffGID}}
		e.dir.grants = map[string][]adapter.Grant{"alice": {a}, "bob": {b}}
		e.dir.shares = map[string]map[string]bool{"media": {"alice": true, "bob": true}}
		e.dir.groups = []adapter.SMBGroup{{Name: "staff", GID: staffGID, Members: []string{"alice", "bob"}}}
	})
}

// cacls runs smbcacls on a file of the share, as a user.
func (e *env) cacls(user string, args ...string) (string, error) {
	a := append([]string{"//127.0.0.1/media", "-U", user + "%" + e.pw[user], "-m", "SMB3", "--client-protection=encrypt"}, args...)
	out, err := exec.Command("smbcacls", a...).CombinedOutput()
	return string(out), err
}

// sid is a user's SID as Samba gives it: the machine's domain and the
// user id's RID, 2 * uid + 1000.
func (e *env) sid(uid int64) string {
	e.t.Helper()
	out, err := e.cacls("alice", "--numeric", "hello.txt")
	if err != nil {
		e.t.Fatalf("smbcacls: %v\n%s", err, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "REVISION") {
			continue
		}
		if rest, ok := strings.CutPrefix(l, "OWNER:"); ok {
			return rest[:strings.LastIndex(rest, "-")] + fmt.Sprintf("-%d", 2*uid+1000)
		}
	}
	e.t.Fatalf("no owner in\n%s", out)
	return ""
}

// TestSMBACLs: Windows ACLs set over SMB are the volume's (ADR-0026): Samba
// enforces them, and so does the volume; files made over SMB inherit, with
// the marks Windows shows; owners can be taken.
func TestSMBACLs(t *testing.T) {
	e := aclEnv(t)
	e.vol.WriteFile(vfs.WithActor(ctx, vfs.System), "media/hello.txt", []byte("hello"), 0o644)
	alice, bob := e.sid(100001), e.sid(100002)
	staff := fmt.Sprintf("S-1-22-2-%d", staffGID)
	// Numeric throughout: Samba's name lookups may or may not answer
	// (samba-dcerpcd fails to start in some containers).
	if out, err := e.cacls("alice", "--numeric", "hello.txt"); err != nil || !strings.Contains(out, "ACL:S-1-1-0:0/0x0/0x001f01ff") {
		t.Fatalf("a file without an ACL: %v\n%s", err, out)
	}
	e.must("alice", "mkdir d")
	if out, err := e.cacls("alice", "d", "-S", "REVISION:1,OWNER:"+alice+",GROUP:"+staff+
		",ACL:"+alice+":ALLOWED/OI|CI/FULL,ACL:"+staff+":ALLOWED/OI|CI/READ"); err != nil {
		t.Fatalf("setting d's ACL: %v\n%s", err, out)
	}
	p, err := e.vol.Permissions(vfs.WithActor(ctx, vfs.System), "media/d")
	// Samba puts the entries in Windows' order: the group's first.
	if err != nil || p.Owner != 100001 || p.Group != staffGID || p.ACL == nil || len(p.ACL.Entries) != 2 ||
		!slices.Contains(p.ACL.Entries, acl.Entry{Kind: acl.User, ID: 100001, Mask: acl.All, Flags: acl.FileInherit | acl.DirInherit}) ||
		!slices.Contains(p.ACL.Entries, acl.Entry{Kind: acl.Group, ID: staffGID, Mask: acl.ReadExecute, Flags: acl.FileInherit | acl.DirInherit}) {
		t.Fatalf("the volume's ACL for d = %+v %+v, %v", p, p.ACL, err)
	}
	local := filepath.Join(t.TempDir(), "up.txt")
	os.WriteFile(local, []byte("data"), 0o644)
	e.must("alice", "put "+local+` d\new.txt`)
	// Made under d: the inherited entries, marked inherited.
	out, err := e.cacls("alice", "--numeric", `d\new.txt`)
	if err != nil || !strings.Contains(out, alice+":0/0x10/0x001f01ff") || !strings.Contains(out, staff+":0/0x10/0x001200a9") {
		t.Errorf("new.txt's ACL: %v\n%s", err, out)
	}
	if p, _ := e.vol.Permissions(vfs.WithActor(ctx, vfs.System), "media/d/new.txt"); p.Owner != 100001 || p.Group != staffGID ||
		len(p.ACL.Entries) != 2 || p.ACL.Entries[1].Flags != acl.Inherited {
		t.Errorf("the volume's new.txt = %+v", p)
	}
	// Bob, in staff, reads and may not write.
	back := filepath.Join(t.TempDir(), "back")
	if out, err := e.smbclient("bob", e.pw["bob"], "media", `get d\new.txt `+back); err != nil {
		t.Errorf("bob reads: %v\n%s", err, out)
	}
	for name, cmd := range map[string]string{
		"writes":  "put " + local + ` d\bob.txt`,
		"deletes": `rm d\new.txt`,
		"renames": `rename d\new.txt d\x.txt`,
	} {
		if out, _ := e.smbclient("bob", e.pw["bob"], "media", cmd); !strings.Contains(out, "NT_STATUS_ACCESS_DENIED") {
			t.Errorf("bob %s:\n%s", name, out)
		}
	}
	// A deny for bob.
	if out, err := e.cacls("alice", `d\new.txt`, "-a", "ACL:"+bob+":DENIED/0x0/READ"); err != nil {
		t.Fatalf("adding a deny: %v\n%s", err, out)
	}
	if out, _ := e.smbclient("bob", e.pw["bob"], "media", `get d\new.txt `+back); !strings.Contains(out, "NT_STATUS_ACCESS_DENIED") {
		t.Errorf("bob reads past a deny:\n%s", out)
	}
	// Taking ownership: refused, then allowed with WRITE_OWNER.
	if out, err := e.cacls("bob", `d\new.txt`, "-C", bob); err == nil {
		t.Errorf("bob took new.txt:\n%s", out)
	}
	if out, err := e.cacls("alice", `d\new.txt`, "-a", "ACL:"+bob+":ALLOWED/0x0/0x000a0089"); err != nil {
		t.Fatalf("letting bob take it: %v\n%s", err, out)
	}
	if out, err := e.cacls("bob", `d\new.txt`, "-C", bob); err != nil {
		t.Errorf("bob takes new.txt: %v\n%s", err, out)
	}
	if st, _ := e.vol.Stat(ctx, "media/d/new.txt"); st.Owner != 100002 {
		t.Errorf("owner = %d", st.Owner)
	}
	// Alice's entry stayed hers.
	if out, err := e.cacls("alice", "--numeric", `d\new.txt`); err != nil || !strings.Contains(out, alice+":0/0x10/0x001f01ff") {
		t.Errorf("after bob took it: %v\n%s", err, out)
	}
}
