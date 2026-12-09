//go:build linux

package nfs

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
)

// Linux's client and NFSv4 read delegations (ADR-0043).

// holdOpen runs a process holding path open to read, which reads it all
// again at each call of read.
func holdOpen(t *testing.T, path string) (read func() string, done func()) {
	t.Helper()
	py := fmt.Sprintf(`import sys
f = open(%q)
for _ in sys.stdin:
    f.seek(0)
    print(f.read(), flush=True)
`, path)
	c := exec.Command("python3", "-c", py)
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(out)
	read = func() string {
		t.Helper()
		got := make(chan string, 1)
		go func() {
			l, _ := lines.ReadString('\n')
			got <- strings.TrimSuffix(l, "\n")
		}()
		io.WriteString(in, "\n")
		select {
		case l := <-got:
			return l
		case <-time.After(30 * time.Second):
			t.Fatal("no answer from the reader")
			return ""
		}
	}
	done = func() {
		in.Close()
		io.Copy(io.Discard, out)
		c.Wait()
	}
	return read, done
}

// TestKernelNFSv4Delegations: Linux's client, reading a file, gets a read
// delegation, and reads it again without asking the server; the file
// changed over SMB, the delegation comes back first and the next read has
// the change.
func TestKernelNFSv4Delegations(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("one"), 0o644)
	mnt := mount4(t, e, "4.2")
	if got := sh(t, "cat "+mnt+"/a.txt"); got != "one" {
		t.Fatalf("read %q", got)
	}
	waitFor(t, "a delegation", func() bool { return e.srv.v4.Stats().Delegations == 1 })
	before := e.srv.v4.Stats().Ops
	for range 3 {
		if got := sh(t, "cat "+mnt+"/a.txt"); got != "one" {
			t.Fatalf("read again %q", got)
		}
	}
	// The folder, not delegated, is still asked after (GETATTR): the mount
	// caches no attributes.
	after := e.srv.v4.Stats().Ops
	for _, op := range []nfsv4.Op{nfsv4.OpOpen, nfsv4.OpRead, nfsv4.OpAccess} {
		if n := after[op] - before[op]; n != 0 {
			t.Errorf("read three times more under a delegation: %d %v", n, op)
		}
	}

	start := time.Now()
	if err := e.vol.WriteFile(via("smb"), "media/a.txt", []byte("two, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("the change over SMB waited %v for the delegation", time.Since(start).Round(time.Millisecond))
	if got := sh(t, "cat "+mnt+"/a.txt"); got != "two, longer" {
		t.Errorf("read after the change: %q", got)
	}
	if st := e.srv.v4.Stats(); st.Recalls != 1 || st.Revocations != 0 {
		t.Errorf("recalls %d, revocations %d", st.Recalls, st.Revocations)
	}
}

// TestKernelNFSv4DelegationsAcrossRestarts: a file Linux's client holds
// open, delegated, is changed while the server restarts; the client's
// reclaim gets no delegation, and it reads the change.
func TestKernelNFSv4DelegationsAcrossRestarts(t *testing.T) {
	port := fixedPort(t)
	e := newEnv(t, time.Minute, func(c *Config) { c.Port = port; c.Lease = 10 * time.Second })
	e.vol.WriteFile(ctx, "media/a.txt", []byte("one"), 0o644)
	mnt := mount4(t, e, "4.2")
	read, done := holdOpen(t, mnt+"/a.txt")
	defer done()
	if got := read(); got != "one" {
		t.Fatalf("read %q", got)
	}
	waitFor(t, "a delegation", func() bool { return e.srv.v4.Stats().Delegations == 1 })

	e.restart()
	if err := e.vol.WriteFile(via("smb"), "media/a.txt", []byte("two, after the restart"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "two, after the restart" {
		t.Errorf("read after the restart: %q", got)
	}
	if st := e.srv.v4.Stats(); st.Delegations != 0 || st.Ops[nfsv4.OpOpen] == 0 {
		t.Errorf("after reclaiming: %d delegations, %d OPENs", st.Delegations, st.Ops[nfsv4.OpOpen])
	}
	done()
	// Unmount while the server runs: the restart's server closes before
	// the mount's cleanup, and an unmount without a server waits for it.
	run(t, "umount -f -l "+mnt)
}
