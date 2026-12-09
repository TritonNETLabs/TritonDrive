//go:build linux

package fuse

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// paused runs before as uid, in the mount, then waits; the function it
// returns runs after in the same shell -- in the same folder -- and returns
// its output.
func (e *env) paused(uid int, before, after string) func() (string, error) {
	e.t.Helper()
	c := e.command(uid, before+" && echo ready && read x && { "+after+"; } 2>&1")
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		e.t.Fatal(err)
	}
	r := bufio.NewReader(out)
	if line, _ := r.ReadString('\n'); strings.TrimSpace(line) != "ready" {
		in.Close()
		c.Wait()
		e.t.Fatalf("%s: %q", before, line)
	}
	return func() (string, error) {
		in.Write([]byte("\n"))
		in.Close()
		rest, _ := io.ReadAll(r)
		err := c.Wait()
		return strings.TrimSpace(string(rest)), err
	}
}

func (e *env) folders() int {
	e.m.c.folders.mu.Lock()
	defer e.m.c.folders.mu.Unlock()
	return len(e.m.c.folders.kept)
}

// TestListedFolders: a folder as listed answers the lookups and attribute
// reads that follow (ADR-0039), for whoever listed it only, and the next
// request after any change -- through the mount or another protocol, to the
// folder, its files or a folder above it, or to access -- is answered as
// things are now.
func TestListedFolders(t *testing.T) {
	e := newEnv(t)
	g := e.grant(true)
	g.Actor = vfs.Actor{User: alice}
	e.users.set("alice", g)
	g = e.grant(false)
	g.Actor = vfs.Actor{User: bob}
	e.users.set("bob", g)
	sys := vfs.WithActor(ctx, vfs.System)
	for i := range 3 {
		if err := e.vol.WriteFile(sys, fmt.Sprintf("media/sub/f%d", i), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := e.vol.SetXattr(sys, fmt.Sprintf("media/sub/f%d", i), "user.DOSATTRIB", []byte("one"), vfs.XattrAny); err != nil {
			t.Fatal(err)
		}
	}
	// f2 is alice's alone.
	if err := e.vol.SetACL(sys, "media/sub/f2", &acl.ACL{Entries: []acl.Entry{{Kind: acl.User, ID: alice, Mask: acl.All}}}); err != nil {
		t.Fatal(err)
	}
	attr := func(uid int, p string) string {
		t.Helper()
		return e.must(uid, "getfattr --only-values -n user.DOSATTRIB "+p)
	}
	settle := func() { time.Sleep(20 * time.Millisecond) } // past the kernel's caches

	e.must(alice, "ls -l media/sub >/dev/null")
	if e.folders() != 1 {
		t.Fatalf("%d folders kept after a listing", e.folders())
	}
	if got := attr(alice, "media/sub/f0"); got != "one" {
		t.Fatalf("an attribute = %q", got)
	}
	if got := e.must(alice, "getfattr -d --absolute-names media/sub/f0"); !strings.Contains(got, `user.DOSATTRIB="one"`) {
		t.Fatalf("the attributes = %q", got)
	}
	if got := attr(alice, "media/sub/f2"); got != "one" {
		t.Fatalf("alice's own file = %q", got)
	}
	if e.folders() != 1 {
		t.Fatal("reading dropped the folder")
	}
	// Bob is not answered from alice's folder, nor from his own, with what
	// he may not read.
	e.refused(bob, "getfattr -n user.DOSATTRIB media/sub/f2", "Permission denied")
	e.must(bob, "ls -l media/sub >/dev/null")
	if e.folders() != 2 {
		t.Fatalf("%d folders kept after bob's listing", e.folders())
	}
	e.refused(bob, "getfattr -n user.DOSATTRIB media/sub/f2", "Permission denied")
	if got := attr(bob, "media/sub/f0"); got != "one" {
		t.Fatalf("bob's read = %q", got)
	}

	// Another protocol's changes.
	if err := e.vol.SetXattr(viaWebDAV, "media/sub/f0", "user.DOSATTRIB", []byte("two"), vfs.XattrAny); err != nil {
		t.Fatal(err)
	}
	if e.folders() != 0 {
		t.Fatalf("%d folders kept after a change", e.folders())
	}
	if got := attr(alice, "media/sub/f0"); got != "two" {
		t.Fatalf("after a change elsewhere = %q", got)
	}
	e.must(alice, "ls -l media/sub >/dev/null")
	if err := e.vol.WriteFile(viaWebDAV, "media/sub/new", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.must(alice, "stat media/sub/new >/dev/null")
	e.must(alice, "ls -l media/sub >/dev/null")
	if err := e.vol.Remove(viaWebDAV, "media/sub/f1"); err != nil {
		t.Fatal(err)
	}
	settle()
	e.refused(alice, "stat media/sub/f1", "No such file")
	// The mount's own.
	e.must(alice, "ls -l media/sub >/dev/null")
	e.must(alice, "setfattr -n user.DOSATTRIB -v three media/sub/f0")
	if got := attr(alice, "media/sub/f0"); got != "three" {
		t.Fatalf("after a change through the mount = %q", got)
	}
	e.must(alice, "ls -l media/sub >/dev/null")
	e.must(alice, "setfattr -n user.other -v x media/sub/f0")
	if got := e.must(alice, "getfattr -d --absolute-names media/sub/f0"); !strings.Contains(got, "user.other") {
		t.Fatalf("a new attribute is not listed: %q", got)
	}

	// A folder above moved out of the share: its files are no longer
	// found, whoever is in it.
	if err := e.vol.MkdirAll(sys, "media/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := e.vol.WriteFile(sys, "media/a/b/c", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	finish := e.paused(alice, "cd media/a/b && ls -l >/dev/null", "stat c")
	if err := e.vol.Rename(viaWebDAV, "media/a", "moved"); err != nil {
		t.Fatal(err)
	}
	settle()
	if out, err := finish(); err == nil {
		t.Fatalf("a file moved out of the share with its folder is still found: %s", out)
	}
	// Access revoked: the next request is refused, folder or not.
	finish = e.paused(alice, "cd media/sub && ls -l >/dev/null", "getfattr -n user.DOSATTRIB f0")
	e.users.set("alice")
	settle()
	if out, err := finish(); err == nil {
		t.Fatalf("a revoked grant still reads: %s", out)
	}
}

// TestFoldersNeedChanges: without the volumes' changes, nothing is kept.
func TestFoldersNeedChanges(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Changes = nil })
	e.must(alice, "ls -l media >/dev/null")
	if e.folders() != 0 {
		t.Fatalf("%d folders kept without the volumes' changes", e.folders())
	}
}
