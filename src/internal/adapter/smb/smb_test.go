//go:build linux

package smb

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/md4" //nolint:staticcheck // the NT hash is MD4

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

// These tests run Samba over a real FUSE mount: they need root, /dev/fuse,
// smbd, smbclient and rpcclient, which the "shares" test service has
// (build/docker/compose.test.yaml).
func needSamba(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("needs /dev/fuse")
	}
	for _, p := range []string{"smbd", "smbclient", "smbstatus", "rpcclient"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip("needs " + p)
		}
	}
}

func ntHash(pw string) []byte {
	units := utf16.Encode([]rune(pw))
	b := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(b[2*i:], u)
	}
	h := md4.New()
	h.Write(b)
	return h.Sum(nil)
}

// dir is an adapter.SMBDirectory over fixed users and grants.
type dir struct {
	mu       sync.Mutex
	users    map[string]adapter.SMBUser
	grants   map[string][]adapter.Grant
	shares   map[string]map[string]bool
	groups   []adapter.SMBGroup
	uncached map[string]bool
	added    map[string]adapter.Grant // shares beside media, by name
	vol      *vfs.Volume
	changeCh chan struct{}
}

func (d *dir) Authenticate(context.Context, string, string) error { return adapter.ErrDenied }

func (d *dir) SMBGroups(ctx context.Context) ([]adapter.SMBGroup, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.groups, nil
}

func (d *dir) Grants(ctx context.Context, user string) ([]adapter.Grant, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.grants[user], nil
}

func (d *dir) SMBUsers(ctx context.Context) ([]adapter.SMBUser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []adapter.SMBUser
	for _, u := range d.users {
		out = append(out, u)
	}
	return out, nil
}

func (d *dir) SMBUser(ctx context.Context, uid int64) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, u := range d.users {
		if u.UID == uid {
			return u.Name, nil
		}
	}
	return "", adapter.ErrDenied
}

func (d *dir) ShareGrant(ctx context.Context, share string) (adapter.Grant, error) {
	if share == "media" {
		return adapter.Grant{ID: 1, Share: "media", Volume: d.vol, Root: "/media"}, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if g, ok := d.added[share]; ok {
		g.Writable = false
		return g, nil
	}
	return adapter.Grant{}, adapter.ErrDenied
}

func (d *dir) ShareUsers(ctx context.Context) (map[string]map[string]bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.shares, nil
}

func (d *dir) UncachedShares(ctx context.Context) (map[string]bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.uncached, nil
}

func (d *dir) Changed() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changeCh
}

// change applies fn and tells the server.
func (d *dir) change(fn func()) {
	d.mu.Lock()
	fn()
	close(d.changeCh)
	d.changeCh = make(chan struct{})
	d.mu.Unlock()
}

type env struct {
	t    *testing.T
	fs   *vfs.FS
	vol  *vfs.Volume
	dir  *dir
	srv  *Server
	port int
	pw   map[string]string
	obs  adapter.Observer // given to the server, if set
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func newEnv(t *testing.T, tweak ...func(*env)) *env {
	needSamba(t)
	f, _ := vfstest.New(t)
	vol := vfstest.Volume(t, f, "v")
	vol.MkdirAll(ctx, "media", 0o755)
	vol.WriteFile(ctx, "media/hello.txt", []byte("hello"), 0o644)
	e := &env{t: t, fs: f, vol: vol, port: freePort(t), pw: map[string]string{"alice": "alice-password-1", "bob": "bob-password-1"}}
	media := adapter.Grant{ID: 1, Share: "media", Volume: vol, Root: "/media", Writable: true}
	ro := media
	ro.Writable = false
	e.dir = &dir{
		vol: vol,
		users: map[string]adapter.SMBUser{
			"alice": {Name: "alice", UID: 100001, NT: ntHash(e.pw["alice"])},
			"bob":   {Name: "bob", UID: 100002, NT: ntHash(e.pw["bob"])},
		},
		grants:   map[string][]adapter.Grant{"alice": {media}, "bob": {ro}},
		shares:   map[string]map[string]bool{"media": {"alice": true, "bob": false}},
		changeCh: make(chan struct{}),
	}
	for _, fn := range tweak {
		fn(e)
	}
	// Samba's users must reach the mount: t.TempDir's parent is closed to
	// them.
	run, err := os.MkdirTemp("", "smb-test-run")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	srv, err := Start(ctx, Config{Directory: e.dir, RunDir: run, Port: e.port, Logger: testLogger(t), Changes: f.Watch, Observe: e.obs})
	if err != nil {
		t.Fatal(err)
	}
	e.srv = srv
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})
	e.waitListening()
	return e
}

func (e *env) waitListening() {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", e.port)); err == nil {
			c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.t.Fatal("smbd did not start listening")
}

// smbclient runs smbclient commands on a share as a user, with SMB3 and
// encryption, and returns the output.
func (e *env) smbclient(user, pw, share, cmds string, extra ...string) (string, error) {
	args := append([]string{fmt.Sprintf("//127.0.0.1/%s", share), "-p", fmt.Sprint(e.port), "-U", user + "%" + pw,
		"-m", "SMB3", "--client-protection=encrypt", "--timeout=60", "-c", cmds}, extra...)
	out, err := exec.Command("smbclient", args...).CombinedOutput()
	return string(out), err
}

func (e *env) must(user, cmds string) string {
	e.t.Helper()
	out, err := e.smbclient(user, e.pw[user], "media", cmds)
	if err != nil {
		e.t.Fatalf("%s: %s: %v\n%s", user, cmds, err, out)
	}
	return out
}

func TestSMBReadWrite(t *testing.T) {
	e := newEnv(t)
	local := filepath.Join(t.TempDir(), "up.bin")
	// About 200 KB: many writes through Samba, and quick to store even with
	// the tests' tiny blocks under the race detector.
	data := strings.Repeat("TritonDrive over SMB\n", 10000)
	os.WriteFile(local, []byte(data), 0o644)
	e.must("alice", fmt.Sprintf("put %s up.bin; mkdir d; rename up.bin d\\moved.bin", local))
	if got, err := e.vol.ReadFile(ctx, "media/d/moved.bin"); err != nil || string(got) != data {
		t.Fatalf("stored %d bytes, %v", len(got), err)
	}
	back := filepath.Join(t.TempDir(), "down.bin")
	e.must("bob", fmt.Sprintf("get d\\moved.bin %s", back))
	if got, _ := os.ReadFile(back); string(got) != data {
		t.Fatalf("bob read back %d bytes", len(got))
	}
	if out := e.must("alice", "ls"); !strings.Contains(out, "hello.txt") || !strings.Contains(out, "d ") {
		t.Fatalf("ls = %s", out)
	}
	// bob may only read.
	if out, err := e.smbclient("bob", e.pw["bob"], "media", fmt.Sprintf("put %s nope.bin", local)); err == nil && !strings.Contains(out, "NT_STATUS_ACCESS_DENIED") {
		t.Fatalf("bob wrote: %s", out)
	}
	if _, err := e.vol.Stat(ctx, "media/nope.bin"); err == nil {
		t.Fatal("bob's file exists")
	}
	e.must("alice", "del d\\moved.bin; rmdir d")
}

// TestSMBPreviousVersions: the share's volume snapshots are Windows'
// Previous Versions, through shadow_copy2 (ADR-0021): listed for a file,
// readable by @GMT path, and read-only.
func TestSMBPreviousVersions(t *testing.T) {
	e := newEnv(t)
	s, err := e.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "media/hello.txt", []byte("changed"), 0o644)
	token := s.Created.UTC().Format("@GMT-2006.01.02-15.04.05")
	if out := e.must("bob", "allinfo hello.txt"); !strings.Contains(out, token) {
		t.Fatalf("the file's previous versions do not include %s:\n%s", token, out)
	}
	back := filepath.Join(t.TempDir(), "old.txt")
	e.must("bob", fmt.Sprintf("get %s\\hello.txt %s", token, back))
	if got, _ := os.ReadFile(back); string(got) != "hello" {
		t.Fatalf("previous version reads %q", got)
	}
	e.must("bob", fmt.Sprintf("get hello.txt %s", back))
	if got, _ := os.ReadFile(back); string(got) != "changed" {
		t.Fatalf("current version reads %q", got)
	}
	local := filepath.Join(t.TempDir(), "x.txt")
	os.WriteFile(local, []byte("x"), 0o644)
	if out, err := e.smbclient("alice", e.pw["alice"], "media", fmt.Sprintf("put %s %s\\x.txt", local, token)); err == nil && !strings.Contains(out, "NT_STATUS_") {
		t.Fatalf("wrote into a previous version: %s", out)
	}
	if out := e.must("alice", "ls"); strings.Contains(out, adapter.SnapshotDir) {
		t.Fatalf("the snapshots directory is listed:\n%s", out)
	}
}

func TestSMBRefusals(t *testing.T) {
	e := newEnv(t)
	if out, err := e.smbclient("alice", "wrong-password", "media", "ls"); err == nil || !strings.Contains(out, "LOGON_FAILURE") {
		t.Fatalf("wrong password: %v\n%s", err, out)
	}
	if out, err := e.smbclient("root", "anything", "media", "ls"); err == nil {
		t.Fatalf("root signed in: %s", out)
	}
	// SMB2, which cannot encrypt, is refused.
	if out, err := e.smbclient("alice", e.pw["alice"], "media", "ls", "-m", "SMB2"); err == nil {
		t.Fatalf("SMB2 connected: %s", out)
	}
	// A client that does not ask for encryption gets it anyway: the server
	// demands it. Samba says so for the session while the client works.
	args := []string{"//127.0.0.1/media", "-p", fmt.Sprint(e.port), "-U", "alice%" + e.pw["alice"], "-m", "SMB3", "--client-protection=off",
		"-c", strings.Repeat("ls; ", 400)}
	client := exec.Command("smbclient", args...)
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	encrypted := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !encrypted; time.Sleep(20 * time.Millisecond) {
		out, _ := exec.Command("smbstatus", "-j", "-s", e.srv.paths.conf()).Output()
		encrypted = strings.Contains(string(out), `"username": "td-alice"`) && strings.Contains(string(out), `"degree": "full"`)
	}
	client.Wait()
	if !encrypted {
		t.Fatal("no session showed as fully encrypted")
	}
	// Taking the share away takes it away at once, even before Samba
	// reloads.
	e.dir.mu.Lock()
	e.dir.grants["alice"] = nil
	e.dir.mu.Unlock()
	if out, err := e.smbclient("alice", e.pw["alice"], "media", "get hello.txt /dev/null"); err == nil && !strings.Contains(out, "NT_STATUS") {
		t.Fatalf("read after revoking: %s", out)
	}
}

func TestSMBPasswordChange(t *testing.T) {
	e := newEnv(t)
	e.must("alice", "ls")
	// alice is connected while her password changes: her session ends.
	args := []string{"//127.0.0.1/media", "-p", fmt.Sprint(e.port), "-U", "alice%" + e.pw["alice"], "-m", "SMB3", "-c", strings.Repeat("ls; ", 5000)}
	client := exec.Command("smbclient", args...)
	var clientOut strings.Builder
	client.Stdout, client.Stderr = &clientOut, &clientOut
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if out, _ := exec.Command("smbstatus", "-j", "-p", "-s", e.srv.paths.conf()).Output(); strings.Contains(string(out), "td-alice") {
			break
		}
	}
	newPW := "alice-password-2"
	e.dir.change(func() {
		u := e.dir.users["alice"]
		u.NT = ntHash(newPW)
		e.dir.users["alice"] = u
	})
	done := make(chan error, 1)
	go func() { done <- client.Wait() }()
	select {
	case err := <-done:
		if !strings.Contains(clientOut.String(), "NT_STATUS_") {
			t.Fatalf("the session went on after the password change: %v\n%s", err, clientOut.String()[max(0, clientOut.Len()-500):])
		}
	case <-time.After(20 * time.Second):
		client.Process.Kill()
		t.Fatal("the session outlived the password change")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, oldErr := e.smbclient("alice", e.pw["alice"], "media", "ls")
		_, newErr := e.smbclient("alice", newPW, "media", "ls")
		if oldErr != nil && newErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a password change: old %v, new %v", oldErr, newErr)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// A user who loses their password loses their live session too, and is
	// refused afterwards.
	bob, bobOut := e.live("bob", e.pw["bob"])
	e.dir.change(func() { delete(e.dir.users, "bob") })
	e.ends(bob, bobOut)
	deadline = time.Now().Add(10 * time.Second)
	for {
		if _, err := e.smbclient("bob", e.pw["bob"], "media", "ls"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bob still signs in without an SMB password")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Samba decides whether a connection to a share is read-only when it is
// opened, and keeps that through a reload: someone given write access
// while connected is refused until they reconnect. So their session ends,
// and they write once back; others' sessions go on.
func TestSMBWriteGivenWhileConnected(t *testing.T) {
	e := newEnv(t)
	local := filepath.Join(t.TempDir(), "up.bin")
	os.WriteFile(local, []byte("bob may write\n"), 0o644)
	alice, aliceOut := e.live("alice", e.pw["alice"])
	aliceDone := make(chan error, 1)
	go func() { aliceDone <- alice.Wait() }()
	bob, bobOut := e.live("bob", e.pw["bob"])
	e.dir.change(func() {
		e.dir.shares = map[string]map[string]bool{"media": {"alice": true, "bob": true}}
		g := e.dir.grants["bob"][0]
		g.Writable = true
		e.dir.grants["bob"] = []adapter.Grant{g}
	})
	e.ends(bob, bobOut)
	e.must("bob", fmt.Sprintf("put %s up.bin", local))
	if got, err := e.vol.ReadFile(ctx, "media/up.bin"); err != nil || string(got) != "bob may write\n" {
		t.Fatalf("bob stored %q, %v", got, err)
	}
	// alice could write already: her session was left alone.
	select {
	case err := <-aliceDone:
		if out := aliceOut.String(); err != nil || strings.Contains(out, "NT_STATUS_") {
			t.Fatalf("alice's session ended: %v\n%s", err, out[max(0, len(out)-500):])
		}
	case <-time.After(time.Second):
	}
}

// TestSMBShareMadeWhileConnected: a share made while a client is connected
// opens on the connection it has, which stays.
func TestSMBShareMadeWhileConnected(t *testing.T) {
	e := newEnv(t)
	e.vol.MkdirAll(ctx, "later", 0o755)
	e.vol.WriteFile(ctx, "later/new.txt", []byte("made later"), 0o644)
	cmd := exec.Command("smbclient", "//127.0.0.1/media", "-p", fmt.Sprint(e.port), "-U", "alice%"+e.pw["alice"], "-m", "SMB3", "--client-protection=encrypt")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var out strings.Builder
	cmd.Stdout = writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return out.Write(p)
	})
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		cmd.Process.Kill()
		cmd.Wait()
	})
	// asks sends a command until the client's output has what it should.
	asks := func(what, command, want string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			fmt.Fprintln(in, command)
			mu.Lock()
			got := out.String()
			mu.Unlock()
			if strings.Contains(got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: not after 20 s:\n%s", what, got[max(0, len(got)-1000):])
			}
		}
	}
	asks("connected to media", "ls", "hello.txt")
	e.dir.change(func() {
		later := adapter.Grant{ID: 2, Share: "later", Volume: e.vol, Root: "/later", Writable: true}
		e.dir.added = map[string]adapter.Grant{"later": later}
		e.dir.grants["alice"] = append([]adapter.Grant{later}, e.dir.grants["alice"]...)
		e.dir.shares = map[string]map[string]bool{"media": {"alice": true, "bob": false}, "later": {"alice": true}}
	})
	asks("the new share opened", "tcon later", "tcon to later successful")
	asks("the new share listed", "ls", "new.txt")
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// live starts a client session that runs for a while, and returns once
// Samba lists it.
func (e *env) live(user, pw string) (*exec.Cmd, *strings.Builder) {
	e.t.Helper()
	args := []string{"//127.0.0.1/media", "-p", fmt.Sprint(e.port), "-U", user + "%" + pw, "-m", "SMB3", "-c", strings.Repeat("ls; ", 5000)}
	cmd := exec.Command("smbclient", args...)
	out := &strings.Builder{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cmd.Process.Kill() })
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if st, _ := exec.Command("smbstatus", "-j", "-p", "-s", e.srv.paths.conf()).Output(); strings.Contains(string(st), UnixName(user)) {
			return cmd, out
		}
	}
	e.t.Fatalf("%s's session never showed", user)
	return nil, nil
}

// ends waits for a live session to be ended by the server.
func (e *env) ends(cmd *exec.Cmd, out *strings.Builder) {
	e.t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if !strings.Contains(out.String(), "NT_STATUS_") {
			e.t.Fatalf("the session finished on its own: %v\n%s", err, out.String()[max(0, out.Len()-500):])
		}
	case <-time.After(20 * time.Second):
		e.t.Fatal("the session was not ended")
	}
}

// testLogger sends the server's messages, Samba's among them, to the
// test's log: shown when a test fails or with -v.
func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(tWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type tWriter struct{ t *testing.T }

func (w tWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}
