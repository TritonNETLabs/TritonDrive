package vfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// TestFolderAnswersAsTheVolume: a Folder answers lookups and attribute
// reads as Stat, GetXattr and ListXattrs do, for each reader -- whatever
// the ACLs let them do.
func TestFolderAnswersAsTheVolume(t *testing.T) {
	v := staffFolder(t) // /d: alice full control, staff (bob) read
	ok(t, "b.txt", v.WriteFile(asAlice, "d/b.txt", []byte("b"), 0o644))
	for name, val := range map[string]string{"user.DOSATTRIB": "dos", "user.DosStream.x:$DATA": "stream", "user.other": "other"} {
		ok(t, name, v.SetXattr(asAlice, "d/b.txt", name, []byte(val), XattrAny))
	}
	ok(t, "private", v.WriteFile(asAlice, "d/private", nil, 0o600))
	ok(t, "private's ACL", v.SetACL(asAlice, "d/private", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	ok(t, "private's attribute", v.SetXattr(asAlice, "d/private", "user.DOSATTRIB", []byte("p"), XattrAny))
	ok(t, "listable", v.WriteFile(asAlice, "d/listable", nil, 0o600))
	ok(t, "listable's ACL", v.SetACL(asAlice, "d/listable", &acl.ACL{Entries: []acl.Entry{
		allowE(acl.User, aliceID, acl.All, 0), allowE(acl.User, bobID, acl.ReadAttributes|acl.ReadNamedAttrs, 0)}}))
	ok(t, "sub", v.Mkdir(asAlice, "d/sub", 0o755))
	ok(t, "link", v.Symlink(asAlice, "b.txt", "d/link"))
	attrs := []string{"user.DOSATTRIB", "user.DosStream.x:$DATA", "user.other", "user.missing", "user.tritondrive.acl", "security.selinux", "user."}

	for who, as := range map[string]context.Context{"alice": asAlice, "bob": asBob, "carol": asCarol, "admin": asAdmin, "nobody": asNobody} {
		f, ferr := v.ReadFolder(as, "d")
		list, lerr := v.List(as, "d")
		if fmt.Sprint(ferr) != fmt.Sprint(lerr) {
			t.Fatalf("%s: ReadFolder fails with %v, List with %v", who, ferr, lerr)
		}
		if ferr != nil {
			continue
		}
		if fmt.Sprint(f.Entries()) != fmt.Sprint(list) {
			t.Fatalf("%s: entries\n%v\nList\n%v", who, f.Entries(), list)
		}
		// Names as the kernel asks them: never "." or "..".
		for _, name := range []string{"a.txt", "b.txt", "private", "listable", "sub", "link", "nope"} {
			e, found := f.Lookup(name)
			st, serr := v.Stat(as, "d/"+name)
			if found != (serr == nil) || (found && fmt.Sprint(e) != fmt.Sprint(st)) {
				t.Errorf("%s: Lookup(%q) = %v, %v; Stat = %v, %v", who, name, e, found, st, serr)
			}
		}
		for _, e := range list {
			if !f.Holds(e.ID) {
				t.Errorf("%s: the folder does not hold %s", who, e.Name)
			}
			for _, a := range attrs {
				val, held, err := f.GetXattr(e.ID, a)
				want, werr := v.GetXattr(as, "d/"+e.Name, a)
				if !held || string(val) != string(want) || fmt.Sprint(inner(err)) != fmt.Sprint(inner(werr)) {
					t.Errorf("%s: %s's %s = %q, %v, %v; GetXattr = %q, %v", who, e.Name, a, val, held, err, want, werr)
				}
			}
			names, held, err := f.ListXattrs(e.ID)
			want, werr := v.ListXattrs(as, "d/"+e.Name)
			if !held || !slices.Equal(names, want) || fmt.Sprint(inner(err)) != fmt.Sprint(inner(werr)) {
				t.Errorf("%s: %s's attributes = %v, %v, %v; ListXattrs = %v, %v", who, e.Name, names, held, err, want, werr)
			}
		}
		if f.Holds(f.ID()) || f.Holds(0) {
			t.Errorf("%s: the folder holds itself", who)
		}
		if _, held, _ := f.GetXattr(f.ID(), "user.other"); held {
			t.Errorf("%s: an attribute of an inode the folder does not hold", who)
		}
	}
	// Who may not read an attribute is told so, as by GetXattr.
	f, err := v.ReadFolder(asBob, "d")
	if err != nil {
		t.Fatal(err)
	}
	private, _ := f.Lookup("private")
	if _, _, err := f.GetXattr(private.ID, "user.DOSATTRIB"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("bob reads private's attribute: %v", err)
	}
	listable, _ := f.Lookup("listable")
	if _, _, err := f.GetXattr(listable.ID, "user.DosStream.x:$DATA"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("bob reads a stream without the right to read data: %v", err)
	}
	// A file is no folder.
	if _, err := v.ReadFolder(asAlice, "d/a.txt"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("a file as a folder: %v", err)
	}
}

// inner is the error inside a path error: the paths a refusal names can be
// written differently.
func inner(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// TestFolderSpoiled: every change to a folder's entries, to the folder or
// to a folder above it spoils it; changes elsewhere do not.
func TestFolderSpoiled(t *testing.T) {
	v := staffFolder(t)
	for _, p := range []string{"d/sub", "d/sub/e", "other"} {
		ok(t, p, v.MkdirAll(asAdmin, p, 0o755))
	}
	for _, p := range []string{"d/sub/f.txt", "other/g.txt"} {
		ok(t, p, v.WriteFile(asAdmin, p, []byte("x"), 0o644))
	}
	f, err := v.ReadFolder(asAdmin, "d/sub")
	if err != nil {
		t.Fatal(err)
	}
	var told []Change
	stop := v.fs.Watch(func(c Change) { told = append(told, c) })
	defer stop()
	check := func(what string, spoils bool, do func() error) {
		t.Helper()
		told = nil
		if err := do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if len(told) == 0 {
			t.Fatalf("%s: no change told", what)
		}
		spoiled := slices.ContainsFunc(told, f.Spoiled)
		if spoiled != spoils {
			t.Errorf("%s: spoiled %v, want %v (%+v)", what, spoiled, spoils, told)
		}
	}
	// Elsewhere.
	check("a file made in another folder", false, func() error { return v.WriteFile(asAdmin, "other/h.txt", nil, 0o644) })
	check("an attribute set in another folder", false, func() error {
		return v.SetXattr(asAdmin, "other/g.txt", "user.x", []byte("1"), XattrAny)
	})
	check("an entry of a folder below", false, func() error { return v.WriteFile(asAdmin, "d/sub/e/x", nil, 0o644) })
	// The folder's entries.
	check("a file made", true, func() error { return v.WriteFile(asAdmin, "d/sub/new.txt", nil, 0o644) })
	check("a file written", true, func() error { return v.WriteFile(asAdmin, "d/sub/f.txt", []byte("longer"), 0o644) })
	check("an attribute set", true, func() error {
		return v.SetXattr(asAdmin, "d/sub/f.txt", "user.DOSATTRIB", []byte("1"), XattrAny)
	})
	check("an attribute removed", true, func() error { return v.RemoveXattr(asAdmin, "d/sub/f.txt", "user.DOSATTRIB") })
	check("a time changed", true, func() error { return v.Chtimes(asAdmin, "d/sub/f.txt", time.Unix(1, 0)) })
	check("an owner changed", true, func() error { return v.Chown(asAdmin, "d/sub/f.txt", bobID, staffID) })
	check("an ACL changed", true, func() error {
		return v.SetACL(asAdmin, "d/sub/f.txt", &acl.ACL{Entries: []acl.Entry{allowE(acl.Everyone, 0, acl.All, 0)}})
	})
	check("a file renamed in it", true, func() error { return v.Rename(asAdmin, "d/sub/new.txt", "d/sub/newer.txt") })
	check("a file moved out", true, func() error { return v.Rename(asAdmin, "d/sub/newer.txt", "other/newer.txt") })
	check("a file moved in", true, func() error { return v.Rename(asAdmin, "other/newer.txt", "d/sub/newer.txt") })
	check("a file linked in", true, func() error { return v.Link(asAdmin, "other/g.txt", "d/sub/g.txt") })
	check("a file removed", true, func() error { return v.Remove(asAdmin, "d/sub/newer.txt") })
	// The folder, and those above it.
	check("its ACL changed", true, func() error {
		return v.SetACL(asAdmin, "d/sub", &acl.ACL{Entries: []acl.Entry{allowE(acl.Everyone, 0, acl.All, 0)}})
	})
	check("it is renamed", true, func() error { return v.Rename(asAdmin, "d/sub", "d/sub2") })
	check("a folder above is renamed", true, func() error { return v.Rename(asAdmin, "d", "d2") })
	check("a folder above is moved", true, func() error { return v.Rename(asAdmin, "d2", "other/d2") })
}
