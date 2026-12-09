package nfs

import (
	"io"
	"slices"
	"testing"
	"time"

	"github.com/willscott/go-nfs-client/nfs/rpc"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// TestSnapshotsOverNFS: a share's snapshots in its hidden folder,
// read-only, with file ids of their own and handles that last as long as
// the snapshot (ADR-0029).
func TestSnapshotsOverNFS(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("before"), 0o644)
	s, err := e.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "media/a.txt", []byte("after, and longer"), 0o644)
	name := adapter.SnapshotName(s)
	dir := adapter.SnapshotDir
	snap := dir + "/" + name
	tgt := e.target()
	list := func(p string) []string {
		t.Helper()
		entries, err := tgt.ReadDirPlus(p)
		if err != nil {
			t.Fatalf("readdir %s: %v", p, err)
		}
		var out []string
		for _, en := range entries {
			if en.FileName != "." && en.FileName != ".." {
				out = append(out, en.FileName)
			}
		}
		return out
	}

	// Hidden from the share's listing, found by its path.
	if names := list("/"); slices.Contains(names, dir) {
		t.Fatalf("the share lists %q", names)
	}
	if names := list(dir); !slices.Equal(names, []string{name}) {
		t.Fatalf("the snapshots folder lists %q", names)
	}
	if names := list(snap); !slices.Contains(names, "a.txt") {
		t.Fatalf("the snapshot lists %q", names)
	}
	read := func(p string) string {
		t.Helper()
		f, err := tgt.Open(p)
		if err != nil {
			t.Fatalf("open %s: %v", p, err)
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		return string(b)
	}
	// Files stay open between requests: the live file's and a snapshot's
	// copy are two, though their inode ids are one.
	for _, c := range []struct{ p, want string }{{snap + "/a.txt", "before"}, {"a.txt", "after, and longer"}, {snap + "/a.txt", "before"}} {
		if got := read(c.p); got != c.want {
			t.Fatalf("%s = %q, want %q", c.p, got, c.want)
		}
	}
	fh, live := lookup(t, tgt, snap+"/a.txt"), lookup(t, tgt, "a.txt")
	st, a := getattr(t, tgt, fh)
	_, l := getattr(t, tgt, live)
	if st != stOK || a.Fileid == l.Fileid || a.Size() != 6 || a.FileMode&0o222 != 0 {
		t.Fatalf("the snapshot's a.txt = %+v (%d); the live one's id %d", a, st, l.Fileid)
	}
	// Even while the live file holds writes not yet committed, which keep
	// its open file from being opened again.
	if st, _ := write(t, tgt, live, 0, []byte("UNSTABLE"), 0); st != stOK {
		t.Fatalf("an unstable write: %d", st)
	}
	if got := read(snap + "/a.txt"); got != "before" {
		t.Fatalf("the snapshot's a.txt while the live one has unstable writes = %q", got)
	}

	// Read-only: NFS3ERR_ROFS, even for a writer.
	if st, _ := write(t, tgt, fh, 0, []byte("x"), 2); st != stROFS {
		t.Fatalf("a write to a snapshot: %d", st)
	}
	remove := func(d []byte, n string) uint32 {
		st, _ := call(t, tgt, &struct {
			rpc.Header
			Dir  []byte
			Name string
		}{header(12), d, n})
		return st
	}
	if st := remove(lookup(t, tgt, snap), "a.txt"); st != stROFS {
		t.Fatalf("a remove in a snapshot: %d", st)
	}
	if st := remove(lookup(t, tgt, dir), name); st != stROFS {
		t.Fatalf("a remove in the snapshots folder: %d", st)
	}
	if _, err := tgt.Mkdir(snap+"/d", 0o755); err == nil {
		t.Fatal("made a folder in a snapshot")
	}
	if _, err := tgt.Mkdir(dir, 0o755); err == nil {
		t.Fatal("made the snapshots folder")
	}
	if err := tgt.Rename(snap+"/a.txt", "b.txt"); err == nil {
		t.Fatal("renamed a file out of a snapshot")
	}
	if err := tgt.Rename("a.txt", snap+"/b.txt"); err == nil {
		t.Fatal("renamed a file into a snapshot")
	}

	// Handles last across restarts, as long as the snapshot.
	e.restart()
	tgt = e.target()
	if st, a := getattr(t, tgt, fh); st != stOK || a.Size() != 6 {
		t.Fatalf("the snapshot's handle after a restart: %d %+v", st, a)
	}
	if err := e.fs.DeleteSnapshot(ctx, "v", s.ID); err != nil {
		t.Fatal(err)
	}
	if st, _ := getattr(t, tgt, fh); st != stStale {
		t.Fatalf("the handle of a deleted snapshot's file: %d", st)
	}
	if st, _ := getattr(t, tgt, live); st != stOK {
		t.Fatalf("the live file's handle: %d", st)
	}
}
