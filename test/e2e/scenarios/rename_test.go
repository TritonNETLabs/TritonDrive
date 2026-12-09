package scenarios

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// TestSmokeVolumeRenamed: a volume is renamed (ADR-0052) while its share is
// in use: a WebDAV client holds a lock on a file, an SMB client has a file
// open, half written, and an NFS 4.2 client has the share mounted. The
// share keeps its name and works on: the WebDAV lock still holds -- a
// write without its token is refused, one with it goes through -- the SMB
// client finishes its file, both mounts read every file, and the web app
// finds the files under the volume's new name. The old name is free for a
// new volume.
func TestSmokeVolumeRenamed(t *testing.T) {
	r := bench.Start(t, "smoke", "rename", "webdav, smb and nfs")
	ctx := r.Ctx
	const from, to = "before-rename", "after-rename"
	v, err := r.B.Volume(ctx, from, profile)
	if err != nil {
		r.Fatalf("the volume: %v", err)
	}
	t.Cleanup(func() {
		r.B.DropVolume(context.Background(), to)
		r.B.DropVolume(context.Background(), from)
	})
	set, err := runner.MakeSet(r.Dir("files"), numbered("renamed", bench.Count(8), bench.Size(1<<20)))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	dav := v.WebDAVCurl(t)
	r.Measure("write over WebDAV", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return dav.Put(ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names()})
	})
	r.Res.Files, r.Res.Bytes = len(set.Files), set.Bytes()

	// In use: a WebDAV lock, an SMB file half written, an NFS mount.
	const locked = "data/locked.txt"
	if status, err := v.DAVPut(ctx, locked, []byte("before"), ""); err != nil || status/100 != 2 {
		r.Fatalf("writing %s over WebDAV: %d, %v", locked, status, err)
	}
	tok, err := v.DAVLock(ctx, locked)
	if err != nil {
		r.Fatalf("locking %s over WebDAV: %v", locked, err)
	}
	t.Cleanup(func() { v.DAVUnlock(context.Background(), locked, tok) })
	smbDir, smbOff, err := v.SMBKernel(t).Mount(ctx)
	if err != nil {
		r.Fatalf("mounting the share over SMB: %v", err)
	}
	nfsDir, nfsOff, err := v.NFSKernel(t, "4.2").Mount(ctx)
	if err != nil {
		r.Fatalf("mounting the share over NFS 4.2: %v", err)
	}
	open := make([]byte, 2<<20)
	rand.Read(open)
	f, err := os.Create(filepath.Join(smbDir, "data", "open.bin"))
	if err != nil {
		r.Fatalf("creating a file over SMB: %v", err)
	}
	defer f.Close()
	if _, err := f.Write(open[:len(open)/2]); err != nil {
		r.Fatalf("writing half a file over SMB: %v", err)
	}

	r.Measure("rename the volume", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.RenameVolume(ctx, from, to)
	})
	vs, err := r.B.Volumes(ctx)
	if err != nil {
		r.Fatalf("the volumes: %v", err)
	}
	names := []string{}
	for _, s := range vs {
		names = append(names, s.Name)
	}
	if !slices.Contains(names, to) || slices.Contains(names, from) {
		r.Errorf("after the rename the volumes are %v", names)
	}

	// WebDAV: the lock holds.
	if status, err := v.DAVPut(ctx, locked, []byte("no token"), ""); err != nil || status != http.StatusLocked {
		r.Errorf("a WebDAV write without the lock's token after the rename: %d, %v; want 423", status, err)
	}
	if status, err := v.DAVPut(ctx, locked, []byte("the token"), tok); err != nil || status/100 != 2 {
		r.Errorf("a WebDAV write with the lock's token after the rename: %d, %v", status, err)
	}
	if status, err := v.DAVUnlock(ctx, locked, tok); err != nil || status != http.StatusNoContent {
		r.Errorf("UNLOCK after the rename: %d, %v", status, err)
	}

	// SMB: the file open finishes.
	if _, err := f.Write(open[len(open)/2:]); err != nil {
		r.Errorf("writing the rest of the file over SMB after the rename: %v", err)
	}
	if err := f.Close(); err != nil {
		r.Errorf("closing the file over SMB after the rename: %v", err)
	}

	// Both mounts read every file.
	for _, m := range []struct {
		what string
		dir  string
		off  func() error
	}{{"SMB", smbDir, smbOff}, {"NFS 4.2", nfsDir, nfsOff}} {
		o := runner.ReadEachIn(m.dir, set, "data")
		r.Record(runner.Measure{What: m.what + ", mounted through the rename: " + o.String()})
		if len(o.Right) != len(set.Files) {
			r.Errorf("%s, mounted through the rename: %s", m.what, o)
		}
		if err := m.off(); err != nil {
			r.Errorf("unmounting %s: %v", m.what, err)
		}
	}

	// The web app, under the new name.
	w := v.OnVolume(to)
	o, err := w.ReadEachWith(ctx, w.WebApp(), set, "data")
	r.Record(runner.Measure{What: "web app, under the new name: " + o.String()})
	if err != nil || len(o.Right) != len(set.Files) {
		r.Errorf("the web app under the new name: %s, %v", o, err)
	}
	if got, err := w.Download(ctx, "/files/data/open.bin"); err != nil || !bytes.Equal(got, open) {
		r.Errorf("the file written over SMB through the rename: %d bytes of %d, %v", len(got), len(open), err)
	}
	if got, err := w.Download(ctx, "/files/"+locked); err != nil || string(got) != "the token" {
		r.Errorf("the locked file: %q, %v; want the write made with the token", got, err)
	}

	// The old name is free.
	if err := r.B.API(ctx, "POST", "/api/volumes", map[string]any{"name": from, "profile": profile}, nil); err != nil {
		r.Errorf("a new volume of the old name: %v", err)
	}
}
