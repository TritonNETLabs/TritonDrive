package vfs

import (
	"bytes"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// TestVersionPaths: the versions area mirrors the volume's folders, a
// letter before each name, so a name that was a file and is a folder now
// keeps both.
func TestVersionPaths(t *testing.T) {
	for p, want := range map[string]string{
		"/a.txt":       "/va.txt",
		"docs/a.txt":   "/ddocs/va.txt",
		"/docs/x/a":    "/ddocs/dx/va",
		"/docs/x/a/b/": "/ddocs/dx/da/vb",
	} {
		if got := VersionsOf(p); got != want {
			t.Errorf("VersionsOf(%q) = %q, want %q", p, got, want)
		}
	}
	if got := VersionsUnder("/docs/x"); got != "/ddocs/dx" {
		t.Errorf("VersionsUnder = %q", got)
	}
	if got := VersionsUnder("/"); got != "/" {
		t.Errorf("VersionsUnder(/) = %q", got)
	}
	for name, want := range map[string][2]any{"dx": {"x", false}, "va.txt": {"a.txt", true}} {
		orig, file, ok := MirroredName(name)
		if !ok || orig != want[0] || file != want[1] {
			t.Errorf("MirroredName(%q) = %q, %v, %v", name, orig, file, ok)
		}
	}
	if _, _, ok := MirroredName("x1"); ok {
		t.Error("a name the area doesn't make")
	}
}

// TestKeepVersion: a kept version shares the file's blocks, keeps its
// owner, ACL, times and attributes, counts towards the quota and stays as
// it was when the file changes; placed back, it replaces the file. The
// area is hidden.
func TestKeepVersion(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(asAdmin, "d", 0o777)
	ok(t, "a file", v.WriteFile(asAlice, "d/a.txt", pattern(300, 1), 0o640))
	ok(t, "its ACL", v.SetACL(asAlice, "d/a.txt", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	ok(t, "its attribute", v.SetXattr(asAlice, "d/a.txt", "user.tag", []byte("blue"), XattrAny))
	orig, _ := v.Stat(ctx, "d/a.txt")
	x.clock.advance(time.Hour)
	puts, before := x.store.putCount(), used(t, v)

	dir := VersionsOf("d/a.txt")
	ok(t, "keep", v.KeepVersion(asCarol, "d/a.txt", dir, "v1"))
	if n := x.store.putCount() - puts; n != 0 {
		t.Errorf("keeping a version stored %d blocks", n)
	}
	if u := used(t, v); u != before+300 {
		t.Errorf("used %d, was %d: the version counts once", u, before)
	}
	area, err := v.Versions(asAdmin)
	if err != nil {
		t.Fatal(err)
	}
	kept := dir + "/v1"
	e, err := area.Stat(asAdmin, kept)
	if err != nil || e.ID == orig.ID || e.Owner != aliceID || e.Mode != orig.Mode || !e.ModTime.Equal(orig.ModTime) {
		t.Fatalf("the version = %+v, %v; the file %+v", e, err, orig)
	}
	if b, err := area.GetXattr(asAdmin, kept, "user.tag"); err != nil || string(b) != "blue" {
		t.Errorf("the version's attribute = %q, %v", b, err)
	}
	// Read with the file's rights: alice may, bob may not.
	if b, err := area.ReadFile(asAlice, kept); err != nil || !bytes.Equal(b, pattern(300, 1)) {
		t.Errorf("alice reads the version: %d bytes, %v", len(b), err)
	}
	_, err = area.ReadFile(asBob, kept)
	denied(t, "bob reads alice's version", err)

	// The file changes; the version doesn't.
	ok(t, "a change", v.WriteFile(asAlice, "d/a.txt", pattern(100, 2), 0o640))
	if b, _ := area.ReadFile(asAlice, kept); !bytes.Equal(b, pattern(300, 1)) {
		t.Error("the version changed with the file")
	}
	// Kept again under the same name: replaced.
	ok(t, "keep again", v.KeepVersion(asAdmin, "d/a.txt", dir, "v1"))
	if b, _ := area.ReadFile(asAlice, kept); !bytes.Equal(b, pattern(100, 2)) {
		t.Error("a version kept again under its name")
	}

	// Hidden from the volume.
	if _, err := v.Stat(asAdmin, "/"+VersionArea); !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
		t.Errorf("the area by path: %v", err)
	}
	es, _ := v.List(asAdmin, "/")
	for _, e := range es {
		if e.Name == VersionArea {
			t.Error("the area is listed")
		}
	}
	if !InArea("/" + VersionArea + "/x") {
		t.Error("InArea")
	}

	// Placed back, the version replaces the file, which then goes, and
	// keeps its owner and ACL whoever places it.
	ok(t, "keep v2", v.KeepVersion(asAdmin, "d/a.txt", dir, "v2"))
	ok(t, "change", v.WriteFile(asAlice, "d/a.txt", pattern(50, 3), 0o640))
	ok(t, "place v2 back", v.PlaceVersion(asAdmin, dir+"/v2", "d/a.txt", false))
	if b, err := v.ReadFile(asAlice, "d/a.txt"); err != nil || !bytes.Equal(b, pattern(100, 2)) {
		t.Errorf("placed back: %d bytes, %v", len(b), err)
	}
	if perm, err := v.Permissions(asAdmin, "d/a.txt"); err != nil || perm.Owner != aliceID || perm.ACL == nil || len(perm.ACL.Entries) != 1 {
		t.Errorf("placed back = %+v, %v; want alice's, with her ACL", perm, err)
	}
	if _, err := area.Stat(asAdmin, dir+"/v2"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the placed version stayed in the area: %v", err)
	}
	if err := v.PlaceVersion(asAdmin, dir+"/v1", "d/a.txt", true); !errors.Is(err, fs.ErrExist) {
		t.Errorf("placed over a file, exclusive: %v", err)
	}

	// Removing a version takes the right to delete its file: bob has
	// none; carol may delete in d. The area's folders it empties go.
	ok(t, "carol's rights", v.SetACL(asAdmin, "d", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, carolID, acl.DeleteChild, 0)}}))
	denied(t, "bob removes v1", v.RemoveVersion(asBob, dir+"/v1", "d/a.txt"))
	ok(t, "carol removes v1", v.RemoveVersion(asCarol, dir+"/v1", "d/a.txt"))
	if _, err := area.Stat(asAdmin, "/dd"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the emptied folders stayed: %v", err)
	}
	if err := v.RemoveVersion(asAdmin, dir+"/v1", "d/a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("removed again: %v", err)
	}

	// A folder is no version; a name too long for the area is refused.
	if err := v.KeepVersion(asAdmin, "d", "/dd", "x"); !errors.Is(err, ErrIsDir) {
		t.Errorf("a folder: %v", err)
	}
	if err := v.KeepVersion(asAdmin, "missing", "/vmissing", "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
}

// TestKeptVersionsSurviveTheFile: versions stay when the file is deleted,
// and a name that was a file and then a folder keeps both.
func TestKeptVersionsSurviveTheFile(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	if a, err := v.KeptVersions(asAdmin); err != nil || a != nil {
		t.Fatalf("before any: %v, %v", a, err)
	}
	ok(t, "a", v.WriteFile(asAdmin, "a", []byte("file a"), 0o644))
	ok(t, "keep a", v.KeepVersion(asAdmin, "a", VersionsOf("a"), "v1"))
	ok(t, "remove a", v.Remove(asAdmin, "a"))
	ok(t, "a folder a", v.MkdirAll(asAdmin, "a", 0o755))
	ok(t, "a/b", v.WriteFile(asAdmin, "a/b", []byte("file b"), 0o644))
	ok(t, "keep a/b", v.KeepVersion(asAdmin, "a/b", VersionsOf("a/b"), "v1"))
	area, err := v.KeptVersions(asAdmin)
	if err != nil || area == nil {
		t.Fatal(err)
	}
	if b, err := area.ReadFile(asAdmin, VersionsOf("a")+"/v1"); err != nil || string(b) != "file a" {
		t.Errorf("a's version = %q, %v", b, err)
	}
	if b, err := area.ReadFile(asAdmin, VersionsOf("a/b")+"/v1"); err != nil || string(b) != "file b" {
		t.Errorf("a/b's version = %q, %v", b, err)
	}
	es, err := area.List(asAdmin, "/")
	if err != nil || len(es) != 2 {
		t.Errorf("the area's top = %+v, %v", es, err)
	}
}
