package vfs

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// asUploader acts in the upload area: the server, making files alice owns.
var asUploader = WithActor(ctx, Actor{User: aliceID, System: true})

func names(t *testing.T, v *Volume, p string) []string {
	t.Helper()
	l, err := v.List(asAdmin, p)
	if err != nil {
		t.Fatalf("list %s: %v", p, err)
	}
	var out []string
	for _, e := range l {
		out = append(out, e.Name)
	}
	return out
}

// TestUploadAreaHidden: no path reaches the upload area, over any
// operation, in the live volume or its snapshots, while Uploads works in
// it.
func TestUploadAreaHidden(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	ok(t, "a file", v.WriteFile(asAdmin, "top.txt", []byte("top"), 0o644))
	u, err := v.Uploads(asUploader)
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "a file in the area", u.WriteFile(asUploader, "part", []byte("uploading"), 0o600))
	ok(t, "a folder in the area", u.MkdirAll(asUploader, "multi/1", 0o700))
	if got := names(t, u, "/"); !slices.Equal(got, []string{"multi", "part"}) {
		t.Errorf("the area lists %v", got)
	}
	if got := names(t, v, "/"); !slices.Equal(got, []string{"top.txt"}) {
		t.Errorf("the volume lists %v; the area must not show", got)
	}
	area := "/" + UploadArea
	for _, p := range []string{area, area + "/part", area + "/multi/1"} {
		if _, err := v.Stat(asAdmin, p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stat %s: %v; want not found", p, err)
		}
	}
	if _, err := v.ReadFile(asAdmin, area+"/part"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("read through the area's path: %v", err)
	}
	denied(t, "make the area's name", v.Mkdir(asAdmin, area, 0o755))
	denied(t, "make below it", v.MkdirAll(asAdmin, area+"/x", 0o755))
	denied(t, "a file of its name", v.WriteFile(asAdmin, area, nil, 0o644))
	denied(t, "rename onto it", v.Rename(asAdmin, "top.txt", area))
	denied(t, "link to its name", v.Symlink(asAdmin, "top.txt", area))
	if err := v.Rename(asAdmin, area+"/part", "stolen"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("rename out of the area by path: %v", err)
	}
	if err := v.Remove(asAdmin, area+"/part"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("remove in the area by path: %v", err)
	}
	if got, err := v.Resolve(asAdmin, "/", area+"/part", true); err == nil {
		t.Errorf("resolve reached %s", got)
	}
	// Nor by id: a handle names an inode, and no share reaches the area.
	part, err := u.Stat(asUploader, "part")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.PathIn(ctx, part.ID, "/"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("PathIn of a file in the area = %q, %v; want not found", got, err)
	}
	root, err := v.Stat(asAdmin, "/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.StatAt(asAdmin, root.ID, UploadArea); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("StatAt of the area: %v; want not found", err)
	}
	if got, err := u.PathIn(ctx, part.ID, "/"); err != nil || got != "/part" {
		t.Errorf("the area's own PathIn = %q, %v; want /part", got, err)
	}
	// Deleting everything in the volume leaves the area, and uploads in it.
	ok(t, "remove all", v.RemoveAll(asAlice, "/"))
	if got := names(t, u, "/"); len(got) != 2 {
		t.Errorf("after removing everything the area holds %v", got)
	}
	// Snapshots hide it too, and restoring the whole volume leaves the
	// live area alone.
	ok(t, "a file", v.WriteFile(asAdmin, "again.txt", nil, 0o644))
	snap, err := x.fs.TakeSnapshot(ctx, "v", "s")
	if err != nil {
		t.Fatal(err)
	}
	sv, err := v.Snapshot(ctx, snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, sv, "/"); !slices.Equal(got, []string{"again.txt"}) {
		t.Errorf("the snapshot lists %v", got)
	}
	if _, err := sv.Stat(asAdmin, area+"/part"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat in the snapshot's area: %v", err)
	}
	if _, err := sv.Uploads(ctx); !errors.Is(err, ErrReadOnly) {
		t.Errorf("a snapshot's upload area: %v", err)
	}
	ok(t, "remove it", u.Remove(asUploader, "part"))
	if _, err := v.Restore(sysCtx, snap.ID, "/", true); err != nil {
		t.Fatal(err)
	}
	if got := names(t, u, "/"); !slices.Equal(got, []string{"multi"}) {
		t.Errorf("after restoring the volume the area holds %v", got)
	}
	if got := names(t, v, "/"); !slices.Equal(got, []string{"again.txt"}) {
		t.Errorf("after restoring the volume lists %v", got)
	}
}

// TestPlace: a file leaves the upload area as if made where it lands.
func TestPlace(t *testing.T) {
	v := staffFolder(t)
	u, err := v.Uploads(asUploader)
	if err != nil {
		t.Fatal(err)
	}
	upload := func(name, content string) {
		t.Helper()
		ok(t, "upload "+name, u.WriteFile(asUploader, name, []byte(content), 0o644))
	}
	upload("one", "placed")
	ok(t, "place", v.Place(asAlice, "one", "d/new.txt", false))
	if b, err := v.ReadFile(asAlice, "d/new.txt"); err != nil || string(b) != "placed" {
		t.Errorf("placed file: %q, %v", b, err)
	}
	if _, err := u.Stat(asUploader, "one"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the upload is still in the area: %v", err)
	}
	// It takes what a file made in d takes: d's group and inherited ACL.
	want := fmt.Sprint([]acl.Entry{
		allowE(acl.User, aliceID, acl.All, acl.Inherited),
		allowE(acl.Group, staffID, acl.ReadExecute, acl.Inherited),
	})
	p, err := v.Permissions(asAlice, "d/new.txt")
	if err != nil || p.Owner != aliceID || p.Group != staffID || p.ACL == nil || fmt.Sprint(p.ACL.Entries) != want {
		t.Errorf("placed file's permissions = %+v, %v", p, err)
	}
	// Replacing a file needs the right to delete it.
	upload("two", "replaced")
	ok(t, "replace", v.Place(asAlice, "two", "d/a.txt", false))
	if b, _ := v.ReadFile(asAlice, "d/a.txt"); string(b) != "replaced" {
		t.Errorf("replaced content = %q", b)
	}
	// Bob may only read in d: he can neither make nor replace.
	upload("bobs", "bob's")
	denied(t, "bob places a new file", v.Place(asBob, "bobs", "d/bob.txt", false))
	denied(t, "bob replaces", v.Place(asBob, "bobs", "d/a.txt", false))
	if _, err := u.Stat(asUploader, "bobs"); err != nil {
		t.Errorf("a refused upload left the area: %v", err)
	}
	// Exclusive: only where nothing is.
	if err := v.Place(asAlice, "bobs", "d/a.txt", true); !errors.Is(err, fs.ErrExist) {
		t.Errorf("exclusive over a file: %v", err)
	}
	ok(t, "exclusive where nothing is", v.Place(asAlice, "bobs", "d/fresh.txt", true))
	// Not over a folder, not into the area, not from outside it.
	upload("three", "x")
	ok(t, "a folder", v.Mkdir(asAlice, "d/sub", 0o755))
	if err := v.Place(asAlice, "three", "d/sub", false); !errors.Is(err, ErrIsDir) {
		t.Errorf("place over a folder: %v", err)
	}
	denied(t, "place as the area's name", v.Place(asAlice, "three", UploadArea, false))
	if err := v.Place(asAlice, "missing", "d/x", false); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("place what isn't there: %v", err)
	}
	if err := v.Place(asAlice, "three", "d/missing/x", false); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("place into a missing folder: %v", err)
	}
}

// TestPlaceHeldToLocks: another protocol's lock on the file being
// replaced stops it (ADR-0028).
func TestPlaceHeldToLocks(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/f")
	if err := v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, Start: 0, End: 9}, false); err != nil {
		t.Fatal(err)
	}
	u, err := v.Uploads(sysCtx)
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "upload", u.WriteFile(sysCtx, "up", []byte("new"), 0o644))
	s3 := WithActor(ctx, Actor{Protocol: "s3"})
	refused(t, "place over a file SMB has locked", v.Place(s3, "up", "f", false))
	if b, _ := v.ReadFile(ctx, "f"); string(b) == "new" {
		t.Error("the locked file was replaced")
	}
	v.Unlock(id, smbOwner(1), 0, 9)
	ok(t, "place once unlocked", v.Place(s3, "up", "f", false))
}
