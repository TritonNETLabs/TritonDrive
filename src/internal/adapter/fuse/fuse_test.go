//go:build linux

package fuse

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

// These tests mount a real FUSE filesystem: they need root and /dev/fuse,
// which the "shares" test service has (build/docker/compose.test.yaml).
func needFUSE(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("needs /dev/fuse")
	}
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skip("needs setpriv")
	}
}

const (
	alice  = 100001 // writes to media
	bob    = 100002 // reads media
	nobody = 100003 // no user
)

type users struct {
	mu     sync.Mutex
	byUID  map[int64]string
	grants map[string][]adapter.Grant
}

func (u *users) SMBUser(ctx context.Context, uid int64) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if n, ok := u.byUID[uid]; ok {
		return n, nil
	}
	return "", adapter.ErrDenied
}

func (u *users) Grants(ctx context.Context, user string) ([]adapter.Grant, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.grants[user], nil
}

func (u *users) ShareGrant(ctx context.Context, share string) (adapter.Grant, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, gs := range u.grants {
		for _, g := range gs {
			if g.Share == share {
				return g, nil
			}
		}
	}
	return adapter.Grant{}, adapter.ErrDenied
}

func (u *users) set(user string, g ...adapter.Grant) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.grants[user] = g
}

type env struct {
	t     *testing.T
	f     *vfs.FS
	vol   *vfs.Volume
	users *users
	obs   *adaptertest.Recorder
	dir   string
	m     *Mount
}

func newEnv(t *testing.T, tweak ...func(*Config)) *env {
	needFUSE(t)
	f, _ := vfstest.New(t)
	vol := vfstest.Volume(t, f, "v")
	vol.MkdirAll(ctx, "media/sub", 0o755)
	vol.WriteFile(ctx, "media/hello.txt", []byte("hello"), 0o644)
	vol.WriteFile(ctx, "secret.txt", []byte("not shared"), 0o644)
	// The mount point must be reachable by the test users: t.TempDir's
	// parent is not.
	mnt, err := os.MkdirTemp("", "fuse-test-mnt")
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(mnt, 0o755)
	t.Cleanup(func() { os.Remove(mnt) })
	e := &env{t: t, f: f, vol: vol, obs: &adaptertest.Recorder{}, dir: mnt}
	e.users = &users{byUID: map[int64]string{alice: "alice", bob: "bob"}, grants: map[string][]adapter.Grant{}}
	e.users.set("alice", e.grant(true))
	e.users.set("bob", e.grant(false))
	cfg := Config{Users: e.users, Observe: e.obs, CacheFor: 10 * time.Millisecond, CommitAfter: 100 * time.Millisecond, Changes: f.Watch}
	for _, fn := range tweak {
		fn(&cfg)
	}
	m, err := New(e.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.m = m
	// Cleanups run last first: unmount before the mount point goes.
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return e
}

func (e *env) grant(writable bool) adapter.Grant {
	return adapter.Grant{ID: 3, Share: "media", Volume: e.vol, Root: "/media", Writable: writable}
}

// command runs a shell script as a Unix user, in the mount. The script
// changes directory itself: a process that is starting must never touch
// the mount -- os/exec's working directory would -- because until it has
// started, the FUSE server it would wait for (this process) is stuck
// starting it.
func (e *env) command(uid int, script string) *exec.Cmd {
	return exec.Command("setpriv", fmt.Sprintf("--reuid=%d", uid), "--regid=100000", "--clear-groups", "sh", "-c", "cd "+e.dir+" && "+script)
}

// as runs a shell script as a Unix user, in the mount, and returns its
// output.
func (e *env) as(uid int, script string) (string, error) {
	out, err := e.command(uid, script).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (e *env) must(uid int, script string) string {
	e.t.Helper()
	out, err := e.as(uid, script)
	if err != nil {
		e.t.Fatalf("as %d: %s: %v\n%s", uid, script, err, out)
	}
	return out
}

func (e *env) refused(uid int, script, want string) {
	e.t.Helper()
	out, err := e.as(uid, script)
	if err == nil || !strings.Contains(out, want) {
		e.t.Fatalf("as %d: %s: want it refused with %q; got %v\n%s", uid, script, want, err, out)
	}
}

func TestReadWriteAndTree(t *testing.T) {
	e := newEnv(t)
	if got := e.must(alice, "ls"); got != "media" {
		t.Fatalf("alice's root lists %q", got)
	}
	if got := e.must(alice, "cat media/hello.txt"); got != "hello" {
		t.Fatalf("read %q", got)
	}
	data := strings.Repeat("0123456789", 1000)
	e.must(alice, "printf '%s' "+data+" > media/new.txt && mkdir media/d && mv media/new.txt media/d/moved.txt")
	if got, err := e.vol.ReadFile(ctx, "media/d/moved.txt"); err != nil || string(got) != data {
		t.Fatalf("stored %d bytes, %v", len(got), err)
	}
	if got := e.must(alice, "wc -c < media/d/moved.txt"); got != "10000" {
		t.Fatalf("size %q", got)
	}
	e.must(alice, "printf more >> media/d/moved.txt && truncate -s 5 media/hello.txt && touch -d 2020-01-02T03:04:05Z media/hello.txt")
	if got, _ := e.vol.ReadFile(ctx, "media/d/moved.txt"); !strings.HasSuffix(string(got), "more") {
		t.Fatal("append lost")
	}
	if st, _ := e.vol.Stat(ctx, "media/hello.txt"); st.Size != 5 || st.ModTime.Year() != 2020 {
		t.Fatalf("after truncate and touch: %+v", st)
	}
	e.refused(alice, "rmdir media/d", "not empty")
	e.must(alice, "rm media/d/moved.txt && rmdir media/d")
	e.refused(alice, "cat secret.txt", "No such file")
	e.refused(alice, "cat media/../secret.txt", "No such file")
	if got := e.must(alice, "stat -c '%U %a' media media/hello.txt"); got != "nobody 777\nnobody 666" {
		t.Fatalf("owners and modes = %q", got)
	}
	if n := e.obs.Bytes("media smb in"); n < 10000 {
		t.Fatalf("bytes in = %d", n)
	}
}

func TestReadOnlyAndUnknownCallers(t *testing.T) {
	e := newEnv(t)
	if got := e.must(bob, "cat media/hello.txt"); got != "hello" {
		t.Fatalf("bob reads %q", got)
	}
	e.refused(bob, "echo x > media/hello.txt", "Permission denied")
	e.refused(bob, "touch media/new", "Permission denied")
	e.refused(bob, "rm media/hello.txt", "Permission denied")
	e.refused(bob, "mkdir media/x", "Permission denied")
	if got := e.must(nobody, "ls"); got != "" {
		t.Fatalf("a caller without a user lists %q", got)
	}
	// "No such file", or "Permission denied" when the kernel still has the
	// share's name from someone else's request.
	e.refused(nobody, "cat media/hello.txt", "")
	// Root -- Samba resolving a share's path -- may look names up and read
	// attributes, and nothing more.
	if got := e.must(0, "ls"); got != "" {
		t.Fatalf("root lists %q", got)
	}
	if got := e.must(0, "realpath media/hello.txt && stat -c %s media/hello.txt"); !strings.HasSuffix(got, "/media/hello.txt\n5") {
		t.Fatalf("root resolving a path = %q", got)
	}
	e.refused(0, "cat media/hello.txt", "Permission denied")
	e.refused(0, "ls media", "Permission denied")
	e.refused(0, "touch media/x", "Permission denied")
	e.refused(0, "rm media/hello.txt", "Permission denied")
}

// TestAccessIsCheckedOnEveryRequest takes a share away from someone with a
// file open and in the kernel's caches.
func TestAccessIsCheckedOnEveryRequest(t *testing.T) {
	e := newEnv(t)
	e.must(alice, "cat media/hello.txt")
	e.users.set("alice")
	time.Sleep(20 * time.Millisecond) // past the kernel's cache
	e.refused(alice, "cat media/hello.txt", "")
	e.users.set("alice", e.grant(false))
	e.refused(alice, "echo x >> media/hello.txt", "Permission denied")

	// A file already open stops working too. The second read is far from
	// the first, so the kernel has to ask. Since Linux 7.0 the kernel reads
	// FUSE files through iomap, which reports any failed read as an I/O
	// error: the refusal reads "Permission denied" before 7.0 and
	// "Input/output error" from it on. The same read with access kept, of
	// another file so the kernel's cache doesn't answer, shows it is the
	// refusal that fails it.
	e.users.set("alice", e.grant(true))
	fifoDir, err := os.MkdirTemp("", "fuse-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(fifoDir)
	os.Chmod(fifoDir, 0o755) // alice reads the fifo
	fifo := filepath.Join(fifoDir, "go")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	// Opened for reading and writing, the fifo never blocks this test, even
	// if the script fails before reading it.
	go_, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer go_.Close()
	readFar := func(name string, revoke bool) (string, error) {
		e.vol.WriteFile(ctx, "media/"+name, make([]byte, 512<<10), 0o644)
		cmd := e.command(alice, `exec 3<media/`+name+` && dd bs=1 count=1 <&3 2>/dev/null >/dev/null && read x < `+fifo+` && dd bs=4096 skip=120 count=1 <&3 >/dev/null`)
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond) // the file is open and read once
		if revoke {
			e.users.set("alice")
		}
		go_.Write([]byte("\n"))
		err := cmd.Wait()
		return out.String(), err
	}
	if out, err := readFar("kept", false); err != nil {
		t.Fatalf("reading an open file, access kept: %v\n%s", err, out)
	}
	out, err := readFar("big", true)
	if err == nil || (!strings.Contains(out, "Permission denied") && !strings.Contains(out, "Input/output error")) {
		t.Fatalf("reading an open file after revoking: %v\n%s", err, out)
	}
}

// TestChildrenDoNotInheritTheDevice checks programs this process starts --
// smbd -- do not get the FUSE device: holding it, they would keep a dead
// server's mount alive and hang on it.
func TestChildrenDoNotInheritTheDevice(t *testing.T) {
	newEnv(t)
	out, err := exec.Command("sh", "-c", "ls -l /proc/$$/fd").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "/dev/fuse") {
		t.Fatalf("a child inherited the FUSE device:\n%s", out)
	}
}

// TestFilesHeldOpenAreStored writes to a file and keeps it open, as Samba
// does for its clients: the writes are stored once they pause.
func TestFilesHeldOpenAreStored(t *testing.T) {
	e := newEnv(t)
	cmd := e.command(alice, "exec 3>media/held && printf 'kept open' >&3 && exec sleep 3")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got, _ := e.vol.ReadFile(ctx, "media/held"); string(got) == "kept open" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the writes of a file held open were not stored")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cmd.ProcessState != nil {
		t.Fatal("the file was closed before the check")
	}
}

// TestRenamedElsewhere moves files with the VFS, as another protocol
// would: the mount follows them, and loses one that leaves the share.
func TestRenamedElsewhere(t *testing.T) {
	e := newEnv(t)
	e.must(alice, "cat media/hello.txt")
	if err := e.vol.Rename(ctx, "media/hello.txt", "media/sub/renamed.txt"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if got := e.must(alice, "cat media/sub/renamed.txt"); got != "hello" {
		t.Fatalf("after a rename elsewhere: %q", got)
	}
	e.vol.Rename(ctx, "media/sub/renamed.txt", "outside.txt")
	time.Sleep(20 * time.Millisecond)
	e.refused(alice, "cat media/sub/renamed.txt", "")
}

func TestFullVolume(t *testing.T) {
	e := newEnv(t)
	if _, err := e.f.CreateVolume(ctx, "small", "standard", 100<<10); err != nil {
		t.Fatal(err)
	}
	small, _ := e.f.Volume(ctx, "small")
	e.users.set("alice", adapter.Grant{ID: 4, Share: "small", Volume: small, Root: "/", Writable: true})
	// df shows the quota: 100 KiB, in 4 KiB blocks.
	if got := e.must(alice, "df -B1 small | tail -1 | awk '{print $2, $4}'"); got != "102400 102400" {
		t.Fatalf("df size and free = %q", got)
	}
	// The write fails when the file is closed: that is when it is stored.
	e.refused(alice, "head -c 200000 /dev/zero > small/big", "No space")
}
