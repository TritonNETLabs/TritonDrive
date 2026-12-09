package sftp

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// TestSnapshotsOverSFTP: a share's snapshots in its hidden folder,
// read-only (ADR-0029).
func TestSnapshotsOverSFTP(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("before"), 0o644)
	s, err := e.fsys.TakeSnapshot(ctx, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("after"), 0o644)
	name := adapter.SnapshotName(s)
	dir := "/docs/" + adapter.SnapshotDir
	snap := dir + "/" + name
	alice, bob := e.client("alice", "pw-a"), e.client("bob", "pw-b")

	// Hidden from the share's listing, found by its path.
	fis, err := alice.ReadDir("/docs")
	if err != nil || slices.Contains(names(fis), adapter.SnapshotDir) {
		t.Fatalf("the share lists %q, %v", names(fis), err)
	}
	if fis, err := bob.ReadDir(dir); err != nil || !slices.Equal(names(fis), []string{name}) || !fis[0].IsDir() {
		t.Fatalf("the snapshots folder lists %q, %v", names(fis), err)
	}
	if fi, err := alice.Stat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o555 {
		t.Fatalf("the snapshots folder = %v, %v", fi, err)
	}
	if fi, err := alice.Stat(snap); err != nil || !fi.IsDir() || fi.Name() != name || fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("the snapshot's folder = %v, %v", fi, err)
	}
	if fis, err := alice.ReadDir(snap); err != nil || !slices.Contains(names(fis), "a.txt") {
		t.Fatalf("the snapshot lists %q, %v", names(fis), err)
	}
	read := func(p string) string {
		t.Helper()
		f, err := bob.Open(p)
		if err != nil {
			t.Fatalf("open %s: %v", p, err)
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		return string(b)
	}
	if got := read(snap + "/a.txt"); got != "before" {
		t.Fatalf("the snapshot's a.txt = %q", got)
	}
	if got := read("/docs/a.txt"); got != "after" {
		t.Fatalf("the live a.txt = %q", got)
	}

	// Read-only, even for a writer.
	denied := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, os.ErrPermission) {
			t.Errorf("%s: %v, want permission denied", what, err)
		}
	}
	_, err = alice.Create(snap + "/new.txt")
	denied("create", err)
	_, err = alice.OpenFile(snap+"/a.txt", os.O_WRONLY)
	denied("open for writing", err)
	denied("remove", alice.Remove(snap+"/a.txt"))
	denied("mkdir in a snapshot", alice.Mkdir(snap+"/d"))
	denied("mkdir in the snapshots folder", alice.Mkdir(dir+"/d"))
	denied("rename out", alice.Rename(snap+"/a.txt", "/docs/b.txt"))
	denied("rename in", alice.Rename("/docs/a.txt", snap+"/b.txt"))
	denied("symlink", alice.Symlink("a.txt", snap+"/l"))
	denied("chmod", alice.Chmod(snap+"/a.txt", 0o600))
	denied("remove the folder", alice.RemoveDirectory(dir))
	if got := read(snap + "/a.txt"); got != "before" {
		t.Fatalf("the snapshot's a.txt after the refusals = %q", got)
	}

	// Snapshots that are not there.
	if _, err := alice.Stat(dir + "/@GMT-2000.01.01-00.00.00"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an unknown snapshot: %v", err)
	}
	if err := e.fsys.DeleteSnapshot(ctx, "main", s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Stat(snap); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a deleted snapshot: %v", err)
	}
	if fis, err := alice.ReadDir(dir); err != nil || len(fis) != 0 {
		t.Fatalf("the snapshots folder after the deletion lists %q, %v", names(fis), err)
	}
}
