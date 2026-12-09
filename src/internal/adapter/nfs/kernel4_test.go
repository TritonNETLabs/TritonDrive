//go:build linux

package nfs

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// Linux's own NFS client over NFSv4.2 and 4.1 (ADR-0031). The tests need
// root, mount and the kernel's NFSv4 client: the "shares" test service.

// mount4 mounts the share media with NFSv4 of the minor version vers, on
// the env's port, and returns where.
func mount4(t *testing.T, e *env, vers string) string {
	t.Helper()
	if os.Geteuid() != 0 || !mayMount() {
		t.Skip("needs root, with leave to mount")
	}
	if fss, _ := os.ReadFile("/proc/filesystems"); !strings.Contains(string(fss), "\tnfs4\n") {
		t.Skip("needs the kernel's NFSv4 client")
	}
	_, port, _ := net.SplitHostPort(e.addr)
	mnt := t.TempDir()
	opts := fmt.Sprintf("vers=%s,proto=tcp,port=%s,addr=127.0.0.1,soft,timeo=50,retrans=2,actimeo=0,wsize=65536", vers, port)
	if out, err := exec.Command("mount", "-i", "-t", "nfs4", "-o", opts, "127.0.0.1:/media", mnt).CombinedOutput(); err != nil {
		t.Fatalf("mount: %v\n%s", err, out)
	}
	t.Cleanup(func() { exec.Command("umount", "-f", "-l", mnt).Run() })
	return mnt
}

// fixedPort is a free port, for a server that must keep it across a
// restart.
func fixedPort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// sh runs a shell command, failing the test if it fails.
func sh(t *testing.T, cmd string) string {
	t.Helper()
	out, err := run(t, cmd)
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

// shFails runs a shell command that must fail, returning its output.
func shFails(t *testing.T, cmd string) string {
	t.Helper()
	out, err := run(t, cmd)
	if err == nil {
		t.Fatalf("%s succeeded:\n%s", cmd, out)
	}
	return string(out)
}

// run runs a shell command, telling of slow ones.
func run(t *testing.T, cmd string) ([]byte, error) {
	t.Helper()
	start := time.Now()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if d := time.Since(start); d > time.Second {
		t.Logf("%s took %v", cmd, d.Round(time.Millisecond))
	}
	return out, err
}

// TestKernelNFSv4Snapshots: a share's snapshots, in its hidden folder,
// read-only, with inode numbers of their own (ADR-0029).
func TestKernelNFSv4Snapshots(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("before"), 0o644)
	s, err := e.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "media/a.txt", []byte("after, and longer"), 0o644)
	mnt := mount4(t, e, "4.2")
	snap := mnt + "/" + adapter.SnapshotDir + "/" + adapter.SnapshotName(s)

	if got := sh(t, "ls -A "+mnt); strings.Contains(got, adapter.SnapshotDir) {
		t.Errorf("the share lists the snapshots folder:\n%s", got)
	}
	if got := strings.TrimSpace(sh(t, "ls "+mnt+"/"+adapter.SnapshotDir)); got != adapter.SnapshotName(s) {
		t.Errorf("the snapshots folder lists %q", got)
	}
	if got := sh(t, "cat "+snap+"/a.txt"); got != "before" {
		t.Errorf("the snapshot's file: %q", got)
	}
	if got := sh(t, "cat "+mnt+"/a.txt"); got != "after, and longer" {
		t.Errorf("the live file: %q", got)
	}
	if out := shFails(t, "echo x > "+snap+"/a.txt"); !strings.Contains(out, "Read-only") {
		t.Errorf("writing a snapshot: %s", out)
	}
	shFails(t, "touch "+snap+"/new")
	if live, old := sh(t, "stat -c %i "+mnt+"/a.txt"), sh(t, "stat -c %i "+snap+"/a.txt"); live == old {
		t.Errorf("the snapshot's file has the live one's inode number, %s", live)
	}
}

// TestKernelNFSv4Files: files and folders, made, written, renamed, linked
// and removed through the mount, are the volume's; the volume's are the
// mount's; extended attributes go both ways; a read-only share refuses
// changes.
func TestKernelNFSv4Files(t *testing.T) {
	for _, vers := range []string{"4.2", "4.1"} {
		t.Run(vers, func(t *testing.T) {
			e := newEnv(t, time.Minute)
			e.vol.WriteFile(ctx, "media/hello.txt", []byte("hello from the volume"), 0o644)
			mnt := mount4(t, e, vers)

			if got := sh(t, "cat "+mnt+"/hello.txt"); got != "hello from the volume" {
				t.Fatalf("read %q", got)
			}
			sh(t, fmt.Sprintf("printf 'written over NFS' > %s/new.txt && mkdir %s/dir && mv %s/new.txt %s/dir/moved.txt", mnt, mnt, mnt, mnt))
			if b, err := e.vol.ReadFile(ctx, "media/dir/moved.txt"); err != nil || string(b) != "written over NFS" {
				t.Fatalf("the volume has %q, %v", b, err)
			}
			// A bigger file, in unstable writes the client commits. (The
			// test volume's blocks are small: each costs.)
			sh(t, fmt.Sprintf("head -c 200000 /dev/urandom > /tmp/big.%s && cp /tmp/big.%s %s/big && sync && cmp /tmp/big.%s %s/big", vers, vers, mnt, vers, mnt))
			if fi, err := e.vol.Stat(ctx, "media/big"); err != nil || fi.Size != 200000 {
				t.Fatalf("big: %+v, %v", fi, err)
			}
			sh(t, fmt.Sprintf("ln -s dir/moved.txt %s/link && ln %s/hello.txt %s/hard && chmod 600 %s/hello.txt", mnt, mnt, mnt, mnt))
			if tgt, _ := e.vol.Readlink(ctx, "media/link"); tgt != "dir/moved.txt" {
				t.Errorf("link target %q", tgt)
			}
			if got := sh(t, "cat "+mnt+"/link"); got != "written over NFS" {
				t.Errorf("through the link: %q", got)
			}
			if fi, _ := e.vol.Stat(ctx, "media/hard"); fi.Links != 2 || fi.Mode.Perm() != 0o600 {
				t.Errorf("hard link: %+v", fi)
			}
			sh(t, fmt.Sprintf("truncate -s 5 %s/hard && rm %s/hello.txt && rmdir %s/dir 2>/dev/null; rm %s/dir/moved.txt && rmdir %s/dir", mnt, mnt, mnt, mnt, mnt))
			if b, _ := e.vol.ReadFile(ctx, "media/hard"); string(b) != "hello" {
				t.Errorf("truncated: %q", b)
			}
			if _, err := e.vol.Stat(ctx, "media/dir"); err == nil {
				t.Error("the folder is still there")
			}

			// Overwriting a file truncates it.
			sh(t, "printf short > "+mnt+"/big")
			if b, _ := e.vol.ReadFile(ctx, "media/big"); string(b) != "short" {
				t.Errorf("overwritten: %d bytes", len(b))
			}

			// Changes made elsewhere are seen.
			e.vol.WriteFile(ctx, "media/hard", []byte("changed on the volume"), 0o644)
			if got := sh(t, "cat "+mnt+"/hard"); got != "changed on the volume" {
				t.Errorf("after a change elsewhere: %q", got)
			}

			if vers == "4.1" {
				// Extended attributes are NFSv4.2's.
				shFails(t, "setfattr -n user.color -v blue "+mnt+"/hard")
				return
			}

			// Extended attributes, both ways.
			sh(t, "setfattr -n user.color -v blue "+mnt+"/hard")
			if v, err := e.vol.GetXattr(ctx, "media/hard", "user.color"); err != nil || string(v) != "blue" {
				t.Errorf("the volume's attribute: %q, %v", v, err)
			}
			e.vol.SetXattr(ctx, "media/hard", "user.from.smb", []byte("dos"), vfs.XattrAny)
			if got := sh(t, "getfattr --absolute-names -d "+mnt+"/hard"); !strings.Contains(got, `user.color="blue"`) || !strings.Contains(got, `user.from.smb="dos"`) {
				t.Errorf("getfattr:\n%s", got)
			}
			sh(t, "setfattr -x user.color "+mnt+"/hard")
			if _, err := e.vol.GetXattr(ctx, "media/hard", "user.color"); err == nil {
				t.Error("the removed attribute is still there")
			}

			// The share made read-only for the client's network.
			e.hosts.set(e.grant(false))
			if out := shFails(t, "touch "+mnt+"/nope"); !strings.Contains(out, "Read-only") && !strings.Contains(out, "ermission") {
				t.Errorf("touch on a read-only share: %s", out)
			}
			if got := sh(t, "cat "+mnt+"/hard"); got != "changed on the volume" {
				t.Errorf("reading a read-only share: %q", got)
			}
		})
	}
}

// lockProc runs a process taking a POSIX lock on path, that says "locked"
// or the errno it failed with, and holds the lock until released.
func lockProc(t *testing.T, path string, start, length int, exclusive bool) (string, func()) {
	t.Helper()
	kind := "fcntl.LOCK_SH"
	if exclusive {
		kind = "fcntl.LOCK_EX"
	}
	py := fmt.Sprintf(`import fcntl, os, sys
fd = os.open(%q, os.O_RDWR)
try:
    fcntl.lockf(fd, %s | fcntl.LOCK_NB, %d, %d)
    print("locked", flush=True)
    sys.stdin.read()
except OSError as e:
    print("errno", e.errno, flush=True)
`, path, kind, length, start)
	c := exec.Command("python3", "-c", py)
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(out).ReadString('\n')
		line <- strings.TrimSpace(l)
	}()
	release := func() {
		in.Close()
		io.Copy(io.Discard, out)
		c.Wait()
	}
	select {
	case l := <-line:
		return l, release
	case <-time.After(30 * time.Second):
		release()
		t.Fatal("no answer to a lock")
		return "", nil
	}
}

// TestKernelNFSv4Locks: the client's byte-range locks are the lock
// table's, bind other protocols and NFSv3's NLM, and are bound by them;
// another protocol's lock refuses the client's reads and writes.
func TestKernelNFSv4Locks(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789abcdefghij"), 0o644)
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	mnt := mount4(t, e, "4.2")

	got, release := lockProc(t, mnt+"/a.txt", 0, 5, true)
	if got != "locked" {
		t.Fatalf("the client's lock: %q", got)
	}
	held := e.vol.FileLocks(a.ID)
	if len(held) != 1 || held[0].Owner.Protocol != "nfs" || held[0].Start != 0 || held[0].End != 4 || !strings.HasSuffix(held[0].Holder, " over NFSv4") {
		t.Fatalf("held = %+v", held)
	}
	viaWebDAV := vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "webdav"})
	if err := e.vol.WriteFile(viaWebDAV, "media/a.txt", []byte("over it"), 0o644); err == nil {
		t.Fatal("another protocol overwrote what the client locked")
	}
	// An NLM client's lock on the range is refused, as is another
	// process's.
	nlm := vfs.LockOwner{Protocol: "nfs", ID: 42}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: nlm, Kind: vfs.ExclusiveLock, Start: 2, End: 3}, false); err == nil {
		t.Fatal("an NFSv3 client's lock over the NFSv4 client's")
	}
	if got, rel := lockProc(t, mnt+"/a.txt", 3, 1, true); got != "errno 11" && got != "errno 13" {
		rel()
		t.Fatalf("another process's lock over it: %q", got)
	} else {
		rel()
	}
	release()
	waitFor(t, "the client's unlock", func() bool { return len(e.vol.FileLocks(a.ID)) == 0 })

	// Another protocol's lock refuses the client's lock, reads and writes
	// over its range, not past it.
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 10, End: 19, Holder: "alice over SMB"}, false); err != nil {
		t.Fatal(err)
	}
	if got, rel := lockProc(t, mnt+"/a.txt", 12, 2, true); got != "errno 11" && got != "errno 13" {
		rel()
		t.Fatalf("a lock over SMB's: %q", got)
	} else {
		rel()
	}
	if out := shFails(t, fmt.Sprintf("echo 3 > /proc/sys/vm/drop_caches; dd if=%s/a.txt bs=1 skip=12 count=2 status=none iflag=direct", mnt)); !strings.Contains(out, "ermission") {
		t.Errorf("a read under SMB's lock: %s", out)
	}
	if got := sh(t, fmt.Sprintf("dd if=%s/a.txt bs=1 count=5 status=none iflag=direct", mnt)); got != "01234" {
		t.Errorf("a read past SMB's lock: %q", got)
	}
	shFails(t, fmt.Sprintf("printf X | dd of=%s/a.txt bs=1 seek=15 conv=notrunc oflag=direct,sync status=none", mnt))
	if out := shFails(t, "rm "+mnt+"/a.txt"); !strings.Contains(out, "ermission") {
		t.Errorf("deleting the file SMB locks: %s", out)
	}
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	sh(t, fmt.Sprintf("printf X | dd of=%s/a.txt bs=1 seek=15 conv=notrunc oflag=direct,sync status=none", mnt))
}

// waitLockProc runs a process waiting for an exclusive POSIX lock on path
// (F_SETLKW), which says "locked" once it has it and holds it until
// released. The channel gets when it said so.
func waitLockProc(t *testing.T, path string, start, length int) (<-chan time.Time, func()) {
	t.Helper()
	py := fmt.Sprintf(`import fcntl, os, sys
fd = os.open(%q, os.O_RDWR)
fcntl.lockf(fd, fcntl.LOCK_EX, %d, %d)
print("locked", flush=True)
sys.stdin.read()
`, path, length, start)
	c := exec.Command("python3", "-c", py)
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	got := make(chan time.Time, 1)
	go func() {
		if l, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(l) == "locked" {
			got <- time.Now()
		}
	}()
	release := func() {
		in.Close()
		c.Process.Kill()
		io.Copy(io.Discard, out)
		c.Wait()
	}
	t.Cleanup(release)
	return got, release
}

// TestKernelNFSv4LockNotices: a process waiting for a lock another
// protocol holds gets it at once when it goes (CB_NOTIFY_LOCK, ADR-0043).
// Linux's client otherwise asks again after 1, 3 and 7 s: the lock below,
// held 4 s, would come 3 s after its release.
func TestKernelNFSv4LockNotices(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	mnt := mount4(t, e, "4.2")

	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 9, Holder: "alice over SMB"}, false); err != nil {
		t.Fatal(err)
	}
	got, release := waitLockProc(t, mnt+"/a.txt", 0, 5)
	defer release()
	select {
	case <-got:
		t.Fatal("locked under SMB's lock")
	case <-time.After(4 * time.Second):
	}
	freed := time.Now()
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	select {
	case at := <-got:
		if d := at.Sub(freed); d > time.Second {
			t.Errorf("locked %v after SMB's lock went", d.Round(time.Millisecond))
		} else {
			t.Logf("locked %v after SMB's lock went", d.Round(time.Millisecond))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("never locked")
	}
	if n := e.srv.v4.Stats().LockNotices; n == 0 {
		t.Error("no CB_NOTIFY_LOCK sent")
	}
	waitFor(t, "the client's lock", func() bool {
		held := e.vol.FileLocks(a.ID)
		return len(held) == 1 && held[0].Owner.Protocol == "nfs"
	})
}

// TestKernelNFSv4LocksAcrossRestarts: a client's lock outlives a restart of
// the server, binding others meanwhile; the client reclaims it in the
// grace period, which ends once it has; an administrator's release revokes
// it.
func TestKernelNFSv4LocksAcrossRestarts(t *testing.T) {
	keep := &adaptertest.Keeper{}
	port := fixedPort(t)
	e := newEnv(t, time.Minute, func(c *Config) { c.Keeper = keep; c.Port = port; c.Lease = 10 * time.Second })
	if err := e.srv.Restore(ctx, func(string) (*vfs.Volume, error) { return e.vol, nil }); err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	mnt := mount4(t, e, "4.2")

	got, release := lockProc(t, mnt+"/a.txt", 0, 4, true)
	if got != "locked" {
		t.Fatalf("the client's lock: %q", got)
	}
	defer release()
	waitFor(t, "the lock's record", func() bool { return keep.Count("nfs4") == 1 })

	// The server restarts; the lock is held again before any client is back.
	e.restart()
	if err := e.srv.Restore(ctx, func(string) (*vfs.Volume, error) { return e.vol, nil }); err != nil {
		t.Fatal(err)
	}
	if held := e.vol.FileLocks(a.ID); len(held) != 1 || held[0].Owner.Protocol != "nfs" {
		t.Fatalf("after the restart: %+v", held)
	}
	if !e.srv.v4.InGrace() {
		t.Fatal("no grace period")
	}
	// The client finds the server restarted on its next call, reclaims,
	// and so ends the grace period early.
	sh(t, "stat "+mnt+"/a.txt >/dev/null")
	waitFor(t, "the end of the grace period", func() bool { return !e.srv.v4.InGrace() })
	time.Sleep(200 * time.Millisecond) // locks not reclaimed go just after
	if held := e.vol.FileLocks(a.ID); len(held) != 1 || keep.Count("nfs4") != 1 {
		t.Fatalf("after reclaiming: %+v, %d records", held, keep.Count("nfs4"))
	}
	if got, rel := lockProc(t, mnt+"/a.txt", 1, 1, true); got != "errno 11" && got != "errno 13" {
		rel()
		t.Fatalf("another process's lock over the reclaimed one: %q", got)
	} else {
		rel()
	}

	// An administrator releases it: the lock goes, another protocol may
	// take its range, and the client's state for it goes.
	held := e.vol.FileLocks(a.ID)
	if err := keep.Release(ctx, a.ID, held[0].Owner); err != nil {
		t.Fatal(err)
	}
	if held := e.vol.FileLocks(a.ID); len(held) != 0 {
		t.Fatalf("after the release: %+v", held)
	}
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 3}, false); err != nil {
		t.Fatalf("another protocol's lock after the release: %v", err)
	}
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	if st := e.srv.v4.Stats(); st.Locks != 0 {
		t.Errorf("lock states after the release: %d", st.Locks)
	}
	// The client carries on.
	if got := sh(t, "cat "+mnt+"/a.txt"); got != "0123456789" {
		t.Errorf("after the release: %q", got)
	}
	release()
	// Unmount while the server runs: the restart's server closes before
	// the mount's cleanup, and an unmount without a server waits for it.
	run(t, "umount -f -l "+mnt)
}

// TestKernelNFSv4ACLs: Linux's nfs4_getfacl shows the volume's ACLs -- an
// entry without one, its mode as an ACL -- and nfs4_setfacl sets them, in
// the volume's model (ADR-0026), for the user the client's network acts as.
func TestKernelNFSv4ACLs(t *testing.T) {
	if _, err := exec.LookPath("nfs4_getfacl"); err != nil {
		t.Skip("needs nfs4-acl-tools")
	}
	e := newEnv(t, time.Minute)
	sys := vfs.WithActor(ctx, vfs.System)
	e.vol.WriteFile(sys, "media/plain.txt", []byte("x"), 0o640)
	e.vol.Mkdir(sys, "media/d", 0o755)
	e.vol.Chown(sys, "media/d", 100001, 200001)
	if err := e.vol.SetACL(sys, "media/d", &acl.ACL{Entries: []acl.Entry{
		{Kind: acl.User, ID: 100001, Mask: acl.All, Flags: acl.FileInherit | acl.DirInherit},
		{Kind: acl.Group, ID: 200001, Mask: acl.ReadExecute, Flags: acl.FileInherit | acl.DirInherit},
		{Kind: acl.Everyone, Mask: acl.Read},
	}}); err != nil {
		t.Fatal(err)
	}
	g := e.grant(true)
	g.Actor = vfs.Actor{User: 100001, Groups: []int64{200001}}
	e.hosts.set(g)
	mnt := mount4(t, e, "4.2")

	// Without an ACL: the mode, 640.
	got := sh(t, "nfs4_getfacl "+mnt+"/plain.txt")
	for _, want := range []string{"A::OWNER@:rwatTnNcCoy", "A:g:GROUP@:rtncy", "A::EVERYONE@:tcy"} {
		if !strings.Contains(got, want) {
			t.Errorf("plain.txt's ACL lacks %s:\n%s", want, got)
		}
	}
	// With one: its entries, users and groups by id.
	got = sh(t, "nfs4_getfacl "+mnt+"/d")
	for _, want := range []string{"A:fd:100001:", "A:fdg:200001:rxtncy", "A::EVERYONE@:rtncy"} {
		if !strings.Contains(got, want) {
			t.Errorf("d's ACL lacks %s:\n%s", want, got)
		}
	}

	// A file made in d inherits; entries set over NFS are the volume's.
	sh(t, "touch "+mnt+"/d/f")
	sh(t, "nfs4_setfacl -a A::100005:rx "+mnt+"/d/f && nfs4_setfacl -a D:g:200002:w "+mnt+"/d/f")
	perm, err := e.vol.Permissions(sys, "media/d/f")
	if err != nil || perm.ACL == nil {
		t.Fatalf("f's permissions: %+v, %v", perm, err)
	}
	has := func(want acl.Entry) bool {
		for _, x := range perm.ACL.Entries {
			if x.Kind == want.Kind && x.ID == want.ID && x.Deny == want.Deny && x.Mask&want.Mask == want.Mask && x.Flags&^acl.Inherited == want.Flags {
				return true
			}
		}
		return false
	}
	for _, want := range []acl.Entry{
		{Kind: acl.User, ID: 100005, Mask: acl.ReadData | acl.Execute},
		{Kind: acl.Group, ID: 200002, Mask: acl.WriteData, Deny: true},
		{Kind: acl.User, ID: 100001, Mask: acl.Modify}, // inherited; DeleteChild is for folders
	} {
		if !has(want) {
			t.Errorf("f's ACL lacks %+v: %+v", want, perm.ACL.Entries)
		}
	}
	if !strings.Contains(sh(t, "nfs4_getfacl "+mnt+"/d/f"), "D:g:200002:w") {
		t.Error("the deny entry does not show")
	}
	// Someone without WriteACL may not.
	g.Actor = vfs.Actor{User: 100009}
	e.hosts.set(g)
	shFails(t, "nfs4_setfacl -a A::100009:rwx "+mnt+"/d/f")
}
