package metatest

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Hard links (ADR-0025): names apart from inodes. An inode goes with its
// last name; until then its content, blocks and usage are one file's.

func mustLink(t *testing.T, s meta.Store, v meta.Volume, n meta.Inode, parent int64, name string) meta.Inode {
	t.Helper()
	got, err := s.Link(ctx, v.ID, n.ID, parent, name)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func namesOf(t *testing.T, s meta.Store, id int64) []meta.Name {
	t.Helper()
	ns, err := s.Names(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return ns
}

func (x *suite) hardLinks(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	e := mustCreate(t, s, v, v.Root, "e", meta.Dir)
	f := mustCreate(t, s, v, d.ID, "f", meta.File)
	publish(t, s, v, f, 10, bid(1))
	if f, _ := s.Get(ctx, f.ID); f.Links != 1 {
		t.Fatalf("a new file has %d links", f.Links)
	}
	if root, _ := s.Get(ctx, v.Root); root.Links != 0 || root.Parent != 0 || root.Name != "" {
		t.Fatalf("the root = %+v", root)
	}
	if dir, _ := s.Get(ctx, d.ID); dir.Links != 1 {
		t.Fatalf("a directory has %d links", dir.Links)
	}

	c.advance(time.Minute)
	g := mustLink(t, s, v, f, e.ID, "g")
	if g.ID != f.ID || g.Parent != e.ID || g.Name != "g" || g.Links != 2 || !bytes.Equal(g.Content, content(bid(1))) || !g.CTime.Equal(c.now()) {
		t.Fatalf("Link = %+v", g)
	}
	if dir, _ := s.Get(ctx, e.ID); !dir.MTime.Equal(c.now()) {
		t.Fatal("linking did not touch the directory")
	}
	if got := namesOf(t, s, f.ID); !slices.Equal(got, []meta.Name{{Parent: d.ID, Name: "f"}, {Parent: e.ID, Name: "g"}}) {
		t.Fatalf("Names = %v", got)
	}
	if got, err := s.Get(ctx, f.ID); err != nil || got.Parent != d.ID || got.Name != "f" || got.Links != 2 {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if kids, _ := s.Children(ctx, e.ID); len(kids) != 1 || kids[0].ID != f.ID || kids[0].Name != "g" || kids[0].Links != 2 {
		t.Fatalf("Children = %+v", kids)
	}
	if used(t, s, v) != 10 || refs(t, s, bid(1)) != 1 {
		t.Fatalf("two names: %d used, %d references", used(t, s, v), refs(t, s, bid(1)))
	}

	// What cannot be linked.
	other := mustVolume(t, s, "other", 0)
	for name, tc := range map[string]struct {
		vol, id, parent int64
		name            string
		want            error
	}{
		"a directory":         {v.ID, d.ID, e.ID, "d2", fs.ErrPermission},
		"the root":            {v.ID, v.Root, e.ID, "r", meta.ErrLinkDir},
		"a taken name":        {v.ID, f.ID, d.ID, "f", fs.ErrExist},
		"under a file":        {v.ID, f.ID, f.ID, "x", meta.ErrNotDir},
		"a missing inode":     {v.ID, 999, e.ID, "x", fs.ErrNotExist},
		"another volume's":    {other.ID, f.ID, other.Root, "x", fs.ErrNotExist},
		"into another volume": {v.ID, f.ID, other.Root, "x", fs.ErrNotExist},
	} {
		if _, err := s.Link(ctx, tc.vol, tc.id, tc.parent, tc.name); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if _, err := s.Names(ctx, 999); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Names of nothing: %v", err)
	}
	if got := namesOf(t, s, v.Root); len(got) != 0 {
		t.Fatalf("the root's names: %v", got)
	}

	// One file's content, whichever name wrote it.
	publish(t, s, v, g, 20, bid(2))
	if got, _ := s.Lookup(ctx, d.ID, "f"); got.Size != 20 || !bytes.Equal(got.Content, content(bid(2))) {
		t.Fatalf("through the other name: %+v", got)
	}

	// Unlinking a name leaves the file under the others.
	c.advance(time.Minute)
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: d.ID, Name: "f"}}})
	if _, err := s.Lookup(ctx, d.ID, "f"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the unlinked name: %v", err)
	}
	got, err := s.Get(ctx, f.ID)
	if err != nil || got.Links != 1 || got.Parent != e.ID || got.Name != "g" || !got.CTime.Equal(c.now()) {
		t.Fatalf("after unlinking one name: %+v, %v", got, err)
	}
	if used(t, s, v) != 20 || refs(t, s, bid(2)) != 1 {
		t.Fatalf("after unlinking one name: %d used, %d references", used(t, s, v), refs(t, s, bid(2)))
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: d.ID, Name: "f"}}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unlinking a name twice: %v", err)
	}
	// ...and the last name takes it.
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: e.ID, Name: "g"}}})
	if _, err := s.Get(ctx, f.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an inode without names: %v", err)
	}
	if used(t, s, v) != 0 || refs(t, s, bid(2)) != 0 {
		t.Fatalf("after the last name: %d used, %d references", used(t, s, v), refs(t, s, bid(2)))
	}

	// Delete takes every name.
	h := mustCreate(t, s, v, d.ID, "h", meta.File)
	publish(t, s, v, h, 5, bid(3))
	mustLink(t, s, v, h, e.ID, "h2")
	mustLink(t, s, v, h, d.ID, "h3")
	mustApply(t, s, meta.Change{Volume: v.ID, Delete: []int64{h.ID}})
	if _, err := s.Get(ctx, h.ID); !errors.Is(err, fs.ErrNotExist) || used(t, s, v) != 0 {
		t.Fatalf("Delete of a linked file: %v, %d used", err, used(t, s, v))
	}

	// A directory's delete takes the names below it; a file named
	// elsewhere too stays.
	xd := mustCreate(t, s, v, d.ID, "x", meta.Dir)
	in := mustCreate(t, s, v, xd.ID, "in", meta.File)
	both := mustCreate(t, s, v, xd.ID, "both", meta.File)
	publish(t, s, v, in, 1, bid(4))
	publish(t, s, v, both, 2, bid(5))
	mustLink(t, s, v, both, e.ID, "outside")
	mustLink(t, s, v, in, xd.ID, "in-again")
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: d.ID, Name: "x"}}})
	if _, err := s.Get(ctx, in.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file named only inside: %v", err)
	}
	if got, err := s.Lookup(ctx, e.ID, "outside"); err != nil || got.ID != both.ID || got.Links != 1 {
		t.Fatalf("a file named outside too = %+v, %v", got, err)
	}
	if used(t, s, v) != 2 || refs(t, s, bid(4)) != 0 || refs(t, s, bid(5)) != 1 {
		t.Fatalf("after the directory: %d used", used(t, s, v))
	}
	checkRefs(t, s)
}

func (x *suite) renamingLinks(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	mustLink(t, s, v, f, d.ID, "g")

	// Which name moves must be said.
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: f.ID, NewParent: d.ID, NewName: "h"}}); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("an unnamed rename of a linked file: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: f.ID, OldParent: d.ID, OldName: "nope", NewParent: d.ID, NewName: "h"}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a rename of a missing name: %v", err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: d.ID, OldParent: v.Root, OldName: "f", NewParent: d.ID, NewName: "h"}}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a rename of another inode's name: %v", err)
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: f.ID, OldParent: d.ID, OldName: "g", NewParent: v.Root, NewName: "h"}})
	if got := namesOf(t, s, f.ID); !slices.Equal(got, []meta.Name{{Parent: v.Root, Name: "f"}, {Parent: v.Root, Name: "h"}}) {
		t.Fatalf("after the rename: %v", got)
	}
	// A rename onto a name, replacing it, as vfs asks.
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: v.Root, Name: "f"}},
		Rename: &meta.RenameUpdate{Inode: f.ID, OldParent: v.Root, OldName: "h", NewParent: v.Root, NewName: "f"}})
	if got := namesOf(t, s, f.ID); !slices.Equal(got, []meta.Name{{Parent: v.Root, Name: "f"}}) {
		t.Fatalf("after renaming over its other name: %v", got)
	}
	checkRefs(t, s)
}

// hardLinksInSnapshots: a snapshot sees the names it saw, and a restore
// keeps the names of one file together.
func (x *suite) hardLinksInSnapshots(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	f := mustCreate(t, s, v, d.ID, "a", meta.File)
	publish(t, s, v, f, 10, bid(1))
	mustLink(t, s, v, f, d.ID, "b")
	mustLink(t, s, v, f, v.Root, "z")
	sn := take(t, s, v)
	at := sn.View()

	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: d.ID, Name: "a"}}})
	mustLink(t, s, v, f, d.ID, "c")
	publish(t, s, v, f, 20, bid(2))

	kids, err := s.ChildrenAt(ctx, at, d.ID)
	if err != nil || !slices.Equal(names(kids), []string{"a", "b"}) || kids[0].ID != f.ID || kids[0].Links != 3 || kids[1].Size != 10 {
		t.Fatalf("the snapshot's d = %+v, %v", kids, err)
	}
	if got, err := s.LookupAt(ctx, at, d.ID, "a"); err != nil || got.ID != f.ID || got.Name != "a" || got.Links != 3 {
		t.Fatalf("LookupAt = %+v, %v", got, err)
	}
	if _, err := s.LookupAt(ctx, at, d.ID, "c"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a later name in the snapshot: %v", err)
	}
	if got, err := s.NamesAt(ctx, at, f.ID); err != nil || !slices.Equal(got, []meta.Name{{Parent: v.Root, Name: "z"}, {Parent: d.ID, Name: "a"}, {Parent: d.ID, Name: "b"}}) && !slices.Equal(got, []meta.Name{{Parent: d.ID, Name: "a"}, {Parent: d.ID, Name: "b"}, {Parent: v.Root, Name: "z"}}) {
		t.Fatalf("NamesAt = %v, %v", got, err)
	}
	if got, _ := s.GetAt(ctx, at, f.ID); got.Links != 3 || got.Size != 10 {
		t.Fatalf("GetAt = %+v", got)
	}
	if got := namesOf(t, s, f.ID); len(got) != 3 {
		t.Fatalf("live names = %v", got)
	}

	// d restored beside: a and b are one copy; z, outside d, is not
	// restored.
	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: v.Root, Name: "d2"}})
	d2, err := s.Lookup(ctx, v.Root, "d2")
	if err != nil {
		t.Fatal(err)
	}
	a2, _ := s.Lookup(ctx, d2.ID, "a")
	b2, _ := s.Lookup(ctx, d2.ID, "b")
	if a2.ID == f.ID || a2.ID != b2.ID || a2.Links != 2 || a2.Size != 10 {
		t.Fatalf("restored names: %+v, %+v", a2, b2)
	}
	if used(t, s, v) != 20+10 {
		t.Fatalf("the restored file counts %d", used(t, s, v)-20)
	}

	// The whole volume in place, from the snapshot's root names: one file
	// again, with its three names.
	live, _ := s.Children(ctx, v.Root)
	then, _ := s.ChildrenAt(ctx, at, v.Root)
	var del []meta.Name
	var src []meta.Name
	for _, k := range live {
		del = append(del, meta.Name{Parent: v.Root, Name: k.Name})
	}
	for _, k := range then {
		src = append(src, meta.Name{Parent: v.Root, Name: k.Name})
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: del, Restore: &meta.RestoreUpdate{From: at, Sources: src, Into: v.Root}})
	nd, _ := s.Lookup(ctx, v.Root, "d")
	na, _ := s.Lookup(ctx, nd.ID, "a")
	nz, _ := s.Lookup(ctx, v.Root, "z")
	if na.ID != nz.ID || na.Links != 3 || used(t, s, v) != 10 {
		t.Fatalf("the restored volume: %+v, %+v, %d used", na, nz, used(t, s, v))
	}
	checkRefs(t, s)
	if err := s.DeleteSnapshot(ctx, sn.ID); err != nil {
		t.Fatal(err)
	}
	checkRefs(t, s)
}

// concurrentLinks has writers add and remove names of one file while its
// content changes and snapshots are taken: the names left are counted
// exactly, and the bookkeeping adds up.
func (x *suite) concurrentLinks(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	const writers, each = 6, 15
	var wg sync.WaitGroup
	errs := make(chan error, writers*each*2+100)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				name := fmt.Sprintf("w%d-%d", w, i)
				if _, err := s.Link(ctx, v.ID, f.ID, v.Root, name); err != nil {
					errs <- err
					continue
				}
				if i%3 == 0 { // keep every third
					continue
				}
				if err := s.Apply(ctx, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: v.Root, Name: name}}}); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 10 {
			if err := tryPublish(s, v, f, int64(i+1), bid(byte(100+i))); err != nil && !errors.Is(err, meta.ErrConflict) {
				errs <- err
			}
			if _, err := s.TakeSnapshot(ctx, v.ID, "", false, time.Time{}); err != nil {
				errs <- err
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	kept := 1 + writers*((each+2)/3)
	if got, err := s.Get(ctx, f.ID); err != nil || got.Links != kept || len(namesOf(t, s, f.ID)) != kept {
		t.Fatalf("%d links, want %d: %v", got.Links, kept, err)
	}
	checkRefs(t, s)
}

func upOf(t *testing.T, s meta.Store, id int64) (int64, [][]meta.Name) {
	t.Helper()
	vol, up, err := s.NamesUp(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return vol, up
}

func sameUp(a, b [][]meta.Name) bool {
	return slices.EqualFunc(a, b, func(x, y []meta.Name) bool { return slices.Equal(x, y) })
}

// namesUp: the way up from each of an inode's names, for its paths.
func (x *suite) namesUp(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustCreate(t, s, v, v.Root, "d", meta.Dir)
	e := mustCreate(t, s, v, v.Root, "e", meta.Dir)
	sub := mustCreate(t, s, v, d.ID, "s", meta.Dir)
	f := mustCreate(t, s, v, sub.ID, "f", meta.File)
	mustLink(t, s, v, f, e.ID, "g")

	if vol, up := upOf(t, s, f.ID); vol != v.ID || !sameUp(up, [][]meta.Name{
		{{Parent: e.ID, Name: "g"}, {Parent: v.Root, Name: "e"}},
		{{Parent: sub.ID, Name: "f"}, {Parent: d.ID, Name: "s"}, {Parent: v.Root, Name: "d"}},
	}) {
		t.Fatalf("a file with two names: volume %d, %v", vol, up)
	}
	if vol, up := upOf(t, s, d.ID); vol != v.ID || !sameUp(up, [][]meta.Name{{{Parent: v.Root, Name: "d"}}}) {
		t.Fatalf("a directory in the root: volume %d, %v", vol, up)
	}
	for name, id := range map[string]int64{"the root": v.Root, "a missing inode": f.ID + 1000} {
		if vol, up := upOf(t, s, id); vol != 0 || len(up) != 0 {
			t.Fatalf("%s: volume %d, %v", name, vol, up)
		}
	}

	// Moving a directory moves what is below it.
	mustApply(t, s, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: sub.ID, OldParent: d.ID, OldName: "s", NewParent: e.ID, NewName: "t"}})
	if _, up := upOf(t, s, f.ID); !sameUp(up, [][]meta.Name{
		{{Parent: e.ID, Name: "g"}, {Parent: v.Root, Name: "e"}},
		{{Parent: sub.ID, Name: "f"}, {Parent: e.ID, Name: "t"}, {Parent: v.Root, Name: "e"}},
	}) {
		t.Fatalf("after moving its folder: %v", up)
	}

	// Another volume's inode says so.
	w := mustVolume(t, s, "w", 0)
	h := mustCreate(t, s, w, w.Root, "h", meta.File)
	if vol, up := upOf(t, s, h.ID); vol != w.ID || !sameUp(up, [][]meta.Name{{{Parent: w.Root, Name: "h"}}}) {
		t.Fatalf("another volume's file: volume %d, %v", vol, up)
	}

	// An inode whose last name went has none.
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: e.ID, Name: "g"}}})
	if _, up := upOf(t, s, f.ID); !sameUp(up, [][]meta.Name{
		{{Parent: sub.ID, Name: "f"}, {Parent: e.ID, Name: "t"}, {Parent: v.Root, Name: "e"}},
	}) {
		t.Fatalf("after removing a name: %v", up)
	}
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: sub.ID, Name: "f"}}})
	if vol, up := upOf(t, s, f.ID); vol != 0 || len(up) != 0 {
		t.Fatalf("after removing the last name: volume %d, %v", vol, up)
	}
}
