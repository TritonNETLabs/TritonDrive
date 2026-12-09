package vfs

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"reflect"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// TestStatByID: StatID, StatAt and AccessID answer as Stat and Access do at
// the entry's path, for readers with different rights, in the live volume
// and a snapshot's view; and fail as they do.
func TestStatByID(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	other := x.volume("other", 0)
	ok(t, "folders", v.MkdirAll(asAdmin, "a/b/c", 0o755))
	ok(t, "a file", v.WriteFile(asAdmin, "a/b/c/f.txt", []byte("hello"), 0o644))
	ok(t, "a link", v.Symlink(asAdmin, "f.txt", "a/b/c/l"))
	ok(t, "a hard link", v.Link(asAdmin, "a/b/c/f.txt", "a/g.txt"))
	ok(t, "a folder with an ACL", v.Mkdir(asAdmin, "d", 0o755))
	ok(t, "its owner", v.Chown(asAdmin, "d", aliceID, staffID))
	ok(t, "its ACL", v.SetACL(asAdmin, "d", &acl.ACL{Entries: []acl.Entry{
		allowE(acl.User, aliceID, acl.All, tree),
		allowE(acl.Group, staffID, acl.ReadExecute, tree),
	}}))
	ok(t, "a file under it", v.WriteFile(asAlice, "d/a.txt", []byte("alice's"), 0o644))
	ok(t, "another volume's file", other.WriteFile(asAdmin, "x.txt", nil, 0o644))

	readers := []struct {
		who string
		ctx context.Context
	}{{"admin", asAdmin}, {"alice", asAlice}, {"bob", asBob}, {"carol", asCarol}}
	same := func(v *Volume, what string, paths []string) {
		t.Helper()
		for _, p := range paths {
			for _, r := range readers {
				want, err := v.Stat(r.ctx, p)
				if err != nil {
					t.Fatalf("%s: stat %s as %s: %v", what, p, r.who, err)
				}
				if got, err := v.StatID(r.ctx, want.ID, path.Base(p)); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("%s: StatID(%s) as %s = %+v, %v; want %+v", what, p, r.who, got, err, want)
				}
				if p != "/" {
					dir, err := v.Stat(r.ctx, path.Dir(p))
					if err != nil {
						t.Fatal(err)
					}
					if got, err := v.StatAt(r.ctx, dir.ID, path.Base(p)); err != nil || !reflect.DeepEqual(got, want) {
						t.Errorf("%s: StatAt(%s) as %s = %+v, %v; want %+v", what, p, r.who, got, err, want)
					}
				}
				wantM, wantErr := v.Access(r.ctx, p)
				if got, err := v.AccessID(r.ctx, want.ID); got != wantM || (err == nil) != (wantErr == nil) {
					t.Errorf("%s: AccessID(%s) as %s = %v, %v; want %v, %v", what, p, r.who, got, err, wantM, wantErr)
				}
			}
		}
	}
	paths := []string{"/", "/a", "/a/b/c", "/a/b/c/f.txt", "/a/b/c/l", "/a/g.txt", "/d", "/d/a.txt"}
	same(v, "live", paths)

	// A snapshot's view answers as it was, after the live volume changed.
	snap, err := x.fs.TakeSnapshot(ctx, "v", "s")
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "a change", v.WriteFile(asAdmin, "a/b/c/f.txt", []byte("changed, longer"), 0o644))
	gone, err := v.Stat(asAdmin, "/d/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "a removal", v.Remove(asAdmin, "/d/a.txt"))
	view, err := v.Snapshot(ctx, snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	same(view, "snapshot", paths)
	same(v, "live after changes", []string{"/", "/a/b/c/f.txt", "/d"})

	// Failing as Stat does.
	notFound := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v; want not found", what, err)
		}
	}
	_, err = v.StatID(asAdmin, gone.ID, "a.txt")
	notFound("StatID of a removed file", err)
	_, err = v.AccessID(asAdmin, gone.ID)
	notFound("AccessID of a removed file", err)
	_, err = v.StatID(asAdmin, 1<<40, "x")
	notFound("StatID of no entry", err)
	o, err := other.Stat(asAdmin, "x.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.StatID(asAdmin, o.ID, "x.txt")
	notFound("StatID of another volume's entry", err)
	_, err = v.AccessID(asAdmin, o.ID)
	notFound("AccessID of another volume's entry", err)
	c, err := v.Stat(asAdmin, "a/b/c")
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.StatAt(asAdmin, c.ID, "missing")
	notFound("StatAt of a missing name", err)
	f, err := v.Stat(asAdmin, "a/b/c/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, wantErr := v.Stat(asAdmin, "a/b/c/f.txt/x")
	if _, err := v.StatAt(asAdmin, f.ID, "x"); !errors.Is(err, ErrNotDir) || !errors.Is(wantErr, ErrNotDir) {
		t.Errorf("StatAt in a file: %v (Stat: %v); want not a directory", err, wantErr)
	}
	_, err = v.StatAt(asAdmin, 1<<40, "x")
	notFound("StatAt in no folder", err)
	for _, name := range []string{"", ".", "..", "b/c", "a\x00b"} {
		if _, err := v.StatAt(asAdmin, c.ID, name); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("StatAt(%q): %v; want invalid", name, err)
		}
	}
}
