package metatest

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// versions lists what Contents reports.
func versions(t *testing.T, s meta.Store) map[meta.Version][]byte {
	t.Helper()
	out := map[meta.Version][]byte{}
	err := s.Contents(ctx, func(v meta.Version, content []byte) error {
		if _, dup := out[v]; dup {
			t.Errorf("version %+v reported twice", v)
		}
		out[v] = slices.Clone(content)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// replaceContent: Contents reports every file version with content, live
// and kept for snapshots, in every volume, with its volume; ReplaceContent swaps a version's
// content for one naming the same blocks -- its file key re-wrapped -- and
// changes nothing else: no new version, no times, no references.
func (x *suite) replaceContent(t *testing.T) {
	s, c := x.store(t)
	v := mustVolume(t, s, "v", 0)
	w := mustVolume(t, s, "w", 0)
	f := mustCreate(t, s, v, v.Root, "f", meta.File)
	g := mustCreate(t, s, w, w.Root, "g", meta.File)
	mustCreate(t, s, v, v.Root, "empty", meta.File)
	mustCreate(t, s, v, v.Root, "d", meta.Dir)
	publish(t, s, v, f, 10, bid(1))
	publish(t, s, w, g, 10, bid(2))
	sn := take(t, s, v)
	c.advance(time.Second)
	publish(t, s, v, f, 20, bid(1), bid(3)) // the snapshot keeps f's first version

	got := versions(t, s)
	live, liveG := meta.Version{Inode: f.ID, Volume: v.ID}, meta.Version{Inode: g.ID, Volume: w.ID}
	var kept meta.Version
	for ver := range got {
		if ver.Kept {
			kept = ver
		}
	}
	if len(got) != 3 || kept.Inode != f.ID || kept.Volume != v.ID || !bytes.Equal(got[live], content(bid(1), bid(3))) ||
		!bytes.Equal(got[liveG], content(bid(2))) || !bytes.Equal(got[kept], content(bid(1))) {
		t.Fatalf("Contents = %v", got)
	}

	before, _ := s.Get(ctx, f.ID)
	gBefore, _ := s.Get(ctx, g.ID)
	refsBefore := refs(t, s, bid(1))
	c.advance(time.Second)
	rewrapped := func(b []byte) []byte { return append(slices.Clone(b), "key 2"...) }
	for _, ver := range []meta.Version{live, liveG, kept} {
		if err := s.ReplaceContent(ctx, ver, got[ver], rewrapped(got[ver])); err != nil {
			t.Fatalf("replace %+v: %v", ver, err)
		}
	}
	after := versions(t, s)
	for ver, b := range got {
		if !bytes.Equal(after[ver], rewrapped(b)) {
			t.Fatalf("%+v after = %q", ver, after[ver])
		}
	}
	n, _ := s.Get(ctx, f.ID)
	if n.Size != before.Size || !n.MTime.Equal(before.MTime) || !n.CTime.Equal(before.CTime) || !bytes.Equal(n.Content, rewrapped(before.Content)) {
		t.Fatalf("f after = %+v, before %+v", n, before)
	}
	if then, err := s.LookupAt(ctx, sn.View(), v.Root, "f"); err != nil || !bytes.Equal(then.Content, rewrapped(content(bid(1)))) {
		t.Fatalf("the snapshot's f = %q, %v", then.Content, err)
	}
	if refs(t, s, bid(1)) != refsBefore || used(t, s, v) != 20 {
		t.Fatalf("references %d (was %d), used %d", refs(t, s, bid(1)), refsBefore, used(t, s, v))
	}
	checkRefs(t, s)

	// Stale, other blocks, gone.
	if err := s.ReplaceContent(ctx, liveG, got[liveG], rewrapped(got[liveG])); !errors.Is(err, meta.ErrConflict) {
		t.Fatalf("replacing what changed: %v", err)
	}
	if err := s.ReplaceContent(ctx, liveG, after[liveG], content(bid(4))); !errors.Is(err, meta.ErrConflict) {
		t.Fatalf("replacing with other blocks: %v", err)
	}
	if err := s.ReplaceContent(ctx, meta.Version{Inode: kept.Inode, Volume: v.ID, Kept: true, Born: kept.Born + 100}, after[kept], after[kept]); !errors.Is(err, meta.ErrNotExist) {
		t.Fatalf("replacing a version never kept: %v", err)
	}
	mustApply(t, s, meta.Change{Volume: w.ID, Delete: []int64{g.ID}})
	if err := s.ReplaceContent(ctx, liveG, after[liveG], rewrapped(after[liveG])); !errors.Is(err, meta.ErrNotExist) {
		t.Fatalf("replacing a deleted file's: %v", err)
	}
	if n, _ := s.Get(ctx, gBefore.ID); n.ID != 0 {
		t.Fatalf("g still there: %+v", n)
	}
}
