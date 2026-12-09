package metatest

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Owners and ACLs (ADR-0026). The store keeps ACLs encoded and opaque; any
// bytes will do here.

var (
	aclA = []byte("acl: alice full control")
	aclB = []byte("acl: staff read")
)

func mustNew(t *testing.T, s meta.Store, v meta.Volume, parent int64, name string, n meta.New) meta.Inode {
	t.Helper()
	in, err := s.CreateNew(ctx, v.ID, parent, name, n)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func aclOf(t *testing.T, s meta.Store, n meta.Inode) []byte {
	t.Helper()
	if n.ACLID == 0 {
		return nil
	}
	b, err := s.ACL(ctx, n.ACLID)
	if err != nil {
		t.Fatalf("ACL of inode %d (%d): %v", n.ID, n.ACLID, err)
	}
	return b
}

func (x *suite) owners(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustNew(t, s, v, v.Root, "d", meta.New{Kind: meta.Dir, Mode: 0o755, Owner: 100001, Group: 200001, ACL: aclA})
	f := mustNew(t, s, v, d.ID, "f", meta.New{Kind: meta.File, Mode: 0o644, Owner: 100002, ACL: aclA})
	l := mustNew(t, s, v, d.ID, "l", meta.New{Kind: meta.Symlink, Target: "f", Owner: 100002})
	plain := mustCreate(t, s, v, v.Root, "plain", meta.File)
	if d.Owner != 100001 || d.Group != 200001 || d.ACLID == 0 || f.ACLID != d.ACLID {
		t.Fatalf("created = %+v, %+v; one ACL, stored once", d, f)
	}
	if l.Kind != meta.Symlink || l.Target != "f" || l.Size != 1 || l.Mode != 0o777 || l.ACLID != 0 {
		t.Fatalf("a link made with CreateNew = %+v", l)
	}
	if plain.Owner != 0 || plain.Group != 0 || plain.ACLID != 0 {
		t.Fatalf("an inode made without = %+v", plain)
	}
	// Every read has them.
	got, _ := s.Get(ctx, f.ID)
	if got.Owner != 100002 || got.ACLID != f.ACLID || !bytes.Equal(aclOf(t, s, got), aclA) {
		t.Errorf("Get = %+v", got)
	}
	if got, _ := s.Lookup(ctx, v.Root, "d"); got.Owner != 100001 || got.Group != 200001 || got.ACLID != d.ACLID {
		t.Errorf("Lookup = %+v", got)
	}
	if kids, _ := s.Children(ctx, d.ID); len(kids) != 2 || kids[0].Owner != 100002 || kids[0].ACLID != f.ACLID {
		t.Errorf("Children = %+v", kids)
	}

	// SetOwner and SetACL touch the change time and nothing else.
	c.advance(1)
	if err := s.SetOwner(ctx, f.ID, 100003, 200002); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Get(ctx, f.ID)
	if got.Owner != 100003 || got.Group != 200002 || !got.CTime.Equal(c.now()) || !got.MTime.Equal(f.MTime) || got.ACLID != f.ACLID {
		t.Errorf("after SetOwner = %+v", got)
	}
	c.advance(1)
	n, err := s.SetACL(ctx, f.ID, aclB)
	if err != nil || n.ACLID == 0 || n.ACLID == d.ACLID || !bytes.Equal(aclOf(t, s, n), aclB) || !n.CTime.Equal(c.now()) || n.Owner != 100003 || n.Name != "f" {
		t.Fatalf("SetACL = %+v, %v", n, err)
	}
	b := n.ACLID
	// The same ACL again keeps its id; removing every use removes it.
	if n, _ := s.SetACL(ctx, plain.ID, aclB); n.ACLID != b {
		t.Errorf("the same ACL got another id: %d, %d", n.ACLID, b)
	}
	if n, err := s.SetACL(ctx, plain.ID, nil); err != nil || n.ACLID != 0 {
		t.Errorf("removing an ACL = %+v, %v", n, err)
	}
	if !bytes.Equal(aclOf(t, s, n), aclB) {
		t.Error("an ACL still in use went with another use")
	}
	s.SetACL(ctx, f.ID, aclA)
	if _, err := s.ACL(ctx, b); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an ACL nothing uses = %v", err)
	}
	// And its id is never another's.
	if n, _ := s.SetACL(ctx, plain.ID, []byte("acl: new")); n.ACLID == b || n.ACLID <= d.ACLID {
		t.Errorf("a new ACL took id %d (old %d, %d)", n.ACLID, b, d.ACLID)
	}
	// Deleting an inode releases its ACL.
	other := mustNew(t, s, v, v.Root, "other", meta.New{Kind: meta.File, ACL: []byte("acl: other")})
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: v.Root, Name: "other"}}})
	if _, err := s.ACL(ctx, other.ACLID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a deleted inode's ACL = %v", err)
	}
	// A hard link is the same file: its owner and ACL.
	mustLink(t, s, v, f, v.Root, "f2")
	if g, _ := s.Lookup(ctx, v.Root, "f2"); g.ID != f.ID || g.Owner != 100003 || g.ACLID != d.ACLID {
		t.Errorf("through a hard link = %+v", g)
	}
	for name, err := range map[string]error{
		"SetOwner": s.SetOwner(ctx, 999, 1, 1),
		"SetACL":   func() error { _, err := s.SetACL(ctx, 999, aclA); return err }(),
		"ACL":      func() error { _, err := s.ACL(ctx, 999); return err }(),
		"CreateNew": func() error {
			_, err := s.CreateNew(ctx, v.ID, f.ID, "x", meta.New{Kind: meta.File})
			return err
		}(),
	} {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, meta.ErrNotDir) {
			t.Errorf("%s on a missing inode: %v", name, err)
		}
	}
	checkRefs(t, s)
}

// ownersInSnapshots: a snapshot sees the owners and ACLs it saw, and keeps
// their ACLs until it goes; restores bring them back.
func (x *suite) ownersInSnapshots(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	d := mustNew(t, s, v, v.Root, "d", meta.New{Kind: meta.Dir, Mode: 0o755, Owner: 100001, ACL: aclA})
	f := mustNew(t, s, v, d.ID, "f", meta.New{Kind: meta.File, Owner: 100001, Group: 200001, ACL: aclA})
	sn := take(t, s, v)
	at := sn.View()
	if err := s.SetOwner(ctx, f.ID, 100002, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetACL(ctx, f.ID, aclB); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetACL(ctx, d.ID, nil); err != nil {
		t.Fatal(err)
	}
	old, err := s.LookupAt(ctx, at, d.ID, "f")
	if err != nil || old.Owner != 100001 || old.Group != 200001 || !bytes.Equal(aclOf(t, s, old), aclA) {
		t.Fatalf("the snapshot's f = %+v, %v", old, err)
	}
	if od, _ := s.GetAt(ctx, at, d.ID); !bytes.Equal(aclOf(t, s, od), aclA) {
		t.Errorf("the snapshot's d = %+v", od)
	}
	if kids, _ := s.ChildrenAt(ctx, at, d.ID); len(kids) != 1 || kids[0].Owner != 100001 || kids[0].ACLID != old.ACLID {
		t.Errorf("ChildrenAt = %+v", kids)
	}
	// Restoring copies the snapshot's owner, group and ACL.
	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: at, Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: v.Root, Name: "back"}})
	back, _ := s.Lookup(ctx, v.Root, "back")
	bf, _ := s.Lookup(ctx, back.ID, "f")
	if back.Owner != 100001 || !bytes.Equal(aclOf(t, s, back), aclA) || bf.Owner != 100001 || bf.Group != 200001 || !bytes.Equal(aclOf(t, s, bf), aclA) {
		t.Errorf("restored = %+v, %+v", back, bf)
	}
	checkRefs(t, s)
	// The snapshot alone kept aclA's first use alive; with the restore's
	// copies gone and the snapshot deleted, nothing has it.
	mustApply(t, s, meta.Change{Volume: v.ID, Unlink: []meta.Name{{Parent: v.Root, Name: "back"}}})
	if err := s.DeleteSnapshot(ctx, sn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ACL(ctx, old.ACLID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an ACL only a deleted snapshot used = %v", err)
	}
	// Dropping a volume drops its ACLs, live and kept.
	g := mustNew(t, s, v, v.Root, "g", meta.New{Kind: meta.File, ACL: []byte("acl: g")})
	take(t, s, v)
	s.SetACL(ctx, g.ID, []byte("acl: g2"))
	mustApply(t, s, meta.Change{Volume: v.ID, DropVolume: true})
	for _, id := range []int64{g.ACLID, g.ACLID + 1} {
		if _, err := s.ACL(ctx, id); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("ACL %d of a dropped volume = %v", id, err)
		}
	}
}

// concurrentOwners changes owners and ACLs while snapshots are taken and
// deleted: no change is lost and every ACL an inode or snapshot names can
// be read.
func (x *suite) concurrentOwners(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	const workers, rounds = 4, 30
	files := make([]meta.Inode, workers)
	for w := range files {
		files[w] = mustNew(t, s, v, v.Root, fmt.Sprint("f", w), meta.New{Kind: meta.File, ACL: aclA})
	}
	var wg sync.WaitGroup
	errs := make(chan error, workers+1)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range rounds {
				acl := []byte(fmt.Sprintf("acl %d", i%3)) // shared between workers
				if _, err := s.SetACL(ctx, files[w].ID, acl); err != nil {
					errs <- err
					return
				}
				if err := s.SetOwner(ctx, files[w].ID, int64(100000+i), int64(w)); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range rounds / 3 {
			sn, err := s.TakeSnapshot(ctx, v.ID, "", false, time.Time{})
			if err != nil {
				errs <- err
				return
			}
			kids, err := s.ChildrenAt(ctx, sn.View(), v.Root)
			if err != nil {
				errs <- err
				return
			}
			for _, n := range kids {
				if _, err := s.ACL(ctx, n.ACLID); err != nil {
					errs <- fmt.Errorf("a snapshot's ACL %d: %w", n.ACLID, err)
				}
			}
			if err := s.DeleteSnapshot(ctx, sn.ID); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for w, f := range files {
		n, _ := s.Get(ctx, f.ID)
		if n.Owner != int64(100000+rounds-1) || n.Group != int64(w) || string(aclOf(t, s, n)) != fmt.Sprintf("acl %d", (rounds-1)%3) {
			t.Errorf("f%d = %+v", w, n)
		}
	}
	checkRefs(t, s)
}
