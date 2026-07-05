package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"
)

func mustSymlink(t *testing.T, v *Volume, target, p string) {
	t.Helper()
	if err := v.Symlink(ctx, target, p); err != nil {
		t.Fatal(err)
	}
}

func TestSymlinks(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "d/sub", 0o755)
	if err := v.WriteFile(ctx, "d/f", pattern(10, 1), 0o640); err != nil {
		t.Fatal(err)
	}
	x.clock.advance(time.Minute)
	mustSymlink(t, v, "d/f", "l")
	mustSymlink(t, v, "d", "dl")

	e, err := v.Stat(ctx, "l")
	if err != nil || !e.IsLink() || e.IsDir || e.Mode != fs.ModeSymlink|0o777 || e.Size != 3 || e.Target != "d/f" || !e.ModTime.Equal(x.clock.now()) {
		t.Fatalf("Stat(link) = %+v, %v", e, err)
	}
	if fi := e.FileInfo(); fi.Mode()&fs.ModeSymlink == 0 || fi.IsDir() {
		t.Fatalf("FileInfo of a link: %v", fi.Mode())
	}
	if f, _ := v.Stat(ctx, "d/f"); f.IsLink() || f.Target != "" {
		t.Fatalf("a file reads as a link: %+v", f)
	}
	if got, err := v.Readlink(ctx, "/l"); err != nil || got != "d/f" {
		t.Fatalf("Readlink = %q, %v", got, err)
	}
	if es, _ := v.List(ctx, "/"); !slices.Equal(entryNames(es), []string{"d", "dl", "l"}) || es[1].Target != "d" {
		t.Fatalf("List = %+v", es)
	}

	// Bad links, and reading a link of something else.
	for _, target := range []string{"", "a\x00b", strings.Repeat("x", MaxLinkTarget+1)} {
		if err := v.Symlink(ctx, target, "bad"); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Symlink(%.10q) = %v", target, err)
		}
	}
	mustSymlink(t, v, strings.Repeat("x", MaxLinkTarget), "longest")
	if err := v.Symlink(ctx, "x", "l"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("link over an entry: %v", err)
	}
	if err := v.Symlink(ctx, "x", "missing/l"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("link in a missing directory: %v", err)
	}
	if _, err := v.Readlink(ctx, "d/f"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Readlink of a file: %v", err)
	}
	if _, err := v.Readlink(ctx, "nothing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Readlink of nothing: %v", err)
	}

	// Path operations never follow links.
	if _, err := v.Open(ctx, "l"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Open(link) = %v", err)
	}
	if err := v.WriteFile(ctx, "l", []byte("x"), 0o644); !errors.Is(err, ErrSymlink) {
		t.Fatalf("WriteFile(link) = %v", err)
	}
	if err := v.Truncate(ctx, "l", 0); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Truncate(link) = %v", err)
	}
	if _, err := v.List(ctx, "dl"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("List(link to a directory) = %v", err)
	}
	if _, err := v.Stat(ctx, "dl/f"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("Stat through a link = %v", err)
	}
	if err := v.Mkdir(ctx, "dl/new", 0o755); !errors.Is(err, ErrNotDir) {
		t.Fatalf("Mkdir through a link = %v", err)
	}
	if err := v.MkdirAll(ctx, "dl/new", 0o755); !errors.Is(err, ErrNotDir) {
		t.Fatalf("MkdirAll through a link = %v", err)
	}
	if got := mustRead(t, v, "d/f"); !bytes.Equal(got, pattern(10, 1)) {
		t.Fatal("writing at a link changed its target")
	}

	// A link's permissions mean nothing; its time can be set.
	if err := v.Chmod(ctx, "l", 0o600); err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := v.Chtimes(ctx, "l", mt); err != nil {
		t.Fatal(err)
	}
	if e, _ := v.Stat(ctx, "l"); e.Mode != fs.ModeSymlink|0o777 || !e.ModTime.Equal(mt) {
		t.Fatalf("after Chmod and Chtimes: %+v", e)
	}
	if f, _ := v.Stat(ctx, "d/f"); f.Mode != 0o640 || f.ModTime.Equal(mt) {
		t.Fatalf("Chmod or Chtimes of a link changed its target: %+v", f)
	}

	// Renaming and removing act on the link itself.
	if err := v.Rename(ctx, "l", "d/sub/moved"); err != nil {
		t.Fatal(err)
	}
	if got, err := v.Readlink(ctx, "d/sub/moved"); err != nil || got != "d/f" {
		t.Fatalf("moved link = %q, %v", got, err)
	}
	if err := v.Rename(ctx, "d/sub/moved", "d/f"); err != nil { // a link replaces a file
		t.Fatal(err)
	}
	if e, _ := v.Stat(ctx, "d/f"); !e.IsLink() {
		t.Fatalf("d/f after the rename: %+v", e)
	}
	if err := v.Rename(ctx, "dl", "d/sub"); !errors.Is(err, ErrIsDir) {
		t.Fatalf("a link over a directory: %v", err)
	}
	if err := v.Remove(ctx, "d/f"); err != nil {
		t.Fatal(err)
	}
	if err := v.RemoveAll(ctx, "dl"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Stat(ctx, "d/sub"); err != nil {
		t.Fatalf("removing a link to a directory removed what is in it: %v", err)
	}
	if info, _ := v.Info(ctx); info.Used != 0 {
		t.Fatalf("links take quota: %d used", info.Used)
	}
}

func TestResolve(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "share/dir/sub", 0o755)
	v.MkdirAll(ctx, "outside", 0o755)
	v.WriteFile(ctx, "share/dir/file", []byte("in"), 0o644)
	v.WriteFile(ctx, "outside/secret", []byte("out"), 0o644)
	for p, target := range map[string]string{
		"share/rel":          "dir/file",
		"share/dirlink":      "dir",
		"share/deep":         "dir/sub",
		"share/up":           "../outside",
		"share/abs":          "/outside/secret",
		"share/dir/back":     "../dir/./file",
		"share/dir/sib":      "../../outside/secret",
		"share/dir/dotdot":   "..",
		"share/loop1":        "loop2",
		"share/loop2":        "loop1",
		"share/dangling":     "nothere",
		"share/dir/sub/self": ".",
	} {
		mustSymlink(t, v, target, p)
	}
	// A chain of MaxLinks links ends at dir; one more is too many.
	for i := 1; i <= MaxLinks; i++ {
		target := fmt.Sprintf("c%d", i+1)
		if i == MaxLinks {
			target = "dir"
		}
		mustSymlink(t, v, target, fmt.Sprintf("share/c%d", i))
	}
	mustSymlink(t, v, "c1", "share/c0")

	for _, tc := range []struct {
		root, p string
		follow  bool
		want    string
		err     error
	}{
		{"/share", "dir/file", true, "/share/dir/file", nil},
		{"/share", "/dir/file", true, "/share/dir/file", nil},
		{"/share", "", true, "/share", nil},
		{"/share", "rel", true, "/share/dir/file", nil},
		{"/share", "rel", false, "/share/rel", nil},
		{"/share", "dirlink/file", false, "/share/dir/file", nil},
		{"/share", "dirlink/new", false, "/share/dir/new", nil},
		{"/share", "dirlink", true, "/share/dir", nil},
		{"/share", "dir/back", true, "/share/dir/file", nil},
		{"/share", "dir/dotdot/dir/file", true, "/share/dir/file", nil},
		{"/share", "dir/sub/self/self/x", true, "/share/dir/sub/x", nil},
		// ".." after a link goes up from where the link led, not lexically.
		{"/share", "deep/../file", true, "/share/dir/file", nil},
		// ".." in the path itself stops at the share's root.
		{"/share", "../../dir/file", true, "/share/dir/file", nil},
		{"/share", "../outside/secret", true, "", fs.ErrNotExist},
		{"/share", "dir/../../..", true, "/share", nil},
		// Links never lead out of the root.
		{"/share", "up", true, "", ErrLinkOutside},
		{"/share", "up", false, "/share/up", nil},
		{"/share", "up/secret", false, "", ErrLinkOutside},
		{"/share", "abs", true, "", ErrLinkOutside},
		{"/share", "dir/sib", true, "", ErrLinkOutside},
		{"/share/dir", "dotdot/dir/file", true, "", ErrLinkOutside},
		// The same links inside a wider root.
		{"/", "share/up/secret", true, "/outside/secret", nil},
		{"/", "share/dir/sib", true, "/outside/secret", nil},
		{"/", "share/abs", true, "", ErrLinkOutside},
		// Dangling links, loops and chains.
		{"/share", "dangling", true, "/share/nothere", nil},
		{"/share", "dangling", false, "/share/dangling", nil},
		{"/share", "dangling/x", true, "", fs.ErrNotExist},
		{"/share", "loop1", true, "", ErrLoop},
		{"/share", "loop1", false, "/share/loop1", nil},
		{"/share", "c1/file", true, "/share/dir/file", nil},
		{"/share", "c0/file", true, "", ErrLoop},
		// What is not there, or not a directory.
		{"/share", "missing", true, "/share/missing", nil},
		{"/share", "missing/x", true, "", fs.ErrNotExist},
		{"/share", "missing/..", true, "", fs.ErrNotExist},
		{"/share", "dir/file/x", true, "", ErrNotDir},
		{"/share", "rel/x", true, "", ErrNotDir},
		{"/share/dir/file", "x", true, "", ErrNotDir},
		{"/nothere", "x", true, "", fs.ErrNotExist},
		{"/share", "a\x00b", true, "", fs.ErrInvalid},
	} {
		got, err := v.Resolve(ctx, tc.root, tc.p, tc.follow)
		if got != tc.want || (tc.err == nil) != (err == nil) || (tc.err != nil && !errors.Is(err, tc.err)) {
			t.Errorf("Resolve(%q, %q, %v) = %q, %v; want %q, %v", tc.root, tc.p, tc.follow, got, err, tc.want, tc.err)
		}
	}
	if _, err := v.Resolve(ctx, "/share", "up", true); errors.Is(err, ErrLoop) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a link out reads as missing: %v", err)
	}

	// A snapshot resolves the links it saw.
	s, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	v.Remove(ctx, "share/rel")
	mustSymlink(t, v, "dir/sub", "share/rel")
	snap, _ := v.Snapshot(ctx, s.ID)
	if got, err := snap.Resolve(ctx, "/share", "rel", true); err != nil || got != "/share/dir/file" {
		t.Fatalf("in the snapshot: %q, %v", got, err)
	}
	if got, err := v.Resolve(ctx, "/share", "rel", true); err != nil || got != "/share/dir/sub" {
		t.Fatalf("now: %q, %v", got, err)
	}
	if err := snap.Symlink(ctx, "x", "share/new"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Symlink in a snapshot: %v", err)
	}
	if got, err := snap.Readlink(ctx, "share/rel"); err != nil || got != "dir/file" {
		t.Fatalf("Readlink in the snapshot = %q, %v", got, err)
	}
}

func TestExtendedAttributes(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "d", 0o755)
	v.WriteFile(ctx, "d/f", pattern(10, 1), 0o644)
	mustSymlink(t, v, "f", "d/l")

	if names, err := v.ListXattrs(ctx, "d/f"); err != nil || len(names) != 0 {
		t.Fatalf("a new file's attributes: %q, %v", names, err)
	}
	if err := v.SetXattr(ctx, "d/f", "user.b", []byte("2"), XattrAny); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr(ctx, "d/f", "user.a", nil, XattrCreate); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr(ctx, "/d", "user.on.dir", []byte("x"), XattrAny); err != nil {
		t.Fatal(err)
	}
	if names, err := v.ListXattrs(ctx, "d/f"); err != nil || !slices.Equal(names, []string{"user.a", "user.b"}) {
		t.Fatalf("ListXattrs = %q, %v", names, err)
	}
	if got, err := v.GetXattr(ctx, "d/f", "user.b"); err != nil || string(got) != "2" {
		t.Fatalf("GetXattr = %q, %v", got, err)
	}
	if got, err := v.GetXattr(ctx, "d/f", "user.a"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("an empty value = %#v, %v", got, err)
	}
	if got, err := v.GetXattr(ctx, "d", "user.on.dir"); err != nil || string(got) != "x" {
		t.Fatalf("a directory's attribute = %q, %v", got, err)
	}
	if _, err := v.GetXattr(ctx, "d/f", "user.zzz"); !errors.Is(err, ErrNoAttr) {
		t.Fatalf("a missing attribute: %v", err)
	}
	if err := v.SetXattr(ctx, "d/f", "user.a", nil, XattrCreate); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("create over an attribute: %v", err)
	}
	if err := v.SetXattr(ctx, "d/f", "user.c", nil, XattrReplace); !errors.Is(err, ErrNoAttr) {
		t.Fatalf("replace a missing attribute: %v", err)
	}

	// Only user.* attributes, with sensible names.
	for _, name := range []string{"trusted.x", "security.NTACL", "system.posix_acl_access", "user", "User.x"} {
		if err := v.SetXattr(ctx, "d/f", name, nil, XattrAny); !errors.Is(err, ErrAttrNotSupported) {
			t.Errorf("SetXattr(%q) = %v", name, err)
		}
		if _, err := v.GetXattr(ctx, "d/f", name); !errors.Is(err, ErrAttrNotSupported) {
			t.Errorf("GetXattr(%q) = %v", name, err)
		}
		if err := v.RemoveXattr(ctx, "d/f", name); !errors.Is(err, ErrAttrNotSupported) {
			t.Errorf("RemoveXattr(%q) = %v", name, err)
		}
	}
	for _, name := range []string{"user.", "user.a\x00b", "user." + strings.Repeat("x", MaxXattrName-4)} {
		if err := v.SetXattr(ctx, "d/f", name, nil, XattrAny); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("SetXattr(%.12q) = %v", name, err)
		}
	}
	if err := v.SetXattr(ctx, "d/f", "user."+strings.Repeat("x", MaxXattrName-5), nil, XattrAny); err != nil {
		t.Fatalf("the longest name: %v", err)
	}

	// Room, links, missing entries.
	if err := v.SetXattr(ctx, "d", "user.big", make([]byte, XattrSpace), XattrAny); !errors.Is(err, ErrAttrSpace) {
		t.Fatalf("too big: %v", err)
	}
	if err := v.SetXattr(ctx, "d/l", "user.x", nil, XattrAny); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("on a link: %v", err)
	}
	if err := v.RemoveXattr(ctx, "d/l", "user.x"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("remove from a link: %v", err)
	}
	if _, err := v.GetXattr(ctx, "d/l", "user.b"); !errors.Is(err, ErrNoAttr) {
		t.Fatalf("a link has its target's attributes: %v", err)
	}
	if _, err := v.ListXattrs(ctx, "nothing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ListXattrs(missing) = %v", err)
	}
	if err := v.SetXattr(ctx, "nothing", "user.x", nil, XattrAny); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetXattr(missing) = %v", err)
	}

	// Writing content keeps the attributes; snapshots keep old values.
	if err := v.WriteFile(ctx, "d/f", pattern(20, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr(ctx, "d/f", "user.b", []byte("changed"), XattrReplace); err != nil {
		t.Fatal(err)
	}
	if err := v.RemoveXattr(ctx, "d/f", "user.a"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.GetXattr(ctx, "d/f", "user.a"); !errors.Is(err, ErrNoAttr) {
		t.Fatalf("after RemoveXattr: %v", err)
	}
	snap, _ := v.Snapshot(ctx, s.ID)
	if got, err := snap.GetXattr(ctx, "d/f", "user.b"); err != nil || string(got) != "2" {
		t.Fatalf("the snapshot's value = %q, %v", got, err)
	}
	if err := snap.SetXattr(ctx, "d/f", "user.b", nil, XattrAny); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("SetXattr in a snapshot: %v", err)
	}
	if err := snap.RemoveXattr(ctx, "d/f", "user.b"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("RemoveXattr in a snapshot: %v", err)
	}

	// Restoring brings back the attributes and the link.
	if _, err := v.Restore(sysCtx, s.ID, "d", true); err != nil {
		t.Fatal(err)
	}
	if got, err := v.GetXattr(ctx, "d/f", "user.a"); err != nil || len(got) != 0 {
		t.Fatalf("restored attribute = %q, %v", got, err)
	}
	if got, err := v.GetXattr(ctx, "d", "user.on.dir"); err != nil || string(got) != "x" {
		t.Fatalf("restored directory attribute = %q, %v", got, err)
	}
	if got, err := v.Readlink(ctx, "d/l"); err != nil || got != "f" {
		t.Fatalf("restored link = %q, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, v, "d/f"), pattern(20, 2)) {
		t.Fatal("restored content")
	}
	if _, err := v.Open(ctx, "d/l"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("restored link opens: %v", err)
	}
}
