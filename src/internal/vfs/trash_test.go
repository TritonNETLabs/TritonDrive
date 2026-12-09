package vfs

import (
	"errors"
	"io/fs"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// TestTrash: what is deleted into the trash leaves its folder but stays
// the volume's, keeps where it was, and goes back there.
func TestTrash(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	ok(t, "a folder", v.MkdirAll(asAdmin, "docs/old", 0o755))
	ok(t, "a file", v.WriteFile(asAdmin, "docs/report.pdf", []byte("report"), 0o644))
	ok(t, "a file below", v.WriteFile(asAdmin, "docs/old/notes.txt", []byte("old notes"), 0o644))
	before, err := v.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}

	file, err := v.Trash(asAdmin, "docs/report.pdf", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if file.Path != "/docs/report.pdf" || file.By != "alice" || file.Dir || file.Size != 6 || !file.Deleted.Equal(x.clock.now()) {
		t.Errorf("trashed file = %+v", file)
	}
	x.clock.advance(time.Minute)
	folder, err := v.Trash(asAdmin, "/docs/old", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if folder.Path != "/docs/old" || !folder.Dir || folder.Size != 9 {
		t.Errorf("trashed folder = %+v", folder)
	}
	if got := names(t, v, "docs"); len(got) != 0 {
		t.Errorf("docs lists %v after both went to the trash", got)
	}
	if got := names(t, v, "/"); !slices.Equal(got, []string{"docs"}) {
		t.Errorf("the volume lists %v; the trash must not show", got)
	}
	if _, err := v.Stat(asAdmin, "/"+TrashArea+"/"+file.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat into the trash by path: %v", err)
	}
	after, _ := v.Info(ctx)
	if after.Used != before.Used {
		t.Errorf("used %d after trashing, %d before: the trash counts", after.Used, before.Used)
	}

	items, err := v.TrashItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != folder.ID || items[1].ID != file.ID {
		t.Fatalf("trash = %+v; want the folder, then the file", items)
	}
	if got, err := v.TrashedItem(ctx, file.ID); err != nil || got.Path != file.Path || got.By != file.By || !got.Deleted.Equal(file.Deleted) {
		t.Errorf("TrashedItem = %+v, %v", got, err)
	}

	// Back where it was; the server's note is gone with it.
	to, err := v.Untrash(asAdmin, file.ID)
	if err != nil || to != "/docs/report.pdf" {
		t.Fatalf("untrash = %q, %v", to, err)
	}
	if b, _ := v.ReadFile(asAdmin, to); string(b) != "report" {
		t.Errorf("restored content = %q", b)
	}
	if xs, err := v.ListXattrs(asAdmin, to); err != nil || len(xs) != 0 {
		t.Errorf("restored file's attributes = %v, %v", xs, err)
	}
	if _, err := v.Untrash(asAdmin, file.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("untrash twice: %v", err)
	}

	// Its name taken, it goes beside; its folder gone, the folder is made.
	x.clock.advance(time.Minute)
	ok(t, "trash it again", trashed(v, "docs/report.pdf"))
	ok(t, "a new file of its name", v.WriteFile(asAdmin, "docs/report.pdf", []byte("new"), 0o644))
	items, _ = v.TrashItems(ctx)
	if to, err := v.Untrash(asAdmin, items[0].ID); err != nil || to != "/docs/report (2).pdf" {
		t.Errorf("untrash beside = %q, %v", to, err)
	}
	ok(t, "remove docs", v.RemoveAll(asAdmin, "docs"))
	if to, err := v.Untrash(asAdmin, folder.ID); err != nil || to != "/docs/old" {
		t.Errorf("untrash into a missing folder = %q, %v", to, err)
	}
	if b, _ := v.ReadFile(asAdmin, "docs/old/notes.txt"); string(b) != "old notes" {
		t.Errorf("restored folder's file = %q", b)
	}
}

// trashed trashes p as the administrator.
func trashed(v *Volume, p string) error {
	_, err := v.Trash(asAdmin, p, "admin")
	return err
}

// TestEmptyTrash: deleting from the trash is for good, all of it or what
// went before a time.
func TestEmptyTrash(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	for _, p := range []string{"a.txt", "b.txt", "c.txt"} {
		ok(t, "write "+p, v.WriteFile(asAdmin, p, []byte("content"), 0o644))
	}
	ok(t, "trash a", trashed(v, "a.txt"))
	x.clock.advance(time.Hour)
	ok(t, "trash b", trashed(v, "b.txt"))
	cut := x.clock.now()
	x.clock.advance(time.Hour)
	ok(t, "trash c", trashed(v, "c.txt"))
	items, _ := v.TrashItems(ctx)
	ok(t, "delete c for good", v.DeleteTrashed(asAdmin, items[0].ID))
	if n, err := v.EmptyTrash(asAdmin, cut); err != nil || n != 1 {
		t.Errorf("empty before b = %d, %v; want a only", n, err)
	}
	items, _ = v.TrashItems(ctx)
	if len(items) != 1 || items[0].Path != "/b.txt" {
		t.Errorf("trash = %+v; want b", items)
	}
	if n, err := v.EmptyTrash(asAdmin, time.Time{}); err != nil || n != 1 {
		t.Errorf("empty all = %d, %v", n, err)
	}
	if info, _ := v.Info(ctx); info.Used != 0 {
		t.Errorf("used %d with nothing left", info.Used)
	}
	if err := v.DeleteTrashed(asAdmin, "t0000000000000000001-0000000000000000"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("delete what isn't there: %v", err)
	}
	if err := v.DeleteTrashed(asAdmin, "../a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("delete by a path: %v", err)
	}
}

// TestTrashRights: the trash takes the rights deleting takes, and putting
// back the rights adding takes.
func TestTrashRights(t *testing.T) {
	v := staffFolder(t)
	if _, err := v.Trash(asBob, "d/a.txt", "bob"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("bob, who may only read, trashes: %v", err)
	}
	item, err := v.Trash(asAlice, "d/a.txt", "alice")
	if err != nil {
		t.Fatal(err)
	}
	denied(t, "bob puts it back", untrashErr(v.Untrash(asBob, item.ID)))
	if _, err := v.Untrash(asAlice, item.ID); err != nil {
		t.Errorf("alice puts it back: %v", err)
	}
	ok(t, "a folder with a file bob may not delete", v.MkdirAll(asAlice, "d/sub", 0o755))
	ok(t, "its file", v.WriteFile(asAlice, "d/sub/f", nil, 0o644))
	ok(t, "bob may delete in d", v.SetACL(asAdmin, "d", &acl.ACL{Entries: []acl.Entry{
		allowE(acl.User, aliceID, acl.All, tree),
		allowE(acl.Group, staffID, acl.ReadExecute|acl.DeleteChild, 0),
		allowE(acl.Group, staffID, acl.ReadExecute, tree),
	}}))
	if _, err := v.Trash(asBob, "d/sub", "bob"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("bob trashes a folder holding what he may not delete: %v", err)
	}
	// Deleting for good takes what deleting took.
	item, err = v.Trash(asAlice, "d/sub/f", "alice")
	if err != nil {
		t.Fatal(err)
	}
	denied(t, "bob deletes alice's file for good", v.DeleteTrashed(asBob, item.ID))
	ok(t, "bob may delete in sub", v.SetACL(asAdmin, "d/sub", &acl.ACL{Entries: []acl.Entry{
		allowE(acl.Group, staffID, acl.ReadExecute|acl.DeleteChild, 0),
	}}))
	ok(t, "now bob deletes it for good", v.DeleteTrashed(asBob, item.ID))
	if _, err := v.Trash(asAlice, "/", "alice"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("trash the root: %v", err)
	}
}

func untrashErr(_ string, err error) error { return err }

// TestTrashHeldToLocks: another protocol's lock on a file keeps it out of
// the trash (ADR-0028).
func TestTrashHeldToLocks(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/f")
	if err := v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, Start: 0, End: 9}, false); err != nil {
		t.Fatal(err)
	}
	web := WithActor(ctx, Actor{System: true, Protocol: "web"})
	if _, err := v.Trash(web, "f", "alice"); !errors.Is(err, ErrLockConflict) {
		t.Errorf("trash a file SMB has locked: %v", err)
	}
	v.Unlock(id, smbOwner(1), 0, 9)
	if _, err := v.Trash(web, "f", "alice"); err != nil {
		t.Errorf("trash once unlocked: %v", err)
	}
}

// TestTrashInSnapshot: a snapshot's view has no trash; one taken while
// something is in the trash does not show it.
func TestTrashInSnapshot(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	ok(t, "a file", v.WriteFile(asAdmin, "f", []byte("x"), 0o644))
	ok(t, "trash it", trashed(v, "f"))
	s, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := v.Snapshot(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, snap, "/"); len(got) != 0 {
		t.Errorf("the snapshot lists %v", got)
	}
	if _, err := snap.TrashItems(ctx); !errors.Is(err, ErrReadOnly) {
		t.Errorf("a snapshot's trash: %v", err)
	}
}

// TestNumbered: a name beside a taken one.
func TestNumbered(t *testing.T) {
	for _, c := range []struct{ p, want string }{
		{"/a/report.pdf", "/a/report (2).pdf"},
		{"/photos", "/photos (2)"},
		{"/a/.bashrc", "/a/.bashrc (2)"},
		{"/backup.tar.gz", "/backup (2).tar.gz"},
		{"/a.b/c", "/a.b/c (2)"},
	} {
		if got := numbered(c.p, 2); got != c.want {
			t.Errorf("numbered(%q) = %q; want %q", c.p, got, c.want)
		}
	}
}
