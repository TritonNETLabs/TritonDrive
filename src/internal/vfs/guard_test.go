package vfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// Guards (ADR-0043): every change is made between a guard's call and its
// done, with the inodes it touches among the guard's ids.

// fingerprint is everything about v another handle could see: each entry,
// its content and its extended attributes.
func fingerprint(t *testing.T, v *Volume) string {
	t.Helper()
	var b strings.Builder
	var walk func(p string)
	walk = func(p string) {
		es, err := v.List(sysCtx, p)
		if err != nil {
			t.Fatalf("list %s: %v", p, err)
		}
		sort.Slice(es, func(i, j int) bool { return es[i].Name < es[j].Name })
		for _, e := range es {
			c := path.Join(p, e.Name)
			fmt.Fprintf(&b, "%s %+v\n", c, e)
			if names, err := v.ListXattrs(sysCtx, c); err == nil {
				for _, n := range names {
					val, _ := v.GetXattr(sysCtx, c, n)
					fmt.Fprintf(&b, "  %s=%q\n", n, val)
				}
			}
			switch {
			case e.IsDir:
				walk(c)
			case !e.IsLink():
				data, err := v.ReadFile(sysCtx, c)
				if err != nil {
					t.Fatalf("read %s: %v", c, err)
				}
				fmt.Fprintf(&b, "  %q\n", data)
			}
		}
	}
	walk("/")
	return b.String()
}

// guardLog checks changes are guarded: outside every guard's window the
// volume does not change.
type guardLog struct {
	t     *testing.T
	v     *Volume
	depth int
	calls int
	ids   map[int64]bool
	all   bool   // called with nil ids
	last  string // the volume when no guard was last in progress
	bad   []string
	blind bool // the volume is going: no fingerprints
}

func (g *guardLog) guard(_ context.Context, ids []int64) (func(), error) {
	if g.depth == 0 && !g.blind {
		if now := fingerprint(g.t, g.v); now != g.last {
			g.bad = append(g.bad, fmt.Sprintf("changed before guard %d:\n%s\nnow\n%s", g.calls, g.last, now))
		}
	}
	g.depth++
	g.calls++
	if ids == nil {
		g.all = true
	}
	for _, id := range ids {
		g.ids[id] = true
	}
	return func() {
		if g.depth--; g.depth == 0 && !g.blind {
			g.last = fingerprint(g.t, g.v)
		}
	}, nil
}

func TestGuards(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	g := &guardLog{t: t, v: v, ids: map[int64]bool{}}
	stop := x.fs.Guard(g.guard)
	defer stop()
	id := func(p string) int64 {
		t.Helper()
		e, err := v.Stat(sysCtx, p)
		if err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	// guarded checks change is guarded, for at least the inodes want.
	guarded := func(what string, change func() error, want ...int64) {
		t.Helper()
		x.clock.advance(time.Second)
		g.ids, g.all, g.calls, g.bad = map[int64]bool{}, false, 0, nil
		g.last = fingerprint(t, v)
		before := g.last
		if err := change(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		after := fingerprint(t, v)
		switch {
		case g.depth != 0:
			t.Fatalf("%s: %d guards not done", what, g.depth)
		case len(g.bad) > 0:
			t.Fatalf("%s: %s", what, g.bad[0])
		case after == before:
			t.Fatalf("%s changed nothing", what)
		case after != g.last:
			t.Fatalf("%s: changed after its guards were done", what)
		}
		for _, id := range want {
			if !g.ids[id] {
				t.Errorf("%s: inode %d not guarded; guarded %v", what, id, g.ids)
			}
		}
	}

	root := id("/")
	guarded("mkdir", func() error { return v.Mkdir(viaSMB, "/d", 0o755) }, root)
	d := id("/d")
	guarded("mkdir -p", func() error { return v.MkdirAll(viaSMB, "/d/e/f", 0o755) }, d)
	guarded("create", func() error {
		f, err := v.OpenFile(viaSMB, "/d/a", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		return f.Close()
	}, d)
	a := id("/d/a")
	guarded("write", func() error {
		f, err := v.OpenFile(viaSMB, "/d/a", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		if _, err := f.WriteAt(pattern(1000, 1), 0); err != nil {
			return err
		}
		return f.Close()
	}, a)
	guarded("write over", func() error { return v.WriteFile(viaWebDAV, "/d/a", pattern(700, 2), 0o644) }, a)
	guarded("truncate", func() error { return v.Truncate(viaSFTP, "/d/a", 10) }, a)
	guarded("truncate a handle", func() error {
		f, err := v.OpenFile(viaSMB, "/d/a", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		if err := f.Truncate(3); err != nil {
			return err
		}
		return f.Close()
	}, a)
	guarded("chmod", func() error { return v.Chmod(viaSMB, "/d/a", 0o600) }, a)
	guarded("chtimes", func() error { return v.Chtimes(viaSMB, "/d/a", time.Unix(1, 0)) }, a)
	guarded("chown", func() error { return v.Chown(sysCtx, "/d/a", 1000, 1000) }, a)
	guarded("xattr", func() error { return v.SetXattr(viaSMB, "/d/a", "user.x", []byte("1"), XattrAny) }, a)
	guarded("xattr removed", func() error { return v.RemoveXattr(viaSMB, "/d/a", "user.x") }, a)
	everyone := &acl.ACL{Entries: []acl.Entry{{Kind: acl.Everyone, Mask: acl.ReadData, Flags: acl.FileInherit | acl.DirInherit}}}
	guarded("acl", func() error { return v.SetACL(sysCtx, "/d/a", everyone) }, a)
	guarded("acl tree", func() error { return v.SetACLTree(sysCtx, "/d", everyone) }, d, a, id("/d/e"))
	guarded("link", func() error { return v.Link(viaSMB, "/d/a", "/b") }, a, root)
	guarded("symlink", func() error { return v.Symlink(viaSMB, "d/a", "/s") }, root)
	guarded("rename", func() error { return v.Rename(viaSMB, "/b", "/d/e/b") }, a, root, id("/d/e"))
	if err := v.WriteFile(sysCtx, "/c", []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := id("/c")
	guarded("rename over", func() error { return v.Rename(viaSMB, "/c", "/d/a") }, c, root, d, a)
	// /d/e/b is a's other name.
	guarded("remove", func() error { return v.Remove(viaSMB, "/d/e/b") }, a, id("/d/e"))
	guarded("remove a folder", func() error { return v.RemoveAll(viaSMB, "/d/e") }, id("/d/e"), d)

	area, err := v.Uploads(sysCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := area.WriteFile(sysCtx, "/u", []byte("uploaded"), 0o644); err != nil {
		t.Fatal(err)
	}
	u, _ := area.Stat(sysCtx, "/u")
	guarded("place", func() error { return v.Place(viaWebDAV, "/u", "/d/a", false) }, u.ID, d, c)

	snap, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile(sysCtx, "/d/a", []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	guarded("restore a copy", func() error {
		_, err := v.Restore(sysCtx, snap.ID, "/d/a", false)
		return err
	}, d)
	placed := id("/d/a")
	guarded("restore over", func() error {
		_, err := v.Restore(sysCtx, snap.ID, "/d/a", true)
		return err
	}, d, placed)
	kids, _ := v.List(sysCtx, "/")
	want := []int64{root}
	for _, k := range kids {
		want = append(want, k.ID)
	}
	guarded("restore the volume", func() error {
		_, err := v.Restore(sysCtx, snap.ID, "/", true)
		return err
	}, want...)
	kids, _ = v.List(sysCtx, "/")
	want = []int64{root}
	for _, k := range kids {
		want = append(want, k.ID)
	}
	guarded("empty the volume", func() error { return v.RemoveAll(viaSMB, "/") }, want...)

	// Refused changes may be guarded; they change nothing.
	g.ids, g.calls = map[int64]bool{}, 0
	if err := v.Remove(viaSMB, "/nothing"); err == nil {
		t.Fatal("removed nothing")
	}

	// A volume deleted: every inode.
	g.all, g.blind = false, true
	if err := x.fs.DeleteVolume(ctx, "v"); err != nil {
		t.Fatal(err)
	}
	if !g.all {
		t.Error("deleting a volume did not guard every inode")
	}

	// Stopped: not called.
	stop()
	g.blind = false
	w := x.volume("w", 0)
	g.calls = 0
	if err := w.WriteFile(sysCtx, "/f", []byte("f"), 0o644); err != nil || g.calls != 0 {
		t.Errorf("after stop: %v, %d calls", err, g.calls)
	}
}

// TestGuardFails: a change whose guard fails -- its context ended, say --
// is not made; a commit is, its writes not lost.
func TestGuardFails(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	if err := v.WriteFile(sysCtx, "/a", []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	type refuse struct{}
	errNo := errors.New("refused")
	stop := x.fs.Guard(func(ctx context.Context, ids []int64) (func(), error) {
		if ctx.Value(refuse{}) != nil {
			return nil, errNo
		}
		return func() {}, nil
	})
	defer stop()
	no := context.WithValue(viaSMB, refuse{}, true)
	for what, err := range map[string]error{
		"mkdir":  v.Mkdir(no, "/d", 0o755),
		"create": v.WriteFile(no, "/b", []byte("b"), 0o644),
		"chmod":  v.Chmod(no, "/a", 0o600),
		"rename": v.Rename(no, "/a", "/b"),
		"remove": v.Remove(no, "/a"),
	} {
		if !errors.Is(err, errNo) {
			t.Errorf("%s refused by its guard: %v", what, err)
		}
	}
	f, err := v.OpenFile(sysCtx, "/a", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAtContext(no, []byte("x"), 0); !errors.Is(err, errNo) {
		t.Errorf("a write refused by its guard: %v", err)
	}
	// A handle's truncate goes by the context it was opened with.
	g, err := v.OpenFile(no, "/a", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Truncate(0); !errors.Is(err, errNo) {
		t.Errorf("a truncate refused by its guard: %v", err)
	}
	g.Close()
	if es, _ := v.List(sysCtx, "/"); len(es) != 1 || es[0].Name != "a" || es[0].Mode.Perm() != 0o644 || es[0].Size != 1 {
		t.Errorf("after refused changes: %+v", es)
	}
	// Written, then committed with a context its guard refuses.
	if _, err := f.WriteAt([]byte("bcd"), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncContext(no); err != nil {
		t.Fatalf("a commit its guard refused: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.ReadFile(sysCtx, "/a"); !slices.Equal(got, []byte("bcd")) {
		t.Errorf("committed: %q", got)
	}
}
