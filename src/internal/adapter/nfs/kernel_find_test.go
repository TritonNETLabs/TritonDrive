//go:build linux

package nfs

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// find over Linux's NFS clients: it asks a listing only for names and file
// types, which come with a listing's attributes (ADR-0039). These tests
// need root, mount and the kernel's NFS client: the "shares" test service.

// TestKernelFindNFS3: find gets every file's type from the listing, without
// looking files up: the first READDIRPLUS reply is small enough for
// Linux's client to go on with READDIRPLUS (nfsv3.FirstPagePlus).
func TestKernelFindNFS3(t *testing.T) {
	if os.Geteuid() != 0 || !mayMount() {
		t.Skip("needs root, with leave to mount")
	}
	if fss, _ := os.ReadFile("/proc/filesystems"); !strings.Contains(string(fss), "\tnfs\n") {
		t.Skip("needs the kernel's NFS client")
	}
	port := fixedPort(t)
	e := newEnv(t, time.Minute, func(c *Config) { c.Port = port })
	findFiles(t, e)
	mnt := t.TempDir()
	opts := fmt.Sprintf("vers=3,proto=tcp,port=%d,mountport=%d,mountproto=tcp,addr=127.0.0.1,nolock,soft,timeo=50,retrans=2", port, port)
	if out, err := exec.Command("mount", "-i", "-t", "nfs", "-o", opts, "127.0.0.1:/media", mnt).CombinedOutput(); err != nil {
		t.Fatalf("mount: %v\n%s", err, out)
	}
	t.Cleanup(func() { exec.Command("umount", "-f", "-l", mnt).Run() })
	findWithoutLookups(t, mnt)
}

// TestKernelFindNFSv42: as over NFS 3, with the first page of a listing
// that asks for handles (nfsv4.FirstPageWithHandles). Linux's client from
// 6.8 asks for file types on every page, and passes without it.
func TestKernelFindNFSv42(t *testing.T) {
	e := newEnv(t, time.Minute)
	findFiles(t, e)
	findWithoutLookups(t, mount4(t, e, "4.2"))
}

// findFileCount is how many files findFiles makes in the share's folder
// tree.
const findFileCount = 500

func findFiles(t *testing.T, e *env) {
	t.Helper()
	if err := e.vol.MkdirAll(ctx, "media/tree", 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range findFileCount {
		if err := e.vol.WriteFile(ctx, fmt.Sprintf("media/tree/f-%04d", i), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// findWithoutLookups runs find over the folder tree on the mount at mnt,
// failing the test if the client looked its files up.
func findWithoutLookups(t *testing.T, mnt string) {
	t.Helper()
	before := lookups(t, mnt)
	out := sh(t, "find "+mnt+"/tree -type f | wc -l")
	if n, _ := strconv.Atoi(strings.TrimSpace(out)); n != findFileCount {
		t.Fatalf("find found %s files, want %d", strings.TrimSpace(out), findFileCount)
	}
	if n := lookups(t, mnt) - before; n > 5 {
		t.Fatalf("find looked up %d names in a folder of %d files", n, findFileCount)
	}
}

// lookups is how many LOOKUPs the client has sent over the mount at mnt,
// from its statistics in /proc/self/mountstats.
func lookups(t *testing.T, mnt string) int {
	t.Helper()
	stats, err := os.ReadFile("/proc/self/mountstats")
	if err != nil {
		t.Fatal(err)
	}
	in := false
	for _, line := range strings.Split(string(stats), "\n") {
		if strings.HasPrefix(line, "device ") {
			in = strings.Contains(line, " mounted on "+mnt+" ")
			continue
		}
		if f := strings.Fields(line); in && len(f) > 1 && f[0] == "LOOKUP:" {
			n, err := strconv.Atoi(f[1])
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatalf("no LOOKUP statistics for %s in /proc/self/mountstats", mnt)
	return 0
}
