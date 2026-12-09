//go:build linux

package fuse

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// TestSymlinks makes and follows links through the mount (ADR-0024). The
// kernel follows them, a name at a time, so a link can lead nowhere outside
// the caller's shares.
func TestSymlinks(t *testing.T) {
	e := newEnv(t)
	if got := e.must(alice, "ln -s hello.txt media/l && readlink media/l && cat media/l && echo && stat -c '%F %s' media/l"); got != "hello.txt\nhello\nsymbolic link 9" {
		t.Fatalf("a new link: %q", got)
	}
	if got, err := e.vol.Readlink(ctx, "media/l"); err != nil || got != "hello.txt" {
		t.Fatalf("stored link = %q, %v", got, err)
	}
	if got := e.must(alice, "ls -l media | grep ' l -> '"); !strings.HasSuffix(got, "l -> hello.txt") {
		t.Fatalf("listing: %q", got)
	}
	// Through a link to a directory.
	e.must(alice, "ln -s sub media/sl && echo x > media/sl/made && mkdir media/sl/d")
	if got, err := e.vol.ReadFile(ctx, "media/sub/made"); err != nil || string(got) != "x\n" {
		t.Fatalf("written through a link: %q, %v", got, err)
	}
	if e, err := e.vol.Stat(ctx, "media/sub/d"); err != nil || !e.IsDir {
		t.Fatalf("made through a link: %+v, %v", e, err)
	}
	// A link made elsewhere, up and out of the share, leads nowhere.
	if err := e.vol.Symlink(ctx, "../secret.txt", "media/out"); err != nil {
		t.Fatal(err)
	}
	if got := e.must(bob, "readlink media/out"); got != "../secret.txt" {
		t.Fatalf("readlink = %q", got)
	}
	e.refused(bob, "cat media/out", "No such file")
	// Read-only callers read links but make none; removing one leaves its
	// target.
	e.refused(bob, "ln -s hello.txt media/l2", "Permission denied")
	e.refused(bob, "rm media/l", "Permission denied")
	e.must(alice, "rm media/l media/sl && mv media/out media/sub/out")
	if got := e.must(alice, "cat media/hello.txt && echo && ls media/sub"); got != "hello\nd\nmade\nout" {
		t.Fatalf("after removing links: %q", got)
	}
	n := 0
	for _, r := range e.obs.Requests() {
		if r == "media smb symlink ok" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d symlink requests reported", n)
	}
}

// TestExtendedAttributes sets and reads user.* attributes through the
// mount, as Samba does for DOS attributes, streams and Mac metadata.
func TestExtendedAttributes(t *testing.T) {
	e := newEnv(t)
	e.must(alice, "setfattr -n user.colour -v red media/hello.txt && setfattr -n user.empty media/hello.txt && setfattr -n user.d -v 1 media/sub")
	if got, err := e.vol.GetXattr(ctx, "media/hello.txt", "user.colour"); err != nil || string(got) != "red" {
		t.Fatalf("stored value = %q, %v", got, err)
	}
	// getfattr asks for the size first, then the value.
	if got := e.must(bob, "getfattr --only-values -n user.colour media/hello.txt"); got != "red" {
		t.Fatalf("getfattr = %q", got)
	}
	if got := e.must(bob, "getfattr -d -m - media/hello.txt media/sub"); got != "# file: media/hello.txt\nuser.colour=\"red\"\nuser.empty=\"\"\n\n# file: media/sub\nuser.d=\"1\"" {
		t.Fatalf("getfattr -d = %q", got)
	}
	// Writing the file keeps its attributes.
	e.must(alice, "echo more >> media/hello.txt")
	if got := e.must(alice, "getfattr --only-values -n user.colour media/hello.txt"); got != "red" {
		t.Fatalf("after a write: %q", got)
	}
	e.must(alice, "setfattr -x user.colour media/hello.txt")
	e.refused(alice, "getfattr -n user.colour media/hello.txt", "No such attribute")
	e.refused(alice, "setfattr -x user.colour media/hello.txt", "No such attribute")

	// Read-only callers read attributes but change none.
	e.refused(bob, "setfattr -n user.x -v 1 media/hello.txt", "Permission denied")
	e.refused(bob, "setfattr -x user.empty media/hello.txt", "Permission denied")
	// Room for 64 KiB per entry, all attributes together.
	big := strings.Repeat("a", 40000)
	e.must(alice, "setfattr -n user.big1 -v "+big+" media/sub")
	e.refused(alice, "setfattr -n user.big2 -v "+big+" media/sub", "No space left")
	if names, _ := e.vol.ListXattrs(ctx, "media/sub"); len(names) != 2 {
		t.Fatalf("after a refused set: %q", names)
	}

	// Snapshots show attributes and links as they were, read-only.
	e.must(alice, "ln -s hello.txt media/l")
	s, err := e.f.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	e.must(alice, "setfattr -n user.empty -v now media/hello.txt && rm media/l && ln -s sub media/l")
	snap := "media/" + adapter.SnapshotDir + "/" + s.Created.UTC().Format(gmtFormat)
	if got := e.must(bob, "getfattr -d "+snap+"/hello.txt && readlink "+snap+"/l"); got != "# file: "+snap+"/hello.txt\nuser.empty=\"\"\n\nhello.txt" {
		t.Fatalf("in the snapshot: %q", got)
	}
	e.refused(alice, "setfattr -n user.x -v 1 "+snap+"/hello.txt", "Read-only file system")
	e.refused(alice, "setfattr -x user.empty "+snap+"/hello.txt", "Read-only file system")
	if got := e.must(alice, "getfattr --only-values -n user.empty media/hello.txt && readlink media/l"); got != "nowsub" {
		t.Fatalf("live: %q", got)
	}
}

// TestHelperSetxattr is not a test of its own: TestSetxattrFlags runs the
// test binary as another user to call setxattr(2) with flags, which no
// shell tool can.
func TestHelperSetxattr(t *testing.T) {
	p := os.Getenv("TD_SETXATTR_PATH")
	if p == "" {
		t.Skip("run by TestSetxattrFlags")
	}
	flags, _ := strconv.Atoi(os.Getenv("TD_SETXATTR_FLAGS"))
	err := syscall.Setxattr(p, os.Getenv("TD_SETXATTR_NAME"), []byte(os.Getenv("TD_SETXATTR_VALUE")), flags)
	fmt.Printf("errno=%v\n", err)
}

// setxattr sets an attribute as a Unix user, and returns the error.
func (e *env) setxattr(uid int, p, name, value string, flags int) string {
	e.t.Helper()
	cmd := exec.Command("setpriv", fmt.Sprintf("--reuid=%d", uid), "--regid=100000", "--clear-groups",
		e.helper(), "-test.run=^TestHelperSetxattr$")
	cmd.Env = append(os.Environ(), "TD_SETXATTR_PATH="+filepath.Join(e.dir, p), "TD_SETXATTR_NAME="+name,
		"TD_SETXATTR_VALUE="+value, fmt.Sprintf("TD_SETXATTR_FLAGS=%d", flags))
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("helper: %v\n%s", err, out)
	}
	_, after, ok := strings.Cut(string(out), "errno=")
	if !ok {
		e.t.Fatalf("helper said %s", out)
	}
	return strings.TrimSpace(strings.SplitN(after, "\n", 2)[0])
}

// helper copies the test binary where other users may run it.
func (e *env) helper() string {
	e.t.Helper()
	dir, err := os.MkdirTemp("", "fuse-test-bin")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { os.RemoveAll(dir) })
	os.Chmod(dir, 0o755)
	b, err := os.ReadFile(os.Args[0])
	if err != nil {
		e.t.Fatal(err)
	}
	bin := filepath.Join(dir, "fuse.test")
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		e.t.Fatal(err)
	}
	return bin
}

// TestSetxattrFlags: create and replace, as Samba uses them for streams;
// and attributes outside user.* are never there.
func TestSetxattrFlags(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		name, value string
		flags       int
		want        string
	}{
		{"user.k", "1", xattrCreate, "<nil>"},
		{"user.k", "2", xattrCreate, "file exists"},
		{"user.missing", "x", xattrReplace, "no data available"},
		{"user.k", "3", xattrReplace, "<nil>"},
		{"user.k", "4", xattrCreate | xattrReplace, "invalid argument"},
	} {
		if got := e.setxattr(alice, "media/hello.txt", c.name, c.value, c.flags); got != c.want {
			t.Errorf("setxattr %s %s flags %d: %s, want %s", c.name, c.value, c.flags, got, c.want)
		}
	}
	if got, err := e.vol.GetXattr(ctx, "media/hello.txt", "user.k"); err != nil || string(got) != "3" {
		t.Fatalf("value = %q, %v", got, err)
	}
	e.refused(alice, "getfattr -n security.x media/hello.txt", "No such attribute")
}

// TestHardLinks: ln makes a second name of a file; both are one node to the
// kernel, with its link count, and one file to the volume (ADR-0025).
func TestHardLinks(t *testing.T) {
	e := newEnv(t)
	e.vol.MkdirAll(ctx, "other", 0o755)
	other := adapter.Grant{ID: 4, Share: "other", Volume: e.vol, Root: "/other", Writable: true}
	e.users.set("alice", e.grant(true), other)

	if got := e.must(alice, "ln media/hello.txt media/sub/again && stat -c '%h %i' media/hello.txt media/sub/again"); len(strings.Fields(got)) != 4 ||
		strings.Fields(got)[0] != "2" || strings.Fields(got)[1] != strings.Fields(got)[3] {
		t.Fatalf("link counts and inode numbers: %q", got)
	}
	a, _ := e.vol.Stat(ctx, "media/hello.txt")
	b, err := e.vol.Stat(ctx, "media/sub/again")
	if err != nil || a.ID != b.ID || b.Links != 2 {
		t.Fatalf("stored: %+v, %+v, %v", a, b, err)
	}
	// Written through one name, read through the other.
	if got := e.must(alice, "printf ' world' >> media/sub/again && cat media/hello.txt"); got != "hello world" {
		t.Fatalf("through the other name: %q", got)
	}
	// Removing one name keeps the file.
	if got := e.must(alice, "rm media/hello.txt && cat media/sub/again && stat -c %h media/sub/again"); got != "hello world1" {
		t.Fatalf("after rm: %q", got)
	}
	// Refused: readers, other shares, directories, snapshots.
	e.refused(bob, "ln media/sub/again media/x", "Permission denied")
	e.refused(alice, "ln media/sub/again other/x", "Invalid cross-device link")
	e.refused(alice, "ln media/sub media/sub2", "not allowed")
	s, err := e.f.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	snap := "media/" + adapter.SnapshotDir + "/" + s.Created.UTC().Format(gmtFormat)
	e.refused(alice, "ln "+snap+"/sub/again "+snap+"/x", "Read-only file system")

	// A file named in two shares is reached through each share's name.
	if err := e.vol.Link(ctx, "media/sub/again", "other/again"); err != nil {
		t.Fatal(err)
	}
	if got := e.must(alice, "cat media/sub/again && echo && cat other/again && stat -c %h other/again"); got != "hello world\nhello world2" {
		t.Fatalf("one file in two shares: %q", got)
	}
	if err := e.vol.Remove(ctx, "media/sub/again"); err != nil {
		t.Fatal(err)
	}
	if got := e.must(alice, "cat other/again"); got != "hello world" {
		t.Fatalf("after its name in media went: %q", got)
	}
}

// TestMovedOutWhileOpen: a file moved out of the share is out of reach even
// through a descriptor opened before: the mount finds the file's names
// inside the share on every request, and it has none left (ADR-0025).
func TestMovedOutWhileOpen(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "media/sub/held.txt", []byte("held"), 0o644)
	cmd := e.command(alice, "exec 3<media/sub/held.txt && echo opened && sleep 1 && cat <&3")
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "opened") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := e.vol.Rename(ctx, "media/sub/held.txt", "held-outside.txt"); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	if err == nil || strings.Contains(out.String(), "held\n") || strings.HasSuffix(out.String(), "held") {
		t.Fatalf("read a file moved out of the share: %v\n%s", err, out)
	}
}

// lockedBuffer is a buffer a command writes while a test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
