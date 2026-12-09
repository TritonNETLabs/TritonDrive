package adapter

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// TestRoute: paths in a share's snapshots folder lead to the snapshot's
// read-only view; anything else stays live (ADR-0029).
func TestRoute(t *testing.T) {
	ctx := context.Background()
	f, _ := vfstest.New(t)
	vol := vfstest.Volume(t, f, "v")
	vol.MkdirAll(ctx, "/other", 0o755)
	before, err := f.TakeSnapshot(ctx, "v", "before the share") // no share folder yet
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // snapshots are named to the second
	vol.MkdirAll(ctx, "/media", 0o755)
	vol.WriteFile(ctx, "/media/a.txt", []byte("then"), 0o644)
	sys := vfs.WithActor(ctx, vfs.System)
	if err := vol.SetACL(sys, "/media/a.txt", &acl.ACL{Entries: []acl.Entry{{Kind: acl.User, ID: 100001, Mask: acl.All}}}); err != nil {
		t.Fatal(err)
	}
	s, err := f.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	vol.WriteFile(sys, "/media/a.txt", []byte("now"), 0o644)
	vol.SetACL(sys, "/media/a.txt", nil) // everyone's now
	g := Grant{ID: 1, Share: "media", Volume: vol, Root: "/media", Writable: true, Actor: vfs.Actor{User: 100001}}
	name := SnapshotName(s)

	for p, want := range map[string]Place{
		"/a.txt": Live, "": Live, "/" + SnapshotDir + "x": Live, "/sub/" + SnapshotDir: Live,
		"/" + SnapshotDir: Snapshots, SnapshotDir + "/": Snapshots,
		"/" + SnapshotDir + "/" + name: InSnapshot, "/" + SnapshotDir + "/" + name + "/a.txt": InSnapshot,
	} {
		r, err := g.Route(ctx, p)
		if err != nil || r.Place != want {
			t.Errorf("Route(%q) = %v, %v; want %v", p, r.Place, err, want)
		}
		if InSnapshots(p) != (want != Live) {
			t.Errorf("InSnapshots(%q) = %v", p, !(want != Live))
		}
	}
	r, _ := g.Route(ctx, "/"+SnapshotDir+"/"+name+"/a.txt")
	if r.Path != "/a.txt" || r.Name != name || r.Snapshot.ID != s.ID || r.Grant.Writable || !r.Grant.Volume.ReadOnly() || r.Grant.Root != "/media" {
		t.Fatalf("routed = %+v", r)
	}
	if b, err := r.Grant.Volume.ReadFile(r.Grant.Context(ctx), r.Grant.Path(r.Path)); err != nil || string(b) != "then" {
		t.Fatalf("the snapshot's file = %q, %v", b, err)
	}
	if err := r.Grant.Volume.WriteFile(r.Grant.Context(ctx), r.Grant.Path(r.Path), nil, 0o644); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("a write to a snapshot: %v", err)
	}
	// The file's permissions as they were then: someone it let in then
	// reads it, anyone else not, though everyone reads it now.
	bob := g
	bob.Actor = vfs.Actor{User: 100002}
	r, _ = bob.Route(ctx, "/"+SnapshotDir+"/"+name+"/a.txt")
	if _, err := r.Grant.Volume.ReadFile(r.Grant.Context(ctx), r.Grant.Path(r.Path)); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("someone the snapshot's ACL kept out reads it: %v", err)
	}
	if _, err := vol.ReadFile(bob.Context(ctx), "/media/a.txt"); err != nil {
		t.Fatalf("the live file, open to everyone: %v", err)
	}
	// Snapshots that are not there: unknown, or from before the share's
	// folder.
	for _, n := range []string{"@GMT-2000.01.01-00.00.00", SnapshotName(before), "nonsense"} {
		if _, err := g.Route(ctx, "/"+SnapshotDir+"/"+n+"/a.txt"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("snapshot %s: %v", n, err)
		}
	}
	folders, err := g.SnapshotFolders(ctx)
	if err != nil || len(folders) != 1 || folders[0].Entry.Name != name || folders[0].Entry.Mode&0o222 != 0 || !folders[0].Entry.IsDir {
		t.Fatalf("folders = %+v, %v", folders, err)
	}
	if e := SnapshotsEntry(folders); !e.IsDir || e.Name != SnapshotDir || !e.ModTime.Equal(s.Created) {
		t.Fatalf("the snapshots folder = %+v", e)
	}
	// Another share of the volume sees the snapshot that has its folder.
	other := Grant{ID: 2, Share: "other", Volume: vol, Root: "/other"}
	if folders, _ := other.SnapshotFolders(ctx); len(folders) != 2 || folders[0].Snapshot.ID != s.ID {
		t.Fatalf("other's folders = %+v, want the newest first", folders)
	}
}
