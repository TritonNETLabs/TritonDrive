//go:build linux

package fuse

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Locks and caches across protocols (ADR-0028).

var (
	viaWebDAV = vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "webdav"})
	viaSMB    = vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "smb"})
)

// lockPy takes a lock on a file in the mount -- a process's POSIX lock, or
// an open file description's, as Samba takes them -- says "locked", and
// holds it until its input ends. "test" prints what a read lock and a
// write lock over the range would meet, as Samba asks before its I/O;
// "write" writes a byte. Refusals print their errno.
const lockPy = `
import fcntl, os, struct, sys
mode, path, start, length = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
F_OFD_GETLK, F_OFD_SETLK = 36, 37
def flock(kind):
    return struct.pack('hhqqixxxx', kind, 0, start, length, 0)
fd = os.open(path, os.O_RDWR if mode in ('posix-w', 'ofd-w', 'write') else os.O_RDONLY)
try:
    if mode == 'posix-w':
        fcntl.lockf(fd, fcntl.LOCK_EX | fcntl.LOCK_NB, length, start)
    elif mode in ('ofd-w', 'ofd-r'):
        fcntl.fcntl(fd, F_OFD_SETLK, flock(fcntl.F_WRLCK if mode == 'ofd-w' else fcntl.F_RDLCK))
    elif mode == 'test':
        names = {fcntl.F_RDLCK: 'read-locked', fcntl.F_WRLCK: 'write-locked', fcntl.F_UNLCK: 'free'}
        got = [struct.unpack('hhqqixxxx', fcntl.fcntl(fd, F_OFD_GETLK, flock(k)))[0] for k in (fcntl.F_RDLCK, fcntl.F_WRLCK)]
        print(' '.join(names[g] for g in got))
        sys.exit(0)
    elif mode == 'write':
        os.pwrite(fd, b'x', start)
        print('wrote')
        sys.exit(0)
except OSError as e:
    print('errno', e.errno)
    sys.exit(0)
print('locked', flush=True)
sys.stdin.read()
`

// lockPy writes lock.py where the test users can read it.
func (e *env) lockPy() string {
	e.t.Helper()
	dir, err := os.MkdirTemp("", "fuse-test-py")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { os.RemoveAll(dir) })
	os.Chmod(dir, 0o755)
	p := filepath.Join(dir, "lock.py")
	if err := os.WriteFile(p, []byte(lockPy), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// hold runs lock.py as uid until the returned function is called. That
// waits for the locks to go: the kernel tells the mount the file closed,
// and the mount drops its locks, after the process has gone.
func (e *env) hold(uid int, py, mode, path string, start, length int) (release func()) {
	e.t.Helper()
	c := e.command(uid, "exec python3 "+py+" "+mode+" "+path+" "+strconv.Itoa(start)+" "+strconv.Itoa(length))
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		e.t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	if strings.TrimSpace(line) != "locked" {
		in.Close()
		c.Wait()
		e.t.Fatalf("%s lock on %s: %q", mode, path, line)
	}
	return func() {
		in.Close()
		io.Copy(io.Discard, out)
		c.Wait()
		ent, err := e.vol.Stat(ctx, path)
		if err != nil {
			e.t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); len(e.vol.FileLocks(ent.ID)) > 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				e.t.Fatalf("%s lock on %s: still held 5 s after its file closed: %+v", mode, path, e.vol.FileLocks(ent.ID))
			}
		}
	}
}

// readVia reads n bytes at off of the volume's file p as another protocol.
func readVia(v *vfs.Volume, p string, off, n int64) error {
	f, err := v.Open(viaWebDAV, p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadAt(make([]byte, n), off)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return err
}

// TestLocksThroughTheMount: Samba's byte-range locks, as POSIX locks on the
// mount, bind the other protocols, and theirs bind the mount's I/O.
func TestLocksThroughTheMount(t *testing.T) {
	e := newEnv(t)
	py := e.lockPy()
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	for _, mode := range []string{"posix-w", "ofd-w"} {
		release := e.hold(alice, py, mode, "media/a.txt", 0, 3)
		if err := readVia(e.vol, "media/a.txt", 2, 1); !errors.Is(err, vfs.ErrLockConflict) {
			t.Fatalf("%s: another protocol reads the locked range: %v", mode, err)
		}
		if err := readVia(e.vol, "media/a.txt", 3, 5); err != nil {
			t.Fatalf("%s: another protocol reads past it: %v", mode, err)
		}
		// Administrators see who holds it (ADR-0030).
		a, _ := e.vol.Stat(ctx, "media/a.txt")
		if held := e.vol.FileLocks(a.ID); len(held) != 1 || held[0].Holder != "alice over SMB" || held[0].Since.IsZero() {
			t.Fatalf("%s: locks held = %+v", mode, held)
		}
		// Another mount client asks, as Samba does before its I/O.
		if got := e.must(bob, "python3 "+py+" test media/a.txt 0 3"); got != "write-locked write-locked" {
			t.Fatalf("%s: a test of the locked range = %q", mode, got)
		}
		if got := e.must(bob, "python3 "+py+" test media/a.txt 3 3"); got != "free free" {
			t.Fatalf("%s: a test past it = %q", mode, got)
		}
		// The mount's own I/O is not refused: Samba decides among its
		// clients.
		if got := e.must(alice, "python3 "+py+" write media/a.txt 1 1"); got != "wrote" {
			t.Fatalf("%s: another mount client writes in the lock = %q", mode, got)
		}
		// The lock goes when its file closes.
		release()
		if err := readVia(e.vol, "media/a.txt", 2, 1); err != nil {
			t.Fatalf("%s: a read once the file closed: %v", mode, err)
		}
	}
	// Mount clients' locks conflict as POSIX locks do.
	release := e.hold(alice, py, "ofd-r", "media/a.txt", 0, 5)
	if got := e.must(bob, "python3 "+py+" test media/a.txt 4 1"); got != "free read-locked" {
		t.Fatalf("a test under a shared lock = %q", got)
	}
	if got := e.must(alice, "python3 "+py+" ofd-w media/a.txt 4 1 </dev/null"); got != "errno 11" {
		t.Fatalf("an exclusive lock over another's shared one = %q", got)
	}
	release()

	// A WebDAV lock: the mount reads, but neither writes, locks nor
	// deletes.
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	dav := vfs.LockOwner{Protocol: "webdav", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: dav, Kind: vfs.WriteLock, End: vfs.MaxOffset}, false); err != nil {
		t.Fatal(err)
	}
	if got := e.must(alice, "cat media/a.txt"); got != "0x23456789" {
		t.Fatalf("a read under a WebDAV lock = %q", got)
	}
	if got := e.must(alice, "python3 "+py+" write media/a.txt 0 1"); got != "errno 13" {
		t.Fatalf("a write under a WebDAV lock = %q", got)
	}
	if got := e.must(alice, "python3 "+py+" ofd-r media/a.txt 0 1 </dev/null"); got != "errno 11" {
		t.Fatalf("a shared lock under a WebDAV lock = %q", got)
	}
	if got := e.must(bob, "python3 "+py+" test media/a.txt 0 1"); got != "free write-locked" {
		t.Fatalf("a test under a WebDAV lock = %q", got)
	}
	e.refused(alice, "rm media/a.txt", "Permission denied")
	e.vol.Unlock(a.ID, dav, 0, vfs.MaxOffset)
	if got := e.must(alice, "python3 "+py+" write media/a.txt 0 1"); got != "wrote" {
		t.Fatalf("a write once unlocked = %q", got)
	}
}

// TestOtherProtocolsChangesShowAtOnce: with the kernel keeping names and
// attributes for an hour, other protocols' changes still show at once: the
// mount tells the kernel to drop what it kept. The mount's own changes the
// kernel saw happen.
func TestOtherProtocolsChangesShowAtOnce(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.CacheFor = time.Hour })
	// soon waits for the mount to show want: the kernel is told after the
	// change, by the mount's own goroutine.
	soon := func(script, want string) {
		t.Helper()
		var got string
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got, _ = e.as(alice, script); got == want {
				return
			}
		}
		t.Fatalf("%s: %q, want %q", script, got, want)
	}
	e.must(alice, "stat -c %s media/hello.txt; ls media")
	// A file changed, made, renamed and deleted elsewhere.
	if err := e.vol.WriteFile(viaWebDAV, "media/hello.txt", []byte("hello, longer now"), 0o644); err != nil {
		t.Fatal(err)
	}
	soon("stat -c %s media/hello.txt", "17")
	if got := e.must(alice, "cat media/hello.txt"); got != "hello, longer now" {
		t.Fatalf("content after a change elsewhere = %q", got)
	}
	if err := e.vol.WriteFile(viaWebDAV, "media/new.txt", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	soon("cat media/new.txt", "new")
	if err := e.vol.Rename(viaWebDAV, "media/new.txt", "media/renamed.txt"); err != nil {
		t.Fatal(err)
	}
	soon("ls media | tr '\\n' ' '", "hello.txt renamed.txt sub")
	soon("cat media/new.txt 2>&1 | grep -c 'No such file'", "1")
	e.must(alice, "stat media/sub")
	if err := e.vol.RemoveAll(viaWebDAV, "media/sub"); err != nil {
		t.Fatal(err)
	}
	soon("stat media/sub 2>&1 | grep -c 'No such file'", "1")
	// The mount's own protocol: the kernel keeps what it has.
	if err := e.vol.WriteFile(viaSMB, "media/renamed.txt", []byte("changed as if over SMB"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := e.must(alice, "stat -c %s media/renamed.txt"); got != "3" {
		t.Fatalf("size after a change the mount made itself = %q, want the kernel's 3", got)
	}
}

// A file changed over another protocol reads new through the mount as soon
// as the change is acknowledged: the commit waits for the kernel to drop
// what it cached (DropWait). Samba reading for an SMB client right after
// the change got the old pages before.
func TestOtherProtocolsContentReadsNewAtOnce(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.CacheFor = time.Hour })
	for i := range 5 {
		e.must(alice, "cat media/hello.txt >/dev/null") // the kernel caches the pages
		want := fmt.Sprintf("version %d of the file", i)
		if err := e.vol.WriteFile(viaWebDAV, "media/hello.txt", []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := e.must(alice, "cat media/hello.txt"); got != want {
			t.Fatalf("read right after a change elsewhere = %q, want %q", got, want)
		}
	}
}

// Only a change to a file whose pages the kernel may hold waits for its
// drop: a file the mount never read or wrote does not hold its writer up.
// The drops run on the mount's own goroutine: a change that does not wait
// is dropped a moment later. DropWait is long here so that a slow runner
// does not end the wait before the drop.
func TestOnlyCachedFilesWaitForTheirDrop(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.CacheFor, c.DropWait = time.Hour, 10*time.Second })
	id := func() int64 {
		st, err := e.vol.Stat(ctx, "media/hello.txt")
		if err != nil {
			t.Fatal(err)
		}
		return st.ID
	}
	if e.m.c.mayHold(id()) {
		t.Fatal("a file the mount never read counts as cached")
	}
	if err := e.vol.WriteFile(viaWebDAV, "media/hello.txt", []byte("changed elsewhere"), 0o644); err != nil {
		t.Fatal(err)
	}
	if e.m.c.mayHold(id()) {
		t.Fatal("a change elsewhere made the file count as cached")
	}
	// A read before that change's drop loses its mark to the drop, as it
	// loses its pages: read until a read comes after it.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		e.must(alice, "cat media/hello.txt >/dev/null")
		if e.m.c.mayHold(id()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a file the mount read does not count as cached")
		}
	}
	if err := e.vol.WriteFile(viaWebDAV, "media/hello.txt", []byte("changed again"), 0o644); err != nil {
		t.Fatal(err)
	}
	if e.m.c.mayHold(id()) {
		t.Fatal("the drop left the file counted as cached")
	}
	if got := e.must(alice, "cat media/hello.txt"); got != "changed again" {
		t.Fatalf("read after the change = %q", got)
	}
}
