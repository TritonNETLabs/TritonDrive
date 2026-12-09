//go:build linux

package nfs

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestKernelClientLocks: Linux's own NFS client mounts a share without
// nolock and locks through the server (ADR-0030): it finds the lock
// manager through the port mapper on port 111 -- which also takes the
// client's registrations, as rpcbind would on this one machine -- its
// locks bind other protocols, theirs it, and a lock it waits for is
// granted by calling it back. It needs root, mount and the kernel's NFS
// client: the "shares" test service.
func TestKernelClientLocks(t *testing.T) {
	if os.Geteuid() != 0 || !mayMount() {
		t.Skip("needs root, with leave to mount")
	}
	if fss, _ := os.ReadFile("/proc/filesystems"); !strings.Contains(string(fss), "\tnfs\n") {
		t.Skip("needs the kernel's NFS client")
	}
	pmap, err := net.Listen("tcp", "127.0.0.1:111")
	if err != nil {
		t.Skip("port 111 is taken: ", err)
	}
	pmapUDP, err := net.ListenPacket("udp", "127.0.0.1:111")
	if err != nil {
		pmap.Close()
		t.Skip("port 111 is taken: ", err)
	}
	free, _ := net.Listen("tcp", "127.0.0.1:0")
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	e := newEnv(t, time.Minute, func(c *Config) { c.Port = port })
	go e.srv.ServePortmapper(pmap)
	go e.srv.ServePortmapperUDP(pmapUDP)
	udp, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	go e.srv.ServeUDP(udp)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789abcdefghij"), 0o644)
	a, _ := e.vol.Stat(ctx, "media/a.txt")

	mnt := t.TempDir()
	opts := fmt.Sprintf("vers=3,proto=tcp,port=%d,mountport=%d,mountproto=tcp,addr=127.0.0.1,soft,timeo=50,retrans=2", port, port)
	if out, err := exec.Command("mount", "-i", "-t", "nfs", "-o", opts, "127.0.0.1:/media", mnt).CombinedOutput(); err != nil {
		t.Fatalf("mount: %v\n%s", err, out)
	}
	t.Cleanup(func() { exec.Command("umount", "-f", "-l", mnt).Run() })

	// lock runs a process taking a POSIX lock -- waiting for it if wait --
	// that says "locked", or the errno it failed with, and holds the lock
	// until its input ends.
	lock := func(start, length int, wait bool) (string, func()) {
		t.Helper()
		flags := "fcntl.LOCK_EX | fcntl.LOCK_NB"
		if wait {
			flags = "fcntl.LOCK_EX"
		}
		py := fmt.Sprintf(`import fcntl, os, sys
fd = os.open(%q, os.O_RDWR)
try:
    fcntl.lockf(fd, %s, %d, %d)
    print("locked", flush=True)
    sys.stdin.read()
except OSError as e:
    print("errno", e.errno, flush=True)
`, mnt+"/a.txt", flags, length, start)
		c := exec.Command("python3", "-c", py)
		in, _ := c.StdinPipe()
		out, _ := c.StdoutPipe()
		c.Stderr = os.Stderr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		lines := make(chan string, 1)
		go func() {
			l, _ := bufio.NewReader(out).ReadString('\n')
			lines <- strings.TrimSpace(l)
		}()
		release := func() {
			in.Close()
			io.Copy(io.Discard, out)
			c.Wait()
		}
		if wait {
			// The caller reads lines itself, once it lets the lock go.
			return "", func() {
				select {
				case l := <-lines:
					if l != "locked" {
						t.Errorf("the waiting lock: %q", l)
					}
				case <-time.After(20 * time.Second):
					t.Error("the waiting lock was never granted")
				}
				release()
			}
		}
		select {
		case l := <-lines:
			return l, release
		case <-time.After(30 * time.Second):
			release()
			t.Fatal("no answer to a lock")
			return "", nil
		}
	}

	got, release := lock(0, 5, false)
	if got != "locked" {
		t.Fatalf("the kernel client's lock: %q", got)
	}
	held := e.vol.FileLocks(a.ID)
	if len(held) != 1 || held[0].Owner.Protocol != "nfs" || held[0].Start != 0 || held[0].End != 4 {
		t.Fatalf("held = %+v", held)
	}
	viaWebDAV := vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "webdav"})
	if err := e.vol.WriteFile(viaWebDAV, "media/a.txt", []byte("over it"), 0o644); err == nil {
		t.Fatal("another protocol overwrote what the kernel client locked")
	}
	release()
	waitFor(t, "the kernel client's unlock", func() bool { return len(e.vol.FileLocks(a.ID)) == 0 })

	// Another protocol's lock refuses the kernel client's, and once it
	// goes, the client waiting for it is called back.
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 10, End: 19}, false); err != nil {
		t.Fatal(err)
	}
	if got, release := lock(12, 2, false); got != "errno 11" && got != "errno 13" {
		release()
		t.Fatalf("a lock over SMB's: %q", got)
	} else {
		release()
	}
	_, waited := lock(12, 2, true)
	time.Sleep(time.Second)
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	waited()
	waitFor(t, "the waited lock's unlock", func() bool { return len(e.vol.FileLocks(a.ID)) == 0 })
}

// mayMount reports whether this process holds CAP_SYS_ADMIN, which mount
// needs: root in a container without it is refused.
func mayMount() bool {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(status), "\n") {
		if hex, ok := strings.CutPrefix(line, "CapEff:"); ok {
			caps, err := strconv.ParseUint(strings.TrimSpace(hex), 16, 64)
			return err == nil && caps&(1<<21) != 0
		}
	}
	return false
}
