//go:build linux

package smb

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Locks and client caching across protocols (ADR-0028), through Samba.

func needImpacket(t *testing.T) {
	t.Helper()
	if exec.Command("python3", "-c", "import impacket").Run() != nil {
		t.Skip("needs python3-impacket")
	}
}

// smbc runs testdata/smbc.py, an SMB3 client that takes byte-range locks.
func (e *env) smbc(mode, user, name string, args ...int) string {
	e.t.Helper()
	cmd := []string{"testdata/smbc.py", mode, fmt.Sprint(e.port), user, e.pw[user], name}
	for _, a := range args {
		cmd = append(cmd, fmt.Sprint(a))
	}
	out, err := exec.Command("python3", cmd...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("smbc %s: %v\n%s", strings.Join(cmd[1:3], " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// smbHold takes an exclusive byte-range lock over SMB and holds it until
// the returned function is called.
func (e *env) smbHold(user, name string, start, length int) (release func()) {
	e.t.Helper()
	return e.smbKeep("locked", "hold", user, name, fmt.Sprint(start), fmt.Sprint(length))
}

// smbKeep runs testdata/smbc.py in a mode that keeps what it took until
// the returned function is called, once it has said want.
func (e *env) smbKeep(want, mode, user, name string, args ...string) (release func()) {
	e.t.Helper()
	c := exec.Command("python3", append([]string{"testdata/smbc.py", mode, fmt.Sprint(e.port), user, e.pw[user], name}, args...)...)
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		e.t.Fatal(err)
	}
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != want {
		in.Close()
		c.Wait()
		e.t.Fatalf("SMB %s on %s: %q", mode, name, line)
	}
	return func() {
		in.Close()
		io.Copy(io.Discard, out)
		c.Wait()
	}
}

var viaWebDAV = vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "webdav"})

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

// TestLocksAcrossProtocols: an SMB client's byte-range lock binds the other
// protocols, and SMB clients each other's, whichever users they are; a
// WebDAV lock binds SMB clients.
func TestLocksAcrossProtocols(t *testing.T) {
	e := newEnv(t, func(e *env) {
		e.dir.grants["bob"][0].Writable = true
		e.dir.shares["media"]["bob"] = true
	})
	needImpacket(t)
	if err := e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	release := e.smbHold("alice", "a.txt", 0, 10)
	if err := readVia(e.vol, "media/a.txt", 5, 1); !errors.Is(err, vfs.ErrLockConflict) {
		t.Fatalf("another protocol reads what SMB locked: %v", err)
	}
	if err := readVia(e.vol, "media/a.txt", 10, 6); err != nil {
		t.Fatalf("another protocol reads past the lock: %v", err)
	}
	// Another user's smbd sees alice's lock: Samba's lock directory is
	// open to every smbd.
	if got := e.smbc("lock", "bob", "a.txt", 5, 10); !strings.HasPrefix(got, "refused") {
		t.Fatalf("bob's overlapping SMB lock: %q", got)
	}
	if got := e.smbc("lock", "bob", "a.txt", 12, 2); got != "locked" {
		t.Fatalf("bob's lock beside it: %q", got)
	}
	release()
	if err := readVia(e.vol, "media/a.txt", 5, 1); err != nil {
		t.Fatalf("a read once the SMB client let go: %v", err)
	}
	// Share modes stay Samba's, among the SMB clients of every user: an
	// smbd that could not look into Samba's lock directory would take
	// alice's open for stale.
	release = e.smbKeep("opened", "deny-write", "alice", "a.txt")
	if got := e.smbc("open-write", "bob", "a.txt"); !strings.HasPrefix(got, "refused") {
		t.Fatalf("bob opening for writing what alice denies others writing: %q", got)
	}
	release()
	if got := e.smbc("open-write", "bob", "a.txt"); got != "opened" {
		t.Fatalf("bob opening for writing once alice closed: %q", got)
	}

	// A WebDAV lock: SMB clients read, but neither lock nor write.
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	dav := vfs.LockOwner{Protocol: "webdav", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: dav, Kind: vfs.WriteLock, End: vfs.MaxOffset}, false); err != nil {
		t.Fatal(err)
	}
	if got := e.smbc("lock", "alice", "a.txt", 0, 1); !strings.HasPrefix(got, "refused") {
		t.Fatalf("an SMB lock under a WebDAV lock: %q", got)
	}
	if got := e.smbc("write", "alice", "a.txt", 0); !strings.HasPrefix(got, "refused") {
		t.Fatalf("an SMB write under a WebDAV lock: %q", got)
	}
	local := t.TempDir() + "/a.txt"
	e.must("bob", "get a.txt "+local)
	if got, _ := os.ReadFile(local); string(got) != "0123456789abcdef" {
		t.Fatalf("an SMB read under a WebDAV lock: %q", got)
	}
	e.vol.Unlock(a.ID, dav, 0, vfs.MaxOffset)
	if got := e.smbc("write", "alice", "a.txt", 0); got != "wrote" {
		t.Fatalf("an SMB write once unlocked: %q", got)
	}
}

// TestClientCaching: SMB clients get leases, but on a share edited over
// other protocols too, none.
func TestClientCaching(t *testing.T) {
	for _, uncached := range []bool{false, true} {
		e := newEnv(t, func(e *env) {
			if uncached {
				e.dir.uncached = map[string]bool{"media": true}
			}
		})
		needImpacket(t)
		want := "lease 7" // read, write and handle caching
		if uncached {
			want = "lease 0"
		}
		if got := e.smbc("lease", "alice", "hello.txt"); got != want {
			t.Fatalf("caching off %v: %q, want %q", uncached, got, want)
		}
	}
}
