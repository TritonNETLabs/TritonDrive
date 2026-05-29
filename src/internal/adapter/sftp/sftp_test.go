package sftp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

type env struct {
	t    *testing.T
	srv  *Server
	addr string
	key  ssh.Signer
	dir  *adaptertest.Directory
	fsys *vfs.FS
	vol  *vfs.Volume
	obs  *adaptertest.Recorder
	done chan error
}

// newEnv serves "docs" (read-write for alice, read-only for bob) and "pub"
// (alice only) from one volume.
func newEnv(t *testing.T) *env {
	t.Helper()
	f, _ := vfstest.New(t)
	vol := vfstest.Volume(t, f, "main")
	vol.MkdirAll(ctx, "docs", 0o755)
	vol.MkdirAll(ctx, "public", 0o755)
	vol.WriteFile(ctx, "secret.txt", []byte("outside every share"), 0o600)
	d := adaptertest.New()
	d.AddUser("alice", "pw-a")
	d.AddUser("bob", "pw-b")
	d.Grant("alice", adapter.Grant{Share: "docs", Volume: vol, Root: "/docs", Writable: true})
	d.Grant("alice", adapter.Grant{Share: "pub", Volume: vol, Root: "/public", Writable: true})
	d.Grant("bob", adapter.Grant{Share: "docs", Volume: vol, Root: "/docs"})
	key, err := LoadOrCreateHostKey(filepath.Join(t.TempDir(), "host_key"))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	e := &env{t: t, addr: ln.Addr().String(), key: key, dir: d, fsys: f, vol: vol, obs: &adaptertest.Recorder{}, done: make(chan error, 1)}
	e.srv = &Server{Dir: d, HostKey: key, Observe: e.obs, Logf: func(f string, a ...any) { logs = append(logs, f) }}
	go func() { e.done <- e.srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		e.srv.Shutdown(ctx)
		<-e.done
	})
	return e
}

func (e *env) dial(user, pw string) (*ssh.Client, error) {
	return ssh.Dial("tcp", e.addr, &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.Password(pw)},
		HostKeyCallback: ssh.FixedHostKey(e.key.PublicKey()), Timeout: 5 * time.Second,
	})
}

func (e *env) client(user, pw string) *sftp.Client {
	e.t.Helper()
	conn, err := e.dial(user, pw)
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := sftp.NewClient(conn)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close(); conn.Close() })
	return c
}

func names(fis []fs.FileInfo) []string {
	var out []string
	for _, fi := range fis {
		out = append(out, fi.Name())
	}
	sort.Strings(out)
	return out
}

func TestSignIn(t *testing.T) {
	e := newEnv(t)
	if _, err := e.dial("alice", "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, err := e.dial("mallory", "pw-a"); err == nil {
		t.Fatal("unknown user accepted")
	}
	conn, err := e.dial("alice", "pw-a")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Only session channels, and only the sftp subsystem.
	if _, _, err := conn.OpenChannel("direct-tcpip", nil); err == nil {
		t.Fatal("non-session channel accepted")
	}
	s, _ := conn.NewSession()
	if err := s.RequestSubsystem("shell"); err == nil {
		t.Fatal("unknown subsystem accepted")
	}
	if err := s.Run("ls"); err == nil {
		t.Fatal("exec accepted")
	}
	s.Close()
}

func TestTopDirectoryListsShares(t *testing.T) {
	e := newEnv(t)
	a := e.client("alice", "pw-a")
	fis, err := a.ReadDir("/")
	if err != nil || len(fis) != 2 || names(fis)[0] != "docs" || names(fis)[1] != "pub" {
		t.Fatalf("alice's shares = %v, %v", names(fis), err)
	}
	if wd, err := a.Getwd(); err != nil || wd != "/" {
		t.Fatalf("Getwd = %q, %v", wd, err)
	}
	if fi, err := a.Stat("/"); err != nil || !fi.IsDir() {
		t.Fatalf("Stat / = %v, %v", fi, err)
	}
	b := e.client("bob", "pw-b")
	fis, _ = b.ReadDir("/")
	if len(fis) != 1 || fis[0].Name() != "docs" || fis[0].Mode().Perm()&0o222 != 0 {
		t.Fatalf("bob's shares = %v", fis)
	}
	if fi, err := b.Stat("/docs"); err != nil || fi.Name() != "docs" || fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("Stat of a read-only share = %v, %v", fi, err)
	}
	if _, err := b.Stat("/pub/x"); !os.IsNotExist(err) {
		t.Fatalf("a share not granted: %v", err)
	}
	// The top directory is not writable, and a missing share folder is
	// left out of the list.
	if err := a.Mkdir("/newshare"); !os.IsPermission(err) {
		t.Fatalf("mkdir at the top: %v", err)
	}
	if _, err := a.Create("/file"); !os.IsPermission(err) {
		t.Fatalf("create at the top: %v", err)
	}
	if _, err := a.Open("/"); err == nil {
		t.Fatal("opened the top directory as a file")
	}
	e.vol.RemoveAll(ctx, "/public")
	if fis, _ := a.ReadDir("/"); len(fis) != 1 {
		t.Fatalf("listed a share whose folder is gone: %v", names(fis))
	}
	e.dir.GrantsErr = adaptertest.ErrInjected
	if _, err := a.ReadDir("/"); err == nil {
		t.Fatal("listing with failing grants")
	}
	if _, err := a.Stat("/docs"); err == nil {
		t.Fatal("stat with failing grants")
	}
}

func TestFileOperations(t *testing.T) {
	e := newEnv(t)
	c := e.client("alice", "pw-a")
	content := bytes.Repeat([]byte("0123456789"), 1000)
	w, err := c.Create("/docs/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReadFrom(bytes.NewReader(content)); err != nil { // concurrent, out-of-order writes
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.vol.ReadFile(ctx, "/docs/a.bin"); !bytes.Equal(got, content) {
		t.Fatal("uploaded content differs")
	}
	r, _ := c.Open("/docs/a.bin")
	var buf bytes.Buffer
	if _, err := r.WriteTo(&buf); err != nil || !bytes.Equal(buf.Bytes(), content) {
		t.Fatalf("download: %v", err)
	}
	r.Seek(4995, io.SeekStart)
	part := make([]byte, 10)
	if _, err := io.ReadFull(r, part); err != nil || string(part) != "5678901234" {
		t.Fatalf("seek+read = %q, %v", part, err)
	}
	r.Close()

	// Read-write handle; append mode.
	rw, err := c.OpenFile("/docs/rw.txt", os.O_RDWR|os.O_CREATE)
	if err != nil {
		t.Fatal(err)
	}
	rw.Write([]byte("hello world"))
	rw.Seek(0, io.SeekStart)
	got := make([]byte, 5)
	if _, err := io.ReadFull(rw, got); err != nil || string(got) != "hello" {
		t.Fatalf("read back on a read-write handle: %q, %v", got, err)
	}
	rw.Close()
	ap, err := c.OpenFile("/docs/rw.txt", os.O_WRONLY|os.O_APPEND)
	if err != nil {
		t.Fatal(err)
	}
	ap.Write([]byte("!"))
	ap.Close()
	if got, _ := e.vol.ReadFile(ctx, "/docs/rw.txt"); string(got) != "hello world!" {
		t.Fatalf("after append: %q", got)
	}
	if _, err := c.OpenFile("/docs/rw.txt", os.O_WRONLY|os.O_CREATE|os.O_EXCL); err == nil {
		t.Fatal("O_EXCL on an existing file")
	}

	// Directories, renames, removal.
	if err := c.MkdirAll("/docs/x/y"); err != nil {
		t.Fatal(err)
	}
	if err := c.Rename("/docs/rw.txt", "/docs/x/y/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if err := c.Rename("/docs/a.bin", "/docs/x/y/moved.txt"); err == nil {
		t.Fatal("plain rename replaced an existing file")
	}
	if err := c.PosixRename("/docs/a.bin", "/docs/x/y/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if fi, _ := c.Stat("/docs/x/y/moved.txt"); fi.Size() != int64(len(content)) {
		t.Fatal("posix-rename did not replace")
	}
	if err := c.Rename("/docs/x", "/pub/x"); err == nil {
		t.Fatal("renamed across shares")
	}
	if err := c.Rename("/docs/missing", "/docs/z"); !os.IsNotExist(err) {
		t.Fatalf("rename missing: %v", err)
	}
	fis, err := c.ReadDir("/docs/x/y")
	if err != nil || len(fis) != 1 || fis[0].Name() != "moved.txt" {
		t.Fatalf("ReadDir = %v, %v", names(fis), err)
	}
	if _, err := c.ReadDir("/docs/missing"); !os.IsNotExist(err) {
		t.Fatalf("ReadDir missing: %v", err)
	}
	if err := c.RemoveDirectory("/docs/x/y/moved.txt"); err == nil {
		t.Fatal("rmdir on a file")
	}
	if err := c.Remove("/docs/x/y/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove("/docs/x/y/missing"); !os.IsNotExist(err) {
		t.Fatalf("remove missing: %v", err)
	}
	if err := c.RemoveDirectory("/docs/x"); err == nil {
		t.Fatal("rmdir of a non-empty folder")
	}
	if err := c.RemoveDirectory("/docs/x/y"); err != nil {
		t.Fatal(err)
	}

	// Attributes.
	c.Create("/docs/t.txt")
	f, _ := c.OpenFile("/docs/t.txt", os.O_WRONLY)
	f.Write([]byte("0123456789"))
	f.Close()
	if err := c.Truncate("/docs/t.txt", 4); err != nil {
		t.Fatal(err)
	}
	if err := c.Chmod("/docs/t.txt", 0o600); err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2020, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := c.Chtimes("/docs/t.txt", mt, mt); err != nil {
		t.Fatal(err)
	}
	fi, err := c.Stat("/docs/t.txt")
	if err != nil || fi.Size() != 4 || fi.Mode().Perm() != 0o600 || !fi.ModTime().Equal(mt) {
		t.Fatalf("after setstat: %v %v %v %v", fi.Size(), fi.Mode(), fi.ModTime(), err)
	}
	if err := c.Chmod("/docs/missing", 0o600); !os.IsNotExist(err) {
		t.Fatalf("chmod missing: %v", err)
	}
	if err := c.Truncate("/docs/missing", 1); !os.IsNotExist(err) {
		t.Fatalf("truncate missing: %v", err)
	}
	if err := c.Chtimes("/docs/missing", mt, mt); !os.IsNotExist(err) {
		t.Fatalf("chtimes missing: %v", err)
	}
	if err := c.Mkdir("/docs/x"); err == nil {
		t.Fatal("mkdir of an existing folder")
	}

	// Unsupported: links.
	if err := c.Symlink("/docs/t.txt", "/docs/l"); err == nil {
		t.Fatal("symlink supported")
	}
	if err := c.Link("/docs/t.txt", "/docs/l"); err == nil {
		t.Fatal("hard link supported")
	}
	if _, err := c.ReadLink("/docs/t.txt"); err == nil {
		t.Fatal("readlink supported")
	}
}

func TestReadOnlyShareAndConfinement(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "/docs/a.txt", []byte("hello"), 0o644)
	b := e.client("bob", "pw-b")
	f, err := b.Open("/docs/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if string(got) != "hello" {
		t.Fatalf("read %q", got)
	}
	denied := map[string]error{}
	_, denied["create"] = b.Create("/docs/b.txt")
	_, denied["open rw"] = b.OpenFile("/docs/a.txt", os.O_RDWR)
	denied["mkdir"] = b.Mkdir("/docs/d")
	denied["remove"] = b.Remove("/docs/a.txt")
	denied["rename"] = b.Rename("/docs/a.txt", "/docs/c.txt")
	denied["chmod"] = b.Chmod("/docs/a.txt", 0o600)
	for name, err := range denied {
		if !os.IsPermission(err) {
			t.Errorf("read-only %s: %v", name, err)
		}
	}
	a := e.client("alice", "pw-a")
	// The share root itself cannot be removed or renamed.
	if err := a.RemoveDirectory("/docs"); !os.IsPermission(err) {
		t.Fatalf("rmdir of a share root: %v", err)
	}
	if err := a.Rename("/docs", "/docs/x"); !os.IsPermission(err) {
		t.Fatalf("rename of a share root: %v", err)
	}
	if err := a.Rename("/docs/a.txt", "/"); !os.IsPermission(err) {
		t.Fatalf("rename onto the top: %v", err)
	}
	// ".." never leaves the share.
	if _, err := a.Stat("/docs/../../secret.txt"); !os.IsNotExist(err) {
		t.Fatalf("climbed out of the share: %v", err)
	}
	if _, err := a.Open("/docs/../docs/../../secret.txt"); !os.IsNotExist(err) {
		t.Fatalf("opened outside the share: %v", err)
	}
	// Revoking access applies to an open session.
	e.dir.Revoke("bob")
	if _, err := b.Stat("/docs/a.txt"); !os.IsNotExist(err) {
		t.Fatalf("after revoke: %v", err)
	}
	e.dir.GrantsErr = adaptertest.ErrInjected
	for name, call := range map[string]func() error{
		"open":   func() error { _, err := a.Open("/docs/a.txt"); return err },
		"create": func() error { _, err := a.Create("/docs/n"); return err },
		"remove": func() error { return a.Remove("/docs/a.txt") },
		"rename": func() error { return a.Rename("/docs/a.txt", "/docs/b") },
		"posix":  func() error { return a.PosixRename("/docs/a.txt", "/docs/b") },
	} {
		if err := call(); err == nil {
			t.Errorf("%s with failing grants succeeded", name)
		}
	}
}

func TestQuotaErrorReachesClient(t *testing.T) {
	e := newEnv(t)
	c := e.client("alice", "pw-a")
	if err := e.fsys.SetQuota(ctx, "main", 100); err != nil {
		t.Fatal(err)
	}
	f, err := c.Create("/docs/big")
	if err != nil {
		t.Fatal(err)
	}
	f.Write(bytes.Repeat([]byte("x"), 200))
	if err := f.Close(); err == nil {
		t.Fatal("upload over quota succeeded")
	}
	if fi, err := c.Stat("/docs/big"); err != nil || fi.Size() != 0 {
		t.Fatalf("refused upload left %v bytes (%v)", fi.Size(), err)
	}
}

func TestServerLifecycle(t *testing.T) {
	if err := (&Server{}).Serve(ctx, nil); err == nil {
		t.Fatal("served without a directory and key")
	}
	e := newEnv(t)
	conn, err := e.dial("alice", "pw-a")
	if err != nil {
		t.Fatal(err)
	}
	// Shutdown waits for open connections until its context ends, then
	// closes them.
	sctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := e.srv.Shutdown(sctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with a connection open: %v", err)
	}
	if err := <-e.done; !errors.Is(err, ErrClosed) {
		t.Fatalf("Serve returned %v", err)
	}
	e.done <- ErrClosed // for the cleanup
	if _, _, err := conn.OpenChannel("session", nil); err == nil {
		t.Fatal("connection survived shutdown")
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	if err := e.srv.Serve(ctx, ln); !errors.Is(err, ErrClosed) {
		t.Fatalf("Serve after Shutdown: %v", err)
	}
	// Cancelling Serve's context shuts it down.
	s2 := &Server{Dir: e.dir, HostKey: e.key, HandshakeTimeout: time.Second}
	ln2, _ := net.Listen("tcp", "127.0.0.1:0")
	cctx, ccancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s2.Serve(cctx, ln2) }()
	// A client that never handshakes is dropped after the timeout.
	raw, _ := net.Dial("tcp", ln2.Addr().String())
	raw.SetReadDeadline(time.Now().Add(5 * time.Second))
	io.Copy(io.Discard, raw)
	raw.Close()
	ccancel()
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("Serve after cancel: %v", err)
	}
	// A listener that fails for another reason ends Serve with that error.
	s3 := &Server{Dir: e.dir, HostKey: e.key}
	ln3, _ := net.Listen("tcp", "127.0.0.1:0")
	ln3.Close()
	if err := s3.Serve(ctx, ln3); err == nil || errors.Is(err, ErrClosed) {
		t.Fatalf("Serve on a closed listener: %v", err)
	}
}

func TestHostKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	k1, err := LoadOrCreateHostKey(path)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := LoadOrCreateHostKey(path)
	if err != nil || !bytes.Equal(k1.PublicKey().Marshal(), k2.PublicKey().Marshal()) {
		t.Fatal("host key not persisted")
	}
	os.WriteFile(path, []byte("garbage"), 0o600)
	if _, err := LoadOrCreateHostKey(path); err == nil {
		t.Fatal("garbage key accepted")
	}
	if _, err := LoadOrCreateHostKey(filepath.Join(t.TempDir(), "missing", "key")); err == nil {
		t.Fatal("wrote a key into a missing directory")
	}
	if _, err := LoadOrCreateHostKey(t.TempDir()); err == nil {
		t.Fatal("read a directory as a key")
	}
}

func TestSubsystemName(t *testing.T) {
	for payload, want := range map[string]string{
		"":                      "",
		"\x00\x00":              "",
		"\x00\x00\x00\x04sftp":  "sftp",
		"\x00\x00\x00\x09sftp":  "",
		"\x00\x00\x00\x02shell": "sh",
	} {
		if got := subsystem([]byte(payload)); got != want {
			t.Errorf("subsystem(%q) = %q, want %q", payload, got, want)
		}
	}
}

func TestListerAt(t *testing.T) {
	l := listerat{topInfo(), topInfo(), topInfo()}
	dst := make([]fs.FileInfo, 2)
	if n, err := l.ListAt(dst, 0); n != 2 || err != nil {
		t.Fatalf("page 1 = %d, %v", n, err)
	}
	if n, err := l.ListAt(dst, 2); n != 1 || err != io.EOF {
		t.Fatalf("page 2 = %d, %v", n, err)
	}
	if n, err := l.ListAt(dst, 3); n != 0 || err != io.EOF {
		t.Fatalf("past the end = %d, %v", n, err)
	}
	if status(nil) != nil {
		t.Fatal("status(nil)")
	}
}

func TestShareMetrics(t *testing.T) {
	e := newEnv(t)
	content := bytes.Repeat([]byte("0123456789"), 1000)
	c := e.client("alice", "pw-a")
	f, err := c.Create("/docs/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	f.Write(content)
	f.Close()
	r, err := c.Open("/docs/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(r); !bytes.Equal(got, content) {
		t.Fatal("read back differs")
	}
	r.Close()
	c.Mkdir("/docs/sub")
	c.Rename("/docs/a.bin", "/docs/sub/a.bin")
	c.ReadDir("/docs/sub")
	c.Stat("/docs/missing")
	c.ReadDir("/") // the top folder belongs to no share
	b := e.client("bob", "pw-b")
	if err := b.Remove("/docs/sub/a.bin"); err == nil {
		t.Fatal("bob removed a file from a read-only share")
	}

	got := e.obs.Requests()
	for _, want := range []string{
		"docs sftp write ok", "docs sftp read ok", "docs sftp mkdir ok", "docs sftp rename ok",
		"docs sftp list ok", "docs sftp stat not_found", "docs sftp remove denied",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	for _, r := range got {
		if !strings.HasPrefix(r, "docs sftp ") {
			t.Errorf("reported %q", r)
		}
	}
	if in, out := e.obs.Bytes("docs sftp in"), e.obs.Bytes("docs sftp out"); in != int64(len(content)) || out != int64(len(content)) {
		t.Fatalf("bytes in %d, out %d", in, out)
	}
}
