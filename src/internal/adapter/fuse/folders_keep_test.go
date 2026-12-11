//go:build linux

package fuse

import (
	"fmt"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// TestFoldersKept: which folders are kept, for whom, and for how long --
// without a mount.
func TestFoldersKept(t *testing.T) {
	defer func(n, e int) { maxFolders, maxFolderEntries = n, e }(maxFolders, maxFolderEntries)
	maxFolders, maxFolderEntries = 4, 10
	f, _ := vfstest.New(t)
	vol := vfstest.Volume(t, f, "v")
	read := func(dir string, files int) *vfs.Folder {
		t.Helper()
		if err := vol.MkdirAll(ctx, dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for i := range files {
			if err := vol.WriteFile(ctx, fmt.Sprintf("%s/f%d", dir, i), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		fo, err := vol.ReadFolder(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		return fo
	}
	alice := readerOf(adapter.Grant{ID: 1, Root: "/", Volume: vol, Actor: vfs.Actor{User: 1}})
	bob := readerOf(adapter.Grant{ID: 1, Root: "/", Volume: vol, Actor: vfs.Actor{User: 2}})
	var fs folders
	fs.on.Store(true)

	a := read("a", 2)
	fs.keep(alice, a, fs.reading())
	if fs.folder(alice, a.ID()) != a || fs.folder(bob, a.ID()) != nil {
		t.Fatal("a folder kept for alice is not alice's alone")
	}
	// The control plane opens a grant's volume anew each time it reads the
	// grants again: the folder is still alice's.
	again, err := f.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	if fs.folder(readerOf(adapter.Grant{ID: 1, Root: "/", Volume: again, Actor: vfs.Actor{User: 1}}), a.ID()) != a {
		t.Fatal("a folder is lost when the grant's volume is opened again")
	}
	f0, _ := a.Lookup("f0")
	if fs.holding(alice, f0.ID) != a || fs.holding(alice, a.ID()) != nil {
		t.Fatal("holding finds the wrong folder")
	}
	// A read a change overtook is not kept.
	b := read("b", 2)
	gen := fs.reading()
	fs.changed(vfs.Change{Dir: 999999, Name: "elsewhere"})
	fs.keep(alice, b, gen)
	if fs.folder(alice, b.ID()) != nil {
		t.Fatal("a read a change overtook was kept")
	}
	if fs.folder(alice, a.ID()) != a {
		t.Fatal("a change elsewhere dropped a folder")
	}
	fs.changed(vfs.Change{Inode: f0.ID})
	if fs.folder(alice, a.ID()) != nil {
		t.Fatal("a change to an entry did not drop its folder")
	}
	// At most maxFolders, and maxFolderEntries entries in all: the least
	// recently used go first.
	c, d, e, g := read("c", 2), read("d", 2), read("e", 2), read("g", 2)
	for _, x := range []*vfs.Folder{a, b, c, d} {
		fs.keep(alice, x, fs.reading())
	}
	fs.folder(alice, a.ID()) // used: b is now the least recently used
	fs.keep(alice, e, fs.reading())
	if len(fs.kept) != 4 || fs.folder(alice, b.ID()) != nil || fs.folder(alice, a.ID()) == nil {
		t.Fatalf("after one too many: %d kept, b's kept %v", len(fs.kept), fs.folder(alice, b.ID()) != nil)
	}
	big := read("big", 7)
	fs.keep(alice, big, fs.reading())
	entries := 0
	for _, k := range fs.kept {
		entries += k.f.Len()
	}
	if entries > maxFolderEntries || fs.folder(alice, big.ID()) == nil {
		t.Fatalf("%d entries kept in %d folders", entries, len(fs.kept))
	}
	fs.keep(alice, read("huge", 11), fs.reading())
	if fs.folder(alice, big.ID()) == nil {
		t.Fatal("a folder over the limit by itself pushed others out")
	}
	// Without the volumes' changes, nothing is kept.
	off := folders{}
	off.keep(alice, g, off.reading())
	if off.folder(alice, g.ID()) != nil {
		t.Fatal("kept without the volumes' changes")
	}
}
