package vfs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"slices"
	"testing"
)

func TestHardLinks(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "a", 0o755)
	v.MkdirAll(ctx, "b", 0o755)
	data := pattern(3*tBlock+5, 1)
	if err := v.WriteFile(ctx, "a/f", data, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := v.Link(ctx, "a/f", "b/g"); err != nil {
		t.Fatal(err)
	}
	ef, _ := v.Stat(ctx, "a/f")
	eg, err := v.Stat(ctx, "b/g")
	if err != nil || eg.ID != ef.ID || eg.Links != 2 || ef.Links != 2 || eg.Size != int64(len(data)) || eg.Mode != 0o640 || eg.Name != "g" {
		t.Fatalf("the two names: %+v, %+v, %v", ef, eg, err)
	}
	if !bytes.Equal(mustRead(t, v, "b/g"), data) {
		t.Fatal("the new name reads other bytes")
	}
	if info, _ := v.Info(ctx); info.Used != int64(len(data)) {
		t.Fatalf("a file with two names counts %d bytes", info.Used)
	}
	if ps, err := v.PathsOf(ctx, ef.ID); err != nil || !slices.Equal(ps, []string{"/a/f", "/b/g"}) {
		t.Fatalf("PathsOf = %q, %v", ps, err)
	}
	for root, want := range map[string]string{"/": "/a/f", "/a": "/a/f", "b": "/b/g", "/b/": "/b/g"} {
		if got, err := v.PathIn(ctx, ef.ID, root); err != nil || got != want {
			t.Errorf("PathIn(%q) = %q, %v; want %q", root, got, err, want)
		}
	}
	v.MkdirAll(ctx, "c", 0o755)
	if _, err := v.PathIn(ctx, ef.ID, "/c"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("PathIn outside its names: %v", err)
	}
	if ps, err := v.PathsOf(ctx, 9999); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("PathsOf of nothing = %q, %v", ps, err)
	}

	// Writes through one name are the other's.
	f, err := v.OpenFile(ctx, "b/g", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte("CHANGED"), 1)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, v, "a/f"); string(got[1:8]) != "CHANGED" {
		t.Fatal("a write through one name is not seen through the other")
	}

	// What cannot be linked.
	if err := v.Link(ctx, "a", "c/a2"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("linking a directory: %v", err)
	}
	if err := v.Link(ctx, "a/f", "b/g"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("linking over a name: %v", err)
	}
	if err := v.Link(ctx, "a/nothing", "c/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("linking nothing: %v", err)
	}
	if err := v.Link(ctx, "a/f", "nowhere/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("linking into a missing directory: %v", err)
	}
	// A symbolic link itself can have another name.
	mustSymlink(t, v, "f", "a/sl")
	if err := v.Link(ctx, "a/sl", "c/sl2"); err != nil {
		t.Fatal(err)
	}
	if got, err := v.Readlink(ctx, "c/sl2"); err != nil || got != "f" {
		t.Fatalf("a link to a symbolic link = %q, %v", got, err)
	}

	// Renaming moves one name; renaming over the file's other name does
	// nothing, as POSIX says.
	if err := v.Rename(ctx, "b/g", "c/g"); err != nil {
		t.Fatal(err)
	}
	if ps, _ := v.PathsOf(ctx, ef.ID); !slices.Equal(ps, []string{"/a/f", "/c/g"}) {
		t.Fatalf("after a rename: %q", ps)
	}
	if err := v.Rename(ctx, "c/g", "a/f"); err != nil {
		t.Fatal(err)
	}
	if ps, _ := v.PathsOf(ctx, ef.ID); !slices.Equal(ps, []string{"/a/f", "/c/g"}) {
		t.Fatalf("after renaming onto its other name: %q", ps)
	}

	// Removing a name, or a folder holding one, leaves the others.
	if err := v.RemoveAll(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if e, err := v.Stat(ctx, "c/g"); err != nil || e.Links != 1 || e.ID != ef.ID {
		t.Fatalf("after removing the folder of the other name: %+v, %v", e, err)
	}
	// A folder whose name starts with another's is not inside it.
	v.MkdirAll(ctx, "ab", 0o755)
	if err := v.Link(ctx, "c/g", "ab/h"); err != nil {
		t.Fatal(err)
	}
	if got, err := v.PathIn(ctx, ef.ID, "/a"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("PathIn(/a) with a name in /ab = %q, %v", got, err)
	}
	if err := v.Remove(ctx, "ab/h"); err != nil {
		t.Fatal(err)
	}
	if info, _ := v.Info(ctx); info.Used != int64(len(data)) {
		t.Fatalf("after removing a name: %d used", info.Used)
	}
	if err := v.Remove(ctx, "c/g"); err != nil {
		t.Fatal(err)
	}
	if info, _ := v.Info(ctx); info.Used != 0 {
		t.Fatalf("after the last name: %d used", info.Used)
	}
	if _, err := v.PathsOf(ctx, ef.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file without names: %v", err)
	}
}

func TestHardLinksInSnapshots(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "d", 0o755)
	data := pattern(100, 2)
	v.WriteFile(ctx, "d/a", data, 0o644)
	v.Link(ctx, "d/a", "d/b")
	v.Link(ctx, "d/a", "top")
	s, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	v.Remove(ctx, "d/b")
	v.Remove(ctx, "top")
	snap, _ := v.Snapshot(ctx, s.ID)
	if err := snap.Link(ctx, "d/a", "d/c"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Link in a snapshot: %v", err)
	}
	e, _ := snap.Stat(ctx, "d/a")
	if ps, err := snap.PathsOf(ctx, e.ID); err != nil || !slices.Equal(ps, []string{"/d/a", "/d/b", "/top"}) || e.Links != 3 {
		t.Fatalf("the snapshot's names: %q, %d links, %v", ps, e.Links, err)
	}
	if ps, _ := v.PathsOf(ctx, e.ID); !slices.Equal(ps, []string{"/d/a"}) {
		t.Fatalf("live names: %q", ps)
	}

	// Restoring d in place brings back d/b as a name of the copy of d/a.
	if _, err := v.Restore(sysCtx, s.ID, "d", true); err != nil {
		t.Fatal(err)
	}
	ra, _ := v.Stat(ctx, "d/a")
	rb, err := v.Stat(ctx, "d/b")
	if err != nil || ra.ID != rb.ID || ra.Links != 2 || ra.ID == e.ID {
		t.Fatalf("restored names: %+v, %+v, %v", ra, rb, err)
	}
	if _, err := v.Stat(ctx, "top"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a name outside the restored folder came back: %v", err)
	}
	if info, _ := v.Info(ctx); info.Used != int64(len(data)) {
		t.Fatalf("after the restore: %d used", info.Used)
	}
	if !bytes.Equal(mustRead(t, v, "d/b"), data) {
		t.Fatal("restored content")
	}
}
