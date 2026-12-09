package nfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

// hosts is an adapter.HostDirectory: loopback clients get the grants.
type hosts struct {
	mu     sync.Mutex
	grants []adapter.Grant
}

func (h *hosts) HostGrants(ctx context.Context, addr netip.Addr) ([]adapter.Grant, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !addr.IsLoopback() {
		return nil, nil
	}
	return append([]adapter.Grant(nil), h.grants...), nil
}

func (h *hosts) set(g ...adapter.Grant) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.grants = g
}

type env struct {
	t     *testing.T
	fs    *vfs.FS
	store *vfstest.MemStore
	vol   *vfs.Volume
	hosts *hosts
	obs   *adaptertest.Recorder
	idle  time.Duration
	srv   *Server
	addr  string
	tweak []func(*Config)
}

func newEnv(t *testing.T, idle time.Duration, tweak ...func(*Config)) *env {
	return newEnvOn(t, idle, nil, tweak...)
}

// newEnvOn is newEnv, with the filesystem's options changed by opts, if it
// is not nil.
func newEnvOn(t *testing.T, idle time.Duration, opts func(*vfs.Options), tweak ...func(*Config)) *env {
	var fsTweak []func(*vfs.Options)
	if opts != nil {
		fsTweak = append(fsTweak, opts)
	}
	f, store := vfstest.New(t, fsTweak...)
	vol := vfstest.Volume(t, f, "v")
	vol.MkdirAll(ctx, "media/sub", 0o755)
	vol.WriteFile(ctx, "outside.txt", []byte("not shared"), 0o644)
	e := &env{t: t, fs: f, store: store, vol: vol, hosts: &hosts{}, obs: &adaptertest.Recorder{}, idle: idle, tweak: tweak}
	e.hosts.set(e.grant(true))
	e.start()
	return e
}

func (e *env) grant(writable bool) adapter.Grant {
	return adapter.Grant{ID: 7, Share: "media", Volume: e.vol, Root: "/media", Writable: writable}
}

func (e *env) start() {
	// Changes are guarded, as tritond does by default: NFSv4 clients get
	// read delegations (ADR-0043).
	cfg := Config{Directory: e.hosts, Observe: e.obs, IdleClose: e.idle, Guard: e.fs.Guard}
	for _, fn := range e.tweak {
		fn(&cfg)
	}
	e.srv = New(cfg)
	// A port of the test's own choosing is where it listens; the default
	// is only what the port mapper tells.
	addr := "127.0.0.1:0"
	if cfg.Port != 0 && cfg.Port != 2049 {
		addr = fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		e.t.Fatal(err)
	}
	e.addr = l.Addr().String()
	go e.srv.Serve(l)
	srv := e.srv
	e.t.Cleanup(func() { srv.Close() })
}

// restart stops the server and starts another on a new port.
func (e *env) restart() {
	e.t.Helper()
	if err := e.srv.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.start()
}

var auth = rpc.NewAuthUnix("client", 1000, 1000).Auth()

func (e *env) mount(share string) (*nfsc.Target, error) {
	e.t.Helper()
	// The client binds a random local port of its own choosing, which is
	// sometimes taken: try again.
	var c *rpc.Client
	var err error
	for range 10 {
		if c, err = rpc.DialTCP("tcp", e.addr, false); err == nil || !errors.Is(err, syscall.EADDRINUSE) {
			break
		}
	}
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return (&nfsc.Mount{Client: c}).Mount(share, auth)
}

func (e *env) target() *nfsc.Target {
	e.t.Helper()
	tgt, err := e.mount("/media")
	if err != nil {
		e.t.Fatal(err)
	}
	return tgt
}

func header(proc uint32) rpc.Header {
	return rpc.Header{Rpcvers: 2, Prog: nfsc.Nfs3Prog, Vers: nfsc.Nfs3Vers, Proc: proc, Cred: auth, Verf: rpc.AuthNull}
}

// NFS procedures and statuses the tests send and expect.
const (
	procGetattr = 1
	procRead    = 6
	procWrite   = 7
	procCreate  = 8
	procCommit  = 21

	stOK       = 0
	stAcces    = 13
	stExist    = 17
	stNoSpc    = 28
	stROFS     = 30
	stNotEmpty = 66
	stStale    = 70
	stBadHndl  = 10001
)

// call sends one procedure and returns the reply's status and the rest.
func call(t *testing.T, tgt *nfsc.Target, args any) (uint32, io.ReadSeeker) {
	t.Helper()
	res, err := tgt.Call(args)
	if err != nil {
		t.Fatal(err)
	}
	st, err := xdr.ReadUint32(res)
	if err != nil {
		t.Fatal(err)
	}
	return st, res
}

func getattr(t *testing.T, tgt *nfsc.Target, fh []byte) (uint32, *nfsc.Fattr) {
	t.Helper()
	st, res := call(t, tgt, &struct {
		rpc.Header
		FH []byte
	}{header(procGetattr), fh})
	if st != stOK {
		return st, nil
	}
	var a nfsc.Fattr
	if err := xdr.Read(res, &a); err != nil {
		t.Fatal(err)
	}
	return st, &a
}

type writeReply struct {
	Wcc   nfsc.WccData
	Count uint32
	How   uint32
	Verf  uint64
}

// write sends one WRITE: how is 0 (unstable) or 2 (file sync).
func write(t *testing.T, tgt *nfsc.Target, fh []byte, off uint64, data []byte, how uint32) (uint32, writeReply) {
	t.Helper()
	st, res := call(t, tgt, &struct {
		rpc.Header
		FH     []byte
		Offset uint64
		Count  uint32
		How    uint32
		Data   []byte
	}{header(procWrite), fh, off, uint32(len(data)), how, data})
	var r writeReply
	if st == stOK {
		if err := xdr.Read(res, &r); err != nil {
			t.Fatal(err)
		}
	}
	return st, r
}

func commit(t *testing.T, tgt *nfsc.Target, fh []byte) (uint32, uint64) {
	t.Helper()
	st, res := call(t, tgt, &struct {
		rpc.Header
		FH     []byte
		Offset uint64
		Count  uint32
	}{header(procCommit), fh, 0, 0})
	var r struct {
		Wcc  nfsc.WccData
		Verf uint64
	}
	if st == stOK {
		if err := xdr.Read(res, &r); err != nil {
			t.Fatal(err)
		}
	}
	return st, r.Verf
}

func lookup(t *testing.T, tgt *nfsc.Target, p string) []byte {
	t.Helper()
	_, fh, err := tgt.Lookup(p)
	if err != nil {
		t.Fatalf("lookup %s: %v", p, err)
	}
	return fh
}

func random(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestMountAndAccessOnEveryRequest(t *testing.T) {
	e := newEnv(t, time.Minute)
	tgt := e.target()
	root := lookup(t, tgt, "/")
	if st, a := getattr(t, tgt, root); st != stOK || !a.IsDir() {
		t.Fatalf("root = %d, %+v", st, a)
	}
	if _, err := e.mount("/nosuch"); err == nil || !strings.Contains(err.Error(), "ACCES") {
		t.Fatalf("an unknown share: %v", err)
	}
	if _, err := e.mount("/media/sub"); err == nil || !strings.Contains(err.Error(), "NOENT") {
		t.Fatalf("a folder inside a share: %v", err)
	}
	// Taking the network off the share stops the mounted client at once.
	e.hosts.set()
	if st, _ := getattr(t, tgt, root); st != stAcces {
		t.Fatalf("after revoking: status %d", st)
	}
	if _, err := e.mount("/media"); err == nil || !strings.Contains(err.Error(), "ACCES") {
		t.Fatalf("mount after revoking: %v", err)
	}
	e.hosts.set(e.grant(true))
	if st, _ := getattr(t, tgt, root); st != stOK {
		t.Fatalf("after granting again: status %d", st)
	}
	if reqs := strings.Join(e.obs.Requests(), ","); !strings.Contains(reqs, "media nfs mount ok") {
		t.Fatalf("requests = %s", reqs)
	}
}

func TestFilesAndDirectories(t *testing.T) {
	e := newEnv(t, time.Minute)
	tgt := e.target()
	data := random(5000) // 27 blocks of 192 bytes
	if _, err := tgt.Create("a.bin", 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := tgt.OpenFile("a.bin", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := e.vol.ReadFile(ctx, "media/a.bin"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("stored content differs: %v", err)
	}
	r, err := tgt.Open("a.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back %d bytes, %v", len(got), err)
	}
	if _, err := tgt.Mkdir("d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := tgt.Rename("a.bin", "d/b.bin"); err != nil {
		t.Fatal(err)
	}
	list, err := tgt.ReadDirPlus("d")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, en := range list {
		names = append(names, en.Name())
		if en.Name() == "b.bin" && en.Size() != int64(len(data)) {
			t.Fatalf("b.bin size %d", en.Size())
		}
	}
	if !strings.Contains(strings.Join(names, ","), "b.bin") {
		t.Fatalf("d lists %v", names)
	}
	if err := tgt.RmDir("d"); err == nil {
		t.Fatal("removed a directory that is not empty")
	}
	if err := tgt.Remove("d/b.bin"); err != nil {
		t.Fatal(err)
	}
	if err := tgt.RmDir("d"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.vol.Stat(ctx, "media/d"); !os.IsNotExist(err) {
		t.Fatalf("d still exists: %v", err)
	}
	// Nothing outside the share's folder is reachable.
	if _, _, err := tgt.Lookup("../outside.txt"); err == nil {
		t.Fatal("looked up a file outside the share")
	}
	if e.obs.Bytes("media nfs in") != int64(len(data)) || e.obs.Bytes("media nfs out") != int64(len(data)) {
		t.Fatalf("bytes in %d, out %d", e.obs.Bytes("media nfs in"), e.obs.Bytes("media nfs out"))
	}
}

// TestUnstableWritesWaitForCommit checks NFSv3's write model: unstable
// writes are acknowledged as such and gathered into whole blocks, and the
// client sees them before COMMIT stores them.
func TestUnstableWritesWaitForCommit(t *testing.T) {
	e := newEnv(t, time.Minute)
	tgt := e.target()
	if _, err := tgt.Create("f", 0o644); err != nil {
		t.Fatal(err)
	}
	fh := lookup(t, tgt, "f")
	data := random(4 * 192) // four blocks
	blocks := e.store.Len()
	var verf uint64
	for off := 0; off < len(data); off += 96 {
		st, r := write(t, tgt, fh, uint64(off), data[off:off+96], 0)
		if st != stOK || r.Count != 96 || r.How != 0 {
			t.Fatalf("unstable write at %d = %d, %+v", off, st, r)
		}
		verf = r.Verf
	}
	if got, _ := e.vol.ReadFile(ctx, "media/f"); len(got) != 0 {
		t.Fatalf("stored before COMMIT: %d bytes", len(got))
	}
	if st, a := getattr(t, tgt, fh); st != stOK || a.Size() != int64(len(data)) {
		t.Fatalf("the client does not see its own writes: %d, %+v", st, a)
	}
	if st, v := commit(t, tgt, fh); st != stOK || v != verf {
		t.Fatalf("COMMIT = %d, verifier %x (writes said %x)", st, v, verf)
	}
	if got, _ := e.vol.ReadFile(ctx, "media/f"); !bytes.Equal(got, data) {
		t.Fatal("COMMIT did not store the writes")
	}
	if n := e.store.Len() - blocks; n != 4 {
		t.Fatalf("eight writes and a commit stored %d blocks, want 4", n)
	}
	// A stable write is stored before the reply.
	st, r := write(t, tgt, fh, 0, []byte("STABLE"), 2)
	if st != stOK || r.How != 2 {
		t.Fatalf("stable write = %d, %+v", st, r)
	}
	if got, _ := e.vol.ReadFile(ctx, "media/f"); !bytes.HasPrefix(got, []byte("STABLE")) {
		t.Fatal("a stable write was not stored")
	}
	// After a restart the verifier changes, so clients resend what they
	// had not committed.
	e.restart()
	tgt = e.target()
	if _, r := write(t, tgt, fh, 0, []byte("x"), 0); r.Verf == verf {
		t.Fatal("the write verifier survived a restart")
	}
}

func TestIdleFilesAreCommitted(t *testing.T) {
	e := newEnv(t, 200*time.Millisecond)
	tgt := e.target()
	tgt.Create("f", 0o644)
	fh := lookup(t, tgt, "f")
	if st, _ := write(t, tgt, fh, 0, []byte("left behind"), 0); st != stOK {
		t.Fatal(st)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, _ := e.vol.ReadFile(ctx, "media/f"); string(got) == "left behind" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("an idle file's writes were never committed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestHandles checks file handles: they follow a file through renames and
// restarts, go stale when it leaves the share or is deleted, and cannot be
// forged into another share.
func TestHandles(t *testing.T) {
	e := newEnv(t, time.Minute)
	tgt := e.target()
	e.vol.WriteFile(ctx, "media/f", []byte("hello"), 0o644)
	fh := lookup(t, tgt, "f")
	if err := e.vol.Rename(ctx, "media/f", "media/sub/g"); err != nil {
		t.Fatal(err)
	}
	if st, a := getattr(t, tgt, fh); st != stOK || a.Size() != 5 {
		t.Fatalf("after a rename: %d, %+v", st, a)
	}
	e.restart()
	tgt = e.target()
	if st, _ := getattr(t, tgt, fh); st != stOK {
		t.Fatalf("after a restart: %d", st)
	}
	if err := e.vol.Rename(ctx, "media/sub/g", "g"); err != nil {
		t.Fatal(err)
	}
	if st, _ := getattr(t, tgt, fh); st != stStale {
		t.Fatalf("moved out of the share: %d", st)
	}
	e.vol.Rename(ctx, "g", "media/g")
	e.vol.Remove(ctx, "media/g")
	if st, _ := getattr(t, tgt, fh); st != stStale {
		t.Fatalf("deleted: %d", st)
	}
	if st, _ := getattr(t, tgt, []byte{1, 2, 3}); st != stBadHndl {
		t.Fatalf("a garbage handle: %d", st)
	}
	out, _ := e.vol.Stat(ctx, "outside.txt")
	if st, _ := getattr(t, tgt, encodeHandle(7, out.ID)); st != stStale {
		t.Fatalf("a forged handle for a file outside the share: %d", st)
	}
	if st, _ := getattr(t, tgt, encodeHandle(8, out.ID)); st != stAcces {
		t.Fatalf("a handle for another share: %d", st)
	}
}

// TestAccessAndOwner checks what kernel clients decide permissions from:
// ACCESS grants everything on a writable share and only reading on a
// read-only one, and files show as owned by the user the client acts for.
func TestAccessAndOwner(t *testing.T) {
	e := newEnv(t, time.Minute)
	access := func(tgt *nfsc.Target) uint32 {
		st, res := call(t, tgt, &struct {
			rpc.Header
			FH   []byte
			Mask uint32
		}{header(4), lookup(t, tgt, "/"), 0x3f})
		var r struct {
			Attr nfsc.PostOpAttr
			Mask uint32
		}
		if st != stOK {
			t.Fatalf("ACCESS: %d", st)
		}
		if err := xdr.Read(res, &r); err != nil {
			t.Fatal(err)
		}
		return r.Mask
	}
	tgt := e.target()
	if m := access(tgt); m != 0x3f {
		t.Fatalf("ACCESS on a writable share = %#x", m)
	}
	if st, a := getattr(t, tgt, lookup(t, tgt, "/")); st != stOK || a.UID != 1000 || a.GID != 1000 {
		t.Fatalf("owner = %+v", a)
	}
	e.hosts.set(e.grant(false))
	if m := access(tgt); m != 0x23 {
		t.Fatalf("ACCESS on a read-only share = %#x, want read, lookup and execute", m)
	}
}

func TestReadOnlyShare(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/f", []byte("read me"), 0o644)
	e.hosts.set(e.grant(false))
	tgt := e.target()
	r, err := tgt.Open("f")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(r); string(got) != "read me" {
		t.Fatalf("read %q", got)
	}
	if st, _ := write(t, tgt, lookup(t, tgt, "f"), 0, []byte("no"), 2); st != stROFS {
		t.Fatalf("write to a read-only share: %d", st)
	}
	if _, err := tgt.Create("new", 0o644); err == nil {
		t.Fatal("created a file in a read-only share")
	}
	if err := tgt.Remove("f"); err == nil {
		t.Fatal("removed a file from a read-only share")
	}
}

func TestExclusiveCreateAndErrors(t *testing.T) {
	e := newEnv(t, time.Minute)
	tgt := e.target()
	root := lookup(t, tgt, "/")
	create := func(name string) uint32 {
		st, _ := call(t, tgt, &struct {
			rpc.Header
			Dir  []byte
			Name string
			Mode uint32
			Verf [8]byte
		}{header(procCreate), root, name, 2, [8]byte{1}})
		return st
	}
	if st := create("lock"); st != stOK {
		t.Fatalf("exclusive create: %d", st)
	}
	if st := create("lock"); st != stExist {
		t.Fatalf("exclusive create of an existing file: %d", st)
	}
	if _, err := e.vol.Stat(ctx, "media/lock"); err != nil {
		t.Fatal(err)
	}
	// A full volume says so.
	if _, err := e.fs.CreateVolume(ctx, "small", "standard", 100); err != nil {
		t.Fatal(err)
	}
	small, _ := e.fs.Volume(ctx, "small")
	small.WriteFile(ctx, "f", nil, 0o644)
	e.hosts.set(adapter.Grant{ID: 9, Share: "small", Volume: small, Root: "/", Writable: true})
	stgt, err := e.mount("/small")
	if err != nil {
		t.Fatal(err)
	}
	fh := lookup(t, stgt, "f")
	if st, _ := write(t, stgt, fh, 0, random(500), 2); st != stNoSpc {
		t.Fatalf("a stable write over the quota: %d", st)
	}
	if st, _ := write(t, stgt, fh, 0, random(500), 0); st != stOK {
		t.Fatalf("an unstable write over the quota: %d", st)
	}
	if st, _ := commit(t, stgt, fh); st != stNoSpc {
		t.Fatalf("committing writes over the quota: %d", st)
	}
	// Removing a directory that is not empty.
	e.hosts.set(e.grant(true))
	if err := tgt.RmDir("sub"); err != nil {
		t.Fatal(err)
	}
	e.vol.MkdirAll(ctx, "media/full/x", 0o755)
	st, _ := call(t, tgt, &struct {
		rpc.Header
		Dir  []byte
		Name string
	}{header(13), root, "full"})
	if st != stNotEmpty {
		t.Fatalf("RMDIR of a directory that is not empty: %d", st)
	}
}
