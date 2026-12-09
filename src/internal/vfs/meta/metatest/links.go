package metatest

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Symbolic links and extended attributes (ADR-0024): stored in the record,
// so snapshots and restores carry them like the rest of it.

func xattrs(t *testing.T, s meta.Store, id int64) map[string][]byte {
	t.Helper()
	n, err := s.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return n.Xattrs
}

func sameXattrs(got, want map[string][]byte) bool {
	return maps.EqualFunc(got, want, bytes.Equal)
}

func (x *suite) symlinks(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 10)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	c.advance(time.Minute)
	l, err := s.Symlink(ctx, v.ID, d.ID, "l", "../target/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if l.Kind != meta.Symlink || l.Target != "../target/file.txt" || l.Size != 18 || l.Mode != 0o777 || l.Content != nil || !l.MTime.Equal(c.now()) {
		t.Fatalf("Symlink = %+v", l)
	}
	if got, _ := s.Get(ctx, d.ID); !got.MTime.Equal(c.now()) {
		t.Fatal("adding a link did not touch the parent's mtime")
	}
	for _, get := range []func() (meta.Inode, error){
		func() (meta.Inode, error) { return s.Get(ctx, l.ID) },
		func() (meta.Inode, error) { return s.Lookup(ctx, d.ID, "l") },
		func() (meta.Inode, error) {
			kids, err := s.Children(ctx, d.ID)
			if err != nil || len(kids) != 1 {
				return meta.Inode{}, err
			}
			return kids[0], nil
		},
	} {
		if got, err := get(); err != nil || got.Kind != meta.Symlink || got.Target != l.Target || got.Size != l.Size {
			t.Fatalf("read back = %+v, %v", got, err)
		}
	}
	if _, err := s.Symlink(ctx, v.ID, d.ID, "l", "x"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("duplicate link name: %v", err)
	}
	if _, err := s.Symlink(ctx, v.ID, l.ID, "x", "y"); !errors.Is(err, meta.ErrNotDir) {
		t.Fatalf("link under a link: %v", err)
	}
	if _, err := s.Symlink(ctx, v.ID, 999, "x", "y"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("link under a missing directory: %v", err)
	}
	// A link's size is not file content: it counts for no quota, even a
	// full one, and deleting it gives nothing back.
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	publish(t, s, v, f, 10, bid(1))
	long, err := s.Symlink(ctx, v.ID, v.Root, "long", strings.Repeat("x", 4000))
	if err != nil || used(t, s, v) != 10 {
		t.Fatalf("link in a full volume: %v, %d used", err, used(t, s, v))
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{long.ID, l.ID}})
	if used(t, s, v) != 10 {
		t.Fatalf("deleting links: %d used", used(t, s, v))
	}
	if _, err := s.Get(ctx, l.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted link: %v", err)
	}
	checkRefs(t, s)
}

func (x *suite) extendedAttributes(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	if got := xattrs(t, s, f.ID); got != nil {
		t.Fatalf("a new file has attributes %v", got)
	}
	mt := time.Date(2021, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := s.SetAttr(ctx, f.ID, 0o644, mt); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Minute)
	if err := s.SetXattr(ctx, f.ID, "user.b", []byte("two"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	if err := s.SetXattr(ctx, f.ID, "user.a", nil, meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	if err := s.SetXattr(ctx, d.ID, "user.on-a-directory", []byte{0, 1, 2}, meta.XattrCreate); err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"user.a": {}, "user.b": []byte("two")}
	if got := xattrs(t, s, f.ID); !sameXattrs(got, want) {
		t.Fatalf("attributes = %q, want %q", got, want)
	}
	if n, _ := s.Get(ctx, f.ID); !n.MTime.Equal(mt) || !n.CTime.Equal(c.now()) {
		t.Fatalf("setting an attribute: mtime %v, ctime %v", n.MTime, n.CTime)
	}
	if kids, _ := s.Children(ctx, v.Root); len(kids) != 2 || !sameXattrs(kids[1].Xattrs, want) ||
		!sameXattrs(kids[0].Xattrs, map[string][]byte{"user.on-a-directory": {0, 1, 2}}) {
		t.Fatalf("listed attributes = %+v", kids)
	}

	// Create and replace.
	if err := s.SetXattr(ctx, f.ID, "user.b", []byte("x"), meta.XattrCreate); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("create over an attribute: %v", err)
	}
	if err := s.SetXattr(ctx, f.ID, "user.c", []byte("x"), meta.XattrReplace); !errors.Is(err, meta.ErrNoAttr) {
		t.Fatalf("replace a missing attribute: %v", err)
	}
	if err := s.SetXattr(ctx, f.ID, "user.b", []byte("three"), meta.XattrReplace); err != nil {
		t.Fatal(err)
	}
	if got := xattrs(t, s, f.ID); string(got["user.b"]) != "three" {
		t.Fatalf("replaced value = %q", got["user.b"])
	}

	// Remove.
	if err := s.RemoveXattr(ctx, f.ID, "user.zzz"); !errors.Is(err, meta.ErrNoAttr) {
		t.Fatalf("remove a missing attribute: %v", err)
	}
	if err := s.RemoveXattr(ctx, f.ID, "user.a"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveXattr(ctx, f.ID, "user.b"); err != nil {
		t.Fatal(err)
	}
	if got := xattrs(t, s, f.ID); len(got) != 0 {
		t.Fatalf("after removing all: %q", got)
	}
	if err := s.SetXattr(ctx, 999, "user.a", nil, meta.XattrAny); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("set on a missing inode: %v", err)
	}
	if err := s.RemoveXattr(ctx, 999, "user.a"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("remove from a missing inode: %v", err)
	}

	// Room: names and values, plus a byte each, up to XattrSpace.
	big := make([]byte, meta.XattrSpace-len("user.big")-1)
	if err := s.SetXattr(ctx, f.ID, "user.big", big, meta.XattrAny); err != nil {
		t.Fatalf("an attribute that fills the room exactly: %v", err)
	}
	if err := s.SetXattr(ctx, f.ID, "user.x", nil, meta.XattrAny); !errors.Is(err, meta.ErrAttrSpace) {
		t.Fatalf("one more attribute: %v", err)
	}
	if err := s.SetXattr(ctx, f.ID, "user.big", append(big, 0), meta.XattrAny); !errors.Is(err, meta.ErrAttrSpace) {
		t.Fatalf("a value one byte too long: %v", err)
	}
	if got := xattrs(t, s, f.ID); len(got) != 1 || len(got["user.big"]) != len(big) {
		t.Fatal("a failed set changed the attributes")
	}
	if err := s.SetXattr(ctx, f.ID, "user.big", []byte("small"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	if err := s.SetXattr(ctx, f.ID, "user.x", nil, meta.XattrAny); err != nil {
		t.Fatalf("after shrinking: %v", err)
	}

	// Attributes move with a rename and go with a delete.
	mustApply(t, s, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: f.ID, NewParent: d.ID, NewName: "g"}})
	if n, err := s.Lookup(ctx, d.ID, "g"); err != nil || len(n.Xattrs) != 2 {
		t.Fatalf("renamed = %+v, %v", n, err)
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{f.ID}})
	checkRefs(t, s)
}

// linksAndAttributesInSnapshots checks that a snapshot shows links and
// attributes as they were, and a restore brings them back.
func (x *suite) linksAndAttributesInSnapshots(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	f := mustCreate(t, s, v, d.ID, "f", meta.File)
	publish(t, s, v, f, 10, bid(1))
	l, err := s.Symlink(ctx, v.ID, d.ID, "l", "f")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetXattr(ctx, f.ID, "user.colour", []byte("red"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	if err := s.SetXattr(ctx, d.ID, "user.dir", []byte("1"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	sn := take(t, s, v)
	at := sn.View()

	// Changed attributes, a removed one, and a link replaced by another.
	if err := s.SetXattr(ctx, f.ID, "user.colour", []byte("blue"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveXattr(ctx, d.ID, "user.dir"); err != nil {
		t.Fatal(err)
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{l.ID}})
	if _, err := s.Symlink(ctx, v.ID, d.ID, "l", "elsewhere"); err != nil {
		t.Fatal(err)
	}

	thenF, err := s.GetAt(ctx, at, f.ID)
	if err != nil || string(thenF.Xattrs["user.colour"]) != "red" {
		t.Fatalf("file then = %+v, %v", thenF, err)
	}
	if nowF := xattrs(t, s, f.ID); string(nowF["user.colour"]) != "blue" {
		t.Fatalf("file now = %q", nowF)
	}
	thenD, err := s.GetAt(ctx, at, d.ID)
	if err != nil || string(thenD.Xattrs["user.dir"]) != "1" {
		t.Fatalf("directory then = %+v, %v", thenD, err)
	}
	thenL, err := s.LookupAt(ctx, at, d.ID, "l")
	if err != nil || thenL.ID != l.ID || thenL.Kind != meta.Symlink || thenL.Target != "f" {
		t.Fatalf("link then = %+v, %v", thenL, err)
	}
	kids, err := s.ChildrenAt(ctx, at, d.ID)
	if err != nil || !slices.Equal(names(kids), []string{"f", "l"}) || kids[1].Target != "f" || string(kids[0].Xattrs["user.colour"]) != "red" {
		t.Fatalf("listing then = %+v, %v", kids, err)
	}

	// Restoring the directory beside the live one copies both back.
	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: v.Root, Name: "d2"}})
	d2, err := s.Lookup(ctx, v.Root, "d2")
	if err != nil || string(d2.Xattrs["user.dir"]) != "1" {
		t.Fatalf("restored directory = %+v, %v", d2, err)
	}
	f2, err := s.Lookup(ctx, d2.ID, "f")
	if err != nil || string(f2.Xattrs["user.colour"]) != "red" || f2.Size != 10 {
		t.Fatalf("restored file = %+v, %v", f2, err)
	}
	l2, err := s.Lookup(ctx, d2.ID, "l")
	if err != nil || l2.ID == l.ID || l2.Kind != meta.Symlink || l2.Target != "f" || l2.Size != 1 {
		t.Fatalf("restored link = %+v, %v", l2, err)
	}
	if used(t, s, v) != 20 {
		t.Fatalf("after restore: %d used", used(t, s, v))
	}
	// The restored attributes are the copy's own.
	if err := s.SetXattr(ctx, f2.ID, "user.colour", []byte("green"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	if then, _ := s.GetAt(ctx, at, f.ID); string(then.Xattrs["user.colour"]) != "red" {
		t.Fatal("changing a restored copy changed the snapshot")
	}
	checkRefs(t, s)
	if err := s.DeleteSnapshot(ctx, sn.ID); err != nil {
		t.Fatal(err)
	}
	checkRefs(t, s)
}

// concurrentXattrs has writers set attributes of one inode at once, while
// snapshots are taken: none may be lost, and each snapshot sees a set some
// moment had.
func (x *suite) concurrentXattrs(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	const writers, each = 8, 20
	var wg sync.WaitGroup
	errs := make(chan error, writers*each+10)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if err := s.SetXattr(ctx, f.ID, fmt.Sprintf("user.w%d.%d", w, i), []byte{byte(i)}, meta.XattrCreate); err != nil {
					errs <- err
				}
			}
		}()
	}
	var snaps []meta.Snapshot
	for range 10 {
		sn, err := s.TakeSnapshot(ctx, v.ID, "", false, time.Time{})
		if err != nil {
			errs <- err
		}
		snaps = append(snaps, sn)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := xattrs(t, s, f.ID); len(got) != writers*each {
		t.Fatalf("%d attributes, want %d", len(got), writers*each)
	}
	prev := -1
	for _, sn := range snaps {
		n, err := s.GetAt(ctx, sn.View(), f.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(n.Xattrs) < prev {
			t.Fatalf("a later snapshot has fewer attributes: %d after %d", len(n.Xattrs), prev)
		}
		prev = len(n.Xattrs)
	}
	checkRefs(t, s)
}
