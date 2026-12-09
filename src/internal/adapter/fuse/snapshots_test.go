//go:build linux

package fuse

import (
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// TestSnapshots reads volume snapshots through the mount, as Samba's
// shadow_copy2 does for Previous Versions (ADR-0021): hidden, read-only,
// limited to the share's folder, and checked against grants like the rest.
func TestSnapshots(t *testing.T) {
	e := newEnv(t)
	s, err := e.f.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "media/hello.txt", []byte("changed"), 0o644)
	e.vol.Remove(ctx, "media/sub")
	e.vol.WriteFile(ctx, "media/new.txt", []byte("new"), 0o644)
	dir := "media/" + adapter.SnapshotDir
	name := s.Created.UTC().Format(gmtFormat)
	snap := dir + "/" + name

	// Hidden from listings, found by name; the share's folder as it was.
	if got := e.must(alice, "ls -a media"); strings.Contains(got, adapter.SnapshotDir) {
		t.Fatalf("the snapshots directory is listed: %q", got)
	}
	if got := e.must(bob, "ls "+dir); got != name {
		t.Fatalf("snapshots = %q, want %q", got, name)
	}
	if got := e.must(alice, "ls "+snap); got != "hello.txt\nsub" {
		t.Fatalf("the snapshot holds %q", got)
	}
	if got := e.must(bob, "cat "+snap+"/hello.txt"); got != "hello" {
		t.Fatalf("read %q from the snapshot", got)
	}
	if got := e.must(alice, "cat media/hello.txt"); got != "changed" {
		t.Fatalf("live file reads %q", got)
	}
	if got := e.must(alice, "stat -c '%a %s' "+snap+"/hello.txt "+snap+"/sub"); got != "444 5\n555 0" {
		t.Fatalf("modes and sizes = %q", got)
	}
	if got := e.must(alice, "stat -c %i "+snap+"/hello.txt media/hello.txt"); len(strings.Fields(got)) != 2 || strings.Fields(got)[0] == strings.Fields(got)[1] {
		t.Fatalf("a snapshot's file and the live one share an inode number: %q", got)
	}

	// Read-only, even for a writer.
	for _, script := range []string{
		"echo x > " + snap + "/hello.txt",
		"touch " + snap + "/x",
		"rm " + snap + "/hello.txt",
		"mkdir " + snap + "/d",
		"mv " + snap + "/hello.txt " + snap + "/h2",
		"rmdir " + snap + "/sub",
	} {
		e.refused(alice, script, "Read-only")
	}

	// Root resolves names and nothing more; a caller without a user, nothing.
	if got := e.must(0, "stat -c %s "+snap+"/hello.txt"); got != "5" {
		t.Fatalf("root's stat = %q", got)
	}
	e.refused(0, "cat "+snap+"/hello.txt", "Permission denied")
	e.refused(0, "ls "+dir, "Permission denied")
	e.refused(nobody, "ls "+dir, "")

	// A share whose folder the snapshot predates shows no snapshots.
	e.vol.MkdirAll(ctx, "fresh", 0o755)
	e.users.set("alice", e.grant(true), adapter.Grant{ID: 4, Share: "fresh", Volume: e.vol, Root: "/fresh", Writable: true})
	if got := e.must(alice, "ls fresh/"+adapter.SnapshotDir); got != "" {
		t.Fatalf("a newer share's snapshots = %q", got)
	}
	e.users.set("alice", e.grant(true))

	// A file held open stops reading when the share is taken away, and a
	// deleted snapshot goes.
	cmd := e.command(alice, "exec 3< "+snap+"/hello.txt && sleep 0.5 && cat <&3")
	out := &strings.Builder{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	e.users.set("alice")
	if err := cmd.Wait(); err == nil || !strings.Contains(out.String(), "Permission denied") {
		t.Fatalf("read after the share was taken away: %v, %q", err, out)
	}
	e.users.set("alice", e.grant(true))
	if err := e.f.DeleteSnapshot(ctx, "v", s.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // past the kernel's cache
	e.refused(alice, "cat "+snap+"/hello.txt", "")
	if got := e.must(alice, "ls "+dir); got != "" {
		t.Fatalf("snapshots after deleting the only one = %q", got)
	}
}
