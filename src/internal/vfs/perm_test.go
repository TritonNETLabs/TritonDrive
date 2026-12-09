package vfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

const (
	aliceID = 100001
	bobID   = 100002
	carolID = 100003
	staffID = 200001
)

var (
	asAlice  = WithActor(ctx, Actor{User: aliceID})
	asBob    = WithActor(ctx, Actor{User: bobID, Groups: []int64{staffID}})
	asCarol  = WithActor(ctx, Actor{User: carolID})
	asAdmin  = WithActor(ctx, Actor{User: 100009, System: true})
	asNobody = ctx
)

func allowE(k acl.Kind, id int64, m acl.Mask, f acl.Flags) acl.Entry {
	return acl.Entry{Kind: k, ID: id, Mask: m, Flags: f}
}

func denyE(k acl.Kind, id int64, m acl.Mask, f acl.Flags) acl.Entry {
	return acl.Entry{Deny: true, Kind: k, ID: id, Mask: m, Flags: f}
}

const tree = acl.FileInherit | acl.DirInherit

func denied(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("%s: %v; want permission denied", what, err)
	}
}

func ok(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: %v", what, err)
	}
}

// staffFolder makes /d, owned by alice in the staff group, with an ACL
// giving alice full control and staff read, passed on to everything below.
func staffFolder(t *testing.T) *Volume {
	t.Helper()
	x := newFixture(t)
	v := x.volume("v", 0)
	if err := v.Mkdir(asAdmin, "d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.Chown(asAdmin, "d", aliceID, staffID); err != nil {
		t.Fatal(err)
	}
	if err := v.SetACL(asAdmin, "d", &acl.ACL{Entries: []acl.Entry{
		allowE(acl.User, aliceID, acl.All, tree),
		allowE(acl.Group, staffID, acl.ReadExecute, tree),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile(asAlice, "d/a.txt", []byte("alice's"), 0o644); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestNoACL: without ACLs, everyone the share lets in may do anything, as
// before ACLs; new entries are owned by whoever made them.
func TestNoACL(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	ok(t, "mkdir", v.Mkdir(asCarol, "d", 0o755))
	ok(t, "write", v.WriteFile(asCarol, "d/f", []byte("x"), 0o644))
	ok(t, "write as nobody", v.WriteFile(asNobody, "d/g", []byte("y"), 0o644))
	ok(t, "rename", v.Rename(asBob, "d/f", "d/f2"))
	ok(t, "chmod", v.Chmod(asBob, "d/f2", 0o600))
	ok(t, "remove", v.Remove(asNobody, "d/g"))
	e, _ := v.Stat(ctx, "d/f2")
	if e.Owner != carolID || e.Group != 0 || e.HasACL || e.Mode.Perm() != 0o600 {
		t.Errorf("an entry without an ACL = %+v", e)
	}
	if p, err := v.Permissions(asBob, "d/f2"); err != nil || p.ACL != nil || p.Owner != carolID {
		t.Errorf("Permissions = %+v, %v", p, err)
	}
	if m, err := v.Access(asNobody, "d/f2"); err != nil || m != acl.All {
		t.Errorf("Access = %#x, %v", m, err)
	}
	if e, _ := v.Stat(ctx, "d"); e.Owner != carolID {
		t.Errorf("the folder's owner = %d", e.Owner)
	}
	ok(t, "a System actor's file", v.WriteFile(asAdmin, "admin.txt", nil, 0o644))
	if e, _ := v.Stat(ctx, "admin.txt"); e.Owner != 100009 {
		t.Errorf("an administrator's file is owned by %d", e.Owner)
	}
}

// TestACLChecks: the rights each operation needs.
func TestACLChecks(t *testing.T) {
	v := staffFolder(t)
	e, _ := v.Stat(ctx, "d/a.txt")
	if e.Owner != aliceID || e.Group != staffID || !e.HasACL {
		t.Fatalf("a.txt = %+v; want alice's, staff's, inherited", e)
	}
	// Staff read: list, open for reading, stat, attributes.
	if l, err := v.List(asBob, "d"); err != nil || len(l) != 1 {
		t.Errorf("bob lists d: %v, %v", l, err)
	}
	if b, err := v.ReadFile(asBob, "d/a.txt"); err != nil || string(b) != "alice's" {
		t.Errorf("bob reads: %q, %v", b, err)
	}
	if _, err := v.GetXattr(asBob, "d/a.txt", "user.none"); !errors.Is(err, ErrNoAttr) {
		t.Errorf("bob reads an attribute: %v", err)
	}
	// ... and nothing else.
	_, err := v.OpenFile(asBob, "d/a.txt", os.O_WRONLY, 0)
	denied(t, "bob writes", err)
	_, err = v.OpenFile(asBob, "d/a.txt", os.O_WRONLY|os.O_APPEND, 0)
	denied(t, "bob appends", err)
	_, err = v.OpenFile(asBob, "d/a.txt", os.O_RDWR, 0)
	denied(t, "bob opens for reading and writing", err)
	denied(t, "bob truncates", v.Truncate(asBob, "d/a.txt", 0))
	denied(t, "bob overwrites", v.WriteFile(asBob, "d/a.txt", []byte("bob's"), 0o644)) // O_TRUNC
	_, err = v.OpenFile(asBob, "d/a.txt", os.O_RDONLY|os.O_TRUNC, 0)
	denied(t, "bob opens for reading, truncating", err)
	denied(t, "bob makes a file", v.WriteFile(asBob, "d/b.txt", nil, 0o644))
	denied(t, "bob makes a folder", v.Mkdir(asBob, "d/sub", 0o755))
	denied(t, "bob makes folders", v.MkdirAll(asBob, "d/x/y", 0o755))
	denied(t, "bob makes a link", v.Symlink(asBob, "a.txt", "d/l"))
	denied(t, "bob removes", v.Remove(asBob, "d/a.txt"))
	denied(t, "bob removes all", v.RemoveAll(asBob, "d"))
	denied(t, "bob renames", v.Rename(asBob, "d/a.txt", "d/b.txt"))
	denied(t, "bob moves out", v.Rename(asBob, "d/a.txt", "a.txt"))
	denied(t, "bob links", v.Link(asBob, "d/a.txt", "a2.txt"))
	denied(t, "bob chmods", v.Chmod(asBob, "d/a.txt", 0o777))
	denied(t, "bob sets the time", v.Chtimes(asBob, "d/a.txt", e.ModTime))
	denied(t, "bob sets an attribute", v.SetXattr(asBob, "d/a.txt", "user.x", nil, XattrAny))
	denied(t, "bob sets DOS attributes", v.SetXattr(asBob, "d/a.txt", "user.DOSATTRIB", nil, XattrAny))
	denied(t, "bob writes a stream", v.SetXattr(asBob, "d/a.txt", "user.DosStream.x:$DATA", nil, XattrAny))
	denied(t, "bob removes an attribute", v.RemoveXattr(asBob, "d/a.txt", "user.x"))
	denied(t, "bob changes the ACL", v.SetACL(asBob, "d/a.txt", nil))
	// Carol, in no group, and nobody: nothing, but names can be looked up
	// (passing through folders is not checked, as on Windows).
	for name, as := range map[string]func() error{
		"carol lists":       func() error { _, err := v.List(asCarol, "d"); return err },
		"carol reads":       func() error { _, err := v.ReadFile(asCarol, "d/a.txt"); return err },
		"nobody reads":      func() error { _, err := v.ReadFile(asNobody, "d/a.txt"); return err },
		"carol reads ACL":   func() error { _, err := v.Permissions(asCarol, "d/a.txt"); return err },
		"carol's DOS flags": func() error { _, err := v.GetXattr(asCarol, "d/a.txt", "user.DOSATTRIB"); return err },
		"carol's stream":    func() error { _, err := v.GetXattr(asCarol, "d/a.txt", "user.DosStream.x:$DATA"); return err },
		"carol's attrs":     func() error { _, err := v.ListXattrs(asCarol, "d/a.txt"); return err },
	} {
		denied(t, name, as())
	}
	if _, err := v.Stat(asCarol, "d/a.txt"); err != nil {
		t.Errorf("carol stats: %v", err)
	}
	// Alice may do everything; the System actor too.
	ok(t, "alice writes", v.WriteFile(asAlice, "d/a.txt", []byte("v2"), 0o644))
	ok(t, "alice sets DOS attributes", v.SetXattr(asAlice, "d/a.txt", "user.DOSATTRIB", []byte("x"), XattrAny))
	ok(t, "the administrator lists", func() error { _, err := v.List(asAdmin, "d"); return err }())
	if m, err := v.Access(asBob, "d/a.txt"); err != nil || m&acl.ReadData == 0 || m&acl.WriteData != 0 {
		t.Errorf("Access for bob = %#x, %v", m, err)
	}
	// What the ACL amounts to shows as the mode, and chmod leaves it.
	if e, _ := v.Stat(ctx, "d/a.txt"); e.Mode.Perm() != 0o750 {
		t.Errorf("mode = %o; want alice rwx, staff r-x, others ---", e.Mode.Perm())
	}
	ok(t, "alice chmods", v.Chmod(asAlice, "d/a.txt", 0o600))
	if e, _ := v.Stat(ctx, "d/a.txt"); e.Mode.Perm() != 0o750 {
		t.Errorf("mode after chmod = %o; the ACL decides", e.Mode.Perm())
	}
}

// TestDenyAndOwner: a deny before an allow wins; the owner always may read
// and change the ACL.
func TestDenyAndOwner(t *testing.T) {
	v := staffFolder(t)
	p, err := v.Permissions(asAlice, "d/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	p.ACL.Entries = append([]acl.Entry{denyE(acl.User, bobID, acl.ReadData, 0)}, p.ACL.Entries...)
	ok(t, "alice adds a deny", v.SetACL(asAlice, "d/a.txt", p.ACL))
	_, err = v.ReadFile(asBob, "d/a.txt")
	denied(t, "bob reads after a deny", err)
	ok(t, "alice denies herself everything", v.SetACL(asAlice, "d/a.txt", &acl.ACL{Entries: []acl.Entry{denyE(acl.User, aliceID, acl.All, 0)}}))
	_, err = v.ReadFile(asAlice, "d/a.txt")
	denied(t, "alice reads", err)
	if _, err := v.Permissions(asAlice, "d/a.txt"); err != nil {
		t.Errorf("the owner reads the ACL: %v", err)
	}
	ok(t, "the owner puts it back", v.SetACL(asAlice, "d/a.txt", p.ACL))
	// An entry for the owner stays with the user it named.
	ok(t, "an owner entry", v.SetACL(asAlice, "d/a.txt", &acl.ACL{Entries: []acl.Entry{allowE(acl.Owner, 0, acl.All, 0)}}))
	if p, _ := v.Permissions(asAlice, "d/a.txt"); fmt.Sprint(p.ACL.Entries) != fmt.Sprint([]acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}) {
		t.Errorf("an owner entry was kept as %v", p.ACL.Entries)
	}
	denied(t, "a bad ACL", func() error {
		err := v.SetACL(asAlice, "d/a.txt", &acl.ACL{Entries: []acl.Entry{{Kind: 9}}})
		if errors.Is(err, acl.ErrInvalid) {
			return fs.ErrPermission
		}
		return err
	}())
}

// TestInheritance: new entries take their folder's inheritable entries;
// folders, files, links and MkdirAll's folders alike.
func TestInheritance(t *testing.T) {
	v := staffFolder(t)
	ok(t, "MkdirAll", v.MkdirAll(asAlice, "d/x/y", 0o755))
	ok(t, "link", v.Symlink(asAlice, "../a.txt", "d/x/l"))
	ok(t, "file", v.WriteFile(asAlice, "d/x/y/f", nil, 0o644))
	want := fmt.Sprint([]acl.Entry{
		allowE(acl.User, aliceID, acl.All, acl.Inherited),
		allowE(acl.Group, staffID, acl.ReadExecute, acl.Inherited),
	})
	for _, p := range []string{"d/a.txt", "d/x/l", "d/x/y/f"} {
		perm, err := v.Permissions(asAlice, p)
		if err != nil || perm.ACL == nil || fmt.Sprint(perm.ACL.Entries) != want || perm.Owner != aliceID || perm.Group != staffID {
			t.Errorf("%s = %+v, %v", p, perm, err)
		}
	}
	if perm, _ := v.Permissions(asAlice, "d/x/y"); len(perm.ACL.Entries) != 2 || perm.ACL.Entries[0].Flags != tree|acl.Inherited {
		t.Errorf("d/x/y = %+v", perm.ACL)
	}
	// Bob may delete the link only if the ACL lets him: links have one.
	denied(t, "bob removes the link", v.Remove(asBob, "d/x/l"))
	// A folder whose entries pass on nothing: the maker gets full control.
	ok(t, "e", v.Mkdir(asAdmin, "e", 0o755))
	ok(t, "e's ACL", v.SetACL(asAdmin, "e", &acl.ACL{Entries: []acl.Entry{allowE(acl.Everyone, 0, acl.All, 0)}}))
	ok(t, "carol's file", v.WriteFile(asCarol, "e/c", nil, 0o644))
	if p, _ := v.Permissions(asCarol, "e/c"); fmt.Sprint(p.ACL.Entries) != fmt.Sprint([]acl.Entry{allowE(acl.User, carolID, acl.All, 0)}) {
		t.Errorf("nothing to inherit = %v", p.ACL.Entries)
	}
}

// TestDeleteRights: Delete on the entry or DeleteChild on its folder; a
// tree goes only if everything in it may.
func TestDeleteRights(t *testing.T) {
	v := staffFolder(t)
	ok(t, "f", v.WriteFile(asAlice, "d/f", nil, 0o644))
	ok(t, "g", v.WriteFile(asAlice, "d/g", nil, 0o644))
	// Bob may delete f itself, and anything in d/sub.
	p, _ := v.Permissions(asAlice, "d/f")
	p.ACL.Entries = append(p.ACL.Entries, allowE(acl.User, bobID, acl.Delete, 0))
	ok(t, "f's ACL", v.SetACL(asAlice, "d/f", p.ACL))
	ok(t, "bob deletes f", v.Remove(asBob, "d/f"))
	denied(t, "bob deletes g", v.Remove(asBob, "d/g"))
	ok(t, "sub", v.Mkdir(asAlice, "d/sub", 0o755))
	ok(t, "sub/h", v.WriteFile(asAlice, "d/sub/h", nil, 0o644))
	p, _ = v.Permissions(asAlice, "d/sub")
	p.ACL.Entries = append(p.ACL.Entries, allowE(acl.User, bobID, acl.DeleteChild, 0))
	ok(t, "sub's ACL", v.SetACL(asAlice, "d/sub", p.ACL))
	ok(t, "bob deletes sub/h", v.Remove(asBob, "d/sub/h"))
	// A tree with one file bob may not delete stays whole.
	ok(t, "t/u/v", v.MkdirAll(asAlice, "d/t/u", 0o755))
	ok(t, "t/u/w", v.WriteFile(asAlice, "d/t/u/w", nil, 0o644))
	ok(t, "t's ACL", v.SetACLTree(asAlice, "d/t", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, bobID, acl.All, tree)}}))
	// u gives bob everything but deleting its contents (which would let
	// him delete w whatever w's ACL says, as on Windows); w, nothing.
	ok(t, "u's ACL", v.SetACL(asAlice, "d/t/u", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, bobID, acl.All&^acl.DeleteChild, 0)}}))
	ok(t, "w's ACL", v.SetACL(asAlice, "d/t/u/w", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	ok(t, "d gives bob delete-child", v.SetACL(asAlice, "d", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, tree), allowE(acl.User, bobID, acl.DeleteChild, 0)}}))
	denied(t, "bob removes the tree", v.RemoveAll(asBob, "d/t"))
	if _, err := v.Stat(ctx, "d/t/u/w"); err != nil {
		t.Errorf("a refused RemoveAll removed: %v", err)
	}
	ok(t, "w's ACL lets bob", v.SetACL(asAlice, "d/t/u/w", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, bobID, acl.Delete, 0)}}))
	ok(t, "bob removes the tree", v.RemoveAll(asBob, "d/t"))
}

// TestRenameAndLinkRights: moving needs deleting the old name and adding to
// the new folder; replacing, deleting what is replaced; a hard link, adding
// and writing the file's attributes.
func TestRenameAndLinkRights(t *testing.T) {
	v := staffFolder(t)
	ok(t, "open", v.Mkdir(asAdmin, "open", 0o755))
	ok(t, "bob's folder", v.Mkdir(asAdmin, "bobs", 0o755))
	ok(t, "bobs' ACL", v.SetACL(asAdmin, "bobs", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, bobID, acl.All, tree)}}))
	ok(t, "bob's file", v.WriteFile(asBob, "bobs/f", nil, 0o644))
	denied(t, "bob moves into d", v.Rename(asBob, "bobs/f", "d/f"))
	ok(t, "bob moves within his folder", v.Rename(asBob, "bobs/f", "bobs/g"))
	ok(t, "bob moves out to an open folder", v.Rename(asBob, "bobs/g", "open/g"))
	ok(t, "alice's file in bob's folder", v.WriteFile(asAdmin, "bobs/keep", nil, 0o644))
	ok(t, "keep's ACL", v.SetACL(asAdmin, "bobs/keep", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	ok(t, "bobs: no delete-child", v.SetACL(asAdmin, "bobs", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, bobID, acl.All&^acl.DeleteChild, tree)}}))
	ok(t, "bob's new", v.WriteFile(asBob, "bobs/new", nil, 0o644))
	denied(t, "bob replaces a file he may not delete", v.Rename(asBob, "bobs/new", "bobs/keep"))
	denied(t, "bob links alice's file", v.Link(asBob, "d/a.txt", "bobs/a"))
	ok(t, "bob links his own", v.Link(asBob, "bobs/new", "bobs/new2"))
	denied(t, "bob links into d", v.Link(asBob, "bobs/new", "d/new"))
}

// TestChown: taking ownership with WriteOwner; giving files away and
// groups one is not in are refused; the System actor may do anything.
func TestChown(t *testing.T) {
	v := staffFolder(t)
	denied(t, "bob takes a.txt", v.Chown(asBob, "d/a.txt", bobID, staffID))
	p, _ := v.Permissions(asAlice, "d/a.txt")
	p.ACL.Entries = append(p.ACL.Entries, allowE(acl.User, bobID, acl.WriteOwner, 0))
	ok(t, "alice lets bob take it", v.SetACL(asAlice, "d/a.txt", p.ACL))
	denied(t, "bob gives it to carol", v.Chown(asBob, "d/a.txt", carolID, staffID))
	ok(t, "bob takes it", v.Chown(asBob, "d/a.txt", bobID, staffID))
	if e, _ := v.Stat(ctx, "d/a.txt"); e.Owner != bobID {
		t.Errorf("owner = %d", e.Owner)
	}
	// Alice keeps her rights: they were an entry for her, not the owner's.
	ok(t, "alice still writes", v.WriteFile(asAlice, "d/a.txt", []byte("x"), 0o644))
	denied(t, "bob moves it to a group he is not in", v.Chown(asBob, "d/a.txt", bobID, 200009))
	ok(t, "nothing changed is allowed to anyone", v.Chown(asCarol, "d/a.txt", bobID, staffID))
	ok(t, "alice gives d to carol, as the system", v.Chown(asAdmin, "d", carolID, 0))
	denied(t, "alice gives her own file away", v.Chown(asAlice, "d/a.txt", carolID, staffID))
	denied(t, "nobody takes anything", v.Chown(asNobody, "d/a.txt", 0, staffID))
}

// TestSetACLTree: a folder's ACL passed down, replacing what was below.
func TestSetACLTree(t *testing.T) {
	v := staffFolder(t)
	ok(t, "x/y", v.MkdirAll(asAlice, "d/x/y", 0o755))
	ok(t, "x/y/f", v.WriteFile(asAlice, "d/x/y/f", nil, 0o644))
	ok(t, "f's own ACL", v.SetACL(asAlice, "d/x/y/f", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	ok(t, "tree", v.SetACLTree(asAlice, "d", &acl.ACL{Flags: acl.AutoInherited, Entries: []acl.Entry{
		allowE(acl.User, aliceID, acl.All, tree), allowE(acl.User, carolID, acl.Read, acl.FileInherit),
	}}))
	if b, err := v.ReadFile(asCarol, "d/x/y/f"); err != nil || b == nil && err != nil {
		t.Errorf("carol reads after the tree change: %v", err)
	}
	if _, err := v.ReadFile(asBob, "d/x/y/f"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("bob's old right survived: %v", err)
	}
	p, _ := v.Permissions(asAlice, "d/x/y/f")
	if p.ACL.Flags != acl.AutoInherited || len(p.ACL.Entries) != 2 || p.ACL.Entries[1].Flags != acl.Inherited {
		t.Errorf("f after the tree change = %+v", p.ACL)
	}
	denied(t, "bob changes the tree", v.SetACLTree(asBob, "d", nil))
}

// TestACLsInSnapshots: a snapshot is read with the ACLs it had.
func TestACLsInSnapshots(t *testing.T) {
	v := staffFolder(t)
	s, err := v.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "bob loses read", v.SetACL(asAlice, "d/a.txt", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	_, err = v.ReadFile(asBob, "d/a.txt")
	denied(t, "bob reads now", err)
	snap, err := v.Snapshot(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := snap.ReadFile(asBob, "d/a.txt"); err != nil || string(b) != "alice's" {
		t.Errorf("bob reads the snapshot: %q, %v", b, err)
	}
	_, err = snap.ReadFile(asCarol, "d/a.txt")
	denied(t, "carol reads the snapshot", err)
	_, err = snap.List(asCarol, "d")
	denied(t, "carol lists the snapshot", err)
	if _, err := v.Restore(asAlice, s.ID, "d", false); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a user restores: %v", err)
	}
}
