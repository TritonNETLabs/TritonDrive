package metatest

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Copies in a volume (ADR-0062): a restore from the live view, the copies
// belonging to whoever copies.

// inherited stands for an ACL's inheritance: what the store keeps is
// opaque to it.
func inherited(parent []byte, dir bool, owner, group int64) ([]byte, error) {
	return fmt.Appendf(nil, "[%s] dir=%v owner=%d group=%d", parent, dir, owner, group), nil
}

func (x *suite) liveCopies(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	if err := s.SetOwner(ctx, v.Root, 1, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetACL(ctx, v.Root, aclA); err != nil {
		t.Fatal(err)
	}
	d := mustNew(t, s, v, v.Root, "d", meta.New{Kind: meta.Dir, Mode: 0o750, Owner: 2, Group: 60, ACL: aclB})
	sub := mustNew(t, s, v, d.ID, "sub", meta.New{Kind: meta.Dir, Owner: 2, Group: 60, ACL: aclB})
	f := mustNew(t, s, v, d.ID, "f", meta.New{Kind: meta.File, Mode: 0o640, Owner: 2, Group: 60, ACL: aclB})
	g := mustNew(t, s, v, sub.ID, "g", meta.New{Kind: meta.File, Owner: 3, Group: 60})
	publish(t, s, v, f, 10, bid(1))
	publish(t, s, v, g, 20, bid(2))
	mustLink(t, s, v, f, sub.ID, "f-again")
	if err := s.SetXattr(ctx, f.ID, "user.tag", []byte("blue"), meta.XattrAny); err != nil {
		t.Fatal(err)
	}
	f, _ = s.Get(ctx, f.ID)
	as := &meta.Ownership{Owner: 7, Inherit: inherited}

	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: meta.Live(v.ID), Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: v.Root, Name: "d2", As: as}})
	d2, err := s.Lookup(ctx, v.Root, "d2")
	if err != nil || d2.ID == d.ID || d2.Owner != 7 || d2.Group != 50 || d2.Mode != 0o750 {
		t.Fatalf("copied folder = %+v, %v", d2, err)
	}
	wantD2, _ := inherited(aclA, true, 7, 50)
	if got := aclOf(t, s, d2); !bytes.Equal(got, wantD2) {
		t.Errorf("copied folder's ACL = %q, want %q", got, wantD2)
	}
	if kids, _ := s.Children(ctx, d2.ID); !slices.Equal(names(kids), []string{"f", "sub"}) {
		t.Fatalf("copied folder holds %v", names(kids))
	}
	f2, _ := s.Lookup(ctx, d2.ID, "f")
	wantF2, _ := inherited(wantD2, false, 7, 50)
	if f2.ID == f.ID || f2.Owner != 7 || f2.Group != 50 || f2.Mode != 0o640 || !f2.MTime.Equal(f.MTime) || f2.Size != 10 ||
		!bytes.Equal(f2.Content, content(bid(1))) || !bytes.Equal(aclOf(t, s, f2), wantF2) || !sameXattrs(f2.Xattrs, f.Xattrs) {
		t.Errorf("copied file = %+v", f2)
	}
	// The copies' hard links stay among the copies.
	sub2, _ := s.Lookup(ctx, d2.ID, "sub")
	again, _ := s.Lookup(ctx, sub2.ID, "f-again")
	if again.ID != f2.ID || f2.Links != 2 {
		t.Errorf("copied link = %+v, file %+v", again, f2)
	}
	if g2, _ := s.Lookup(ctx, sub2.ID, "g"); g2.Owner != 7 || g2.Size != 20 {
		t.Errorf("copied g = %+v", g2)
	}
	if refs(t, s, bid(1)) != 2 || refs(t, s, bid(2)) != 2 || used(t, s, v) != 60 {
		t.Errorf("after the copy: %d and %d references, %d used", refs(t, s, bid(1)), refs(t, s, bid(2)), used(t, s, v))
	}
	checkRefs(t, s)

	// A copy into a folder of the copy is a copy like any other; one into
	// itself, or below itself, changes nothing.
	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: meta.Live(v.ID), Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: sub2.ID, As: as}})
	if kids, _ := s.Children(ctx, sub2.ID); !slices.Equal(names(kids), []string{"d", "f-again", "g"}) {
		t.Errorf("sub of the copy holds %v", names(kids))
	}
	for _, into := range []int64{d.ID, sub.ID} {
		err := s.Apply(ctx, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: meta.Live(v.ID), Sources: []meta.Name{{Parent: v.Root, Name: "d"}}, Into: into, Name: "loop", As: as}})
		if !errors.Is(err, meta.ErrCycle) {
			t.Errorf("a copy of d into %d = %v", into, err)
		}
	}
	if _, err := s.Lookup(ctx, sub.ID, "loop"); err == nil {
		t.Error("a copy into itself was made")
	}
	if used(t, s, v) != 90 {
		t.Errorf("used = %d, want 90", used(t, s, v))
	}
	checkRefs(t, s)

	// Without As a live copy keeps its source's owners, as a restore does.
	mustApply(t, s, meta.Change{Volume: v.ID, Restore: &meta.RestoreUpdate{From: meta.Live(v.ID), Sources: []meta.Name{{Parent: d.ID, Name: "f"}}, Into: d.ID, Name: "f (2)"}})
	if kept, _ := s.Lookup(ctx, d.ID, "f (2)"); kept.Owner != 2 || kept.Group != 60 || !bytes.Equal(aclOf(t, s, kept), aclB) {
		t.Errorf("copy keeping its owners = %+v", kept)
	}
}
