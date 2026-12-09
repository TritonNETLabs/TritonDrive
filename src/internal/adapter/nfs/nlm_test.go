package nfs

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// NFS locks (ADR-0030), through raw RPC calls as a client's lock manager
// makes them.

// nlmClient is a client process's lock requests.
type nlmClient struct {
	t      *testing.T
	e      *env
	caller string
	svid   int32
}

func (e *env) nlmClient(caller string, svid int32) *nlmClient {
	return &nlmClient{t: e.t, e: e, caller: caller, svid: svid}
}

func (c *nlmClient) lock(fh []byte, offset, length uint64) nlmLock {
	return nlmLock{caller: c.caller, fh: fh, oh: []byte(c.caller + "-oh"), svid: c.svid, offset: offset, length: length}
}

// call calls an NLM procedure over TCP and returns the reply's body.
func (c *nlmClient) call(proc uint32, args []byte) *xdrReader {
	c.t.Helper()
	ap := netip.MustParseAddrPort(c.e.addr)
	reply, err := callTCP(context.Background(), ap, nlmProg, 4, proc, args)
	if err != nil {
		c.t.Fatalf("NLM %d: %v", proc, err)
	}
	return &xdrReader{b: reply}
}

// status calls a procedure answering nlm4_res and returns its status.
func (c *nlmClient) status(proc uint32, args []byte) uint32 {
	c.t.Helper()
	r := c.call(proc, args)
	if cookie := string(r.opaque(1024)); cookie != "cookie" {
		c.t.Fatalf("NLM %d: cookie %q", proc, cookie)
	}
	return r.u32()
}

func (c *nlmClient) lockReq(l nlmLock, exclusive, block bool) uint32 {
	w := &xdrWriter{}
	w.opaque([]byte("cookie"))
	w.bool(block)
	w.bool(exclusive)
	l.write(w)
	w.bool(false) // reclaim
	w.i32(3)      // state
	return c.status(2, w.b)
}

func (c *nlmClient) unlockReq(l nlmLock) uint32 {
	w := &xdrWriter{}
	w.opaque([]byte("cookie"))
	l.write(w)
	return c.status(4, w.b)
}

func (c *nlmClient) cancelReq(l nlmLock, exclusive bool) uint32 {
	w := &xdrWriter{}
	w.opaque([]byte("cookie"))
	w.bool(true)
	w.bool(exclusive)
	l.write(w)
	return c.status(3, w.b)
}

// testReq asks TEST; for a denial, it returns the holder's svid and range.
func (c *nlmClient) testReq(l nlmLock, exclusive bool) (st uint32, svid int32, offset, length uint64) {
	c.t.Helper()
	w := &xdrWriter{}
	w.opaque([]byte("cookie"))
	w.bool(exclusive)
	l.write(w)
	r := c.call(1, w.b)
	r.opaque(1024)
	if st = r.u32(); st == nlmDenied {
		r.bool()
		svid = r.i32()
		r.opaque(1024)
		offset, length = r.u64(), r.u64()
	}
	return st, svid, offset, length
}

func expectStatus(t *testing.T, what string, got, want uint32) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: NLM status %d, want %d", what, got, want)
	}
}

func TestNLMLocks(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789abcdefghijklmnopqrstuvwxyz"), 0o644)
	tgt := e.target()
	fh := lookup(t, tgt, "a.txt")
	one, two := e.nlmClient("client1", 1), e.nlmClient("client2", 2)

	expectStatus(t, "one locks 0-9", one.lockReq(one.lock(fh, 0, 10), true, false), nlmGranted)
	if st, svid, off, n := two.testReq(two.lock(fh, 5, 1), true); st != nlmDenied || svid != 1 || off != 0 || n != 10 {
		t.Fatalf("two's test = %d, holder %d at %d+%d", st, svid, off, n)
	}
	expectStatus(t, "two locks 5", two.lockReq(two.lock(fh, 5, 1), true, false), nlmDenied)
	expectStatus(t, "two shares 10-19", two.lockReq(two.lock(fh, 10, 10), false, false), nlmGranted)
	expectStatus(t, "one shares 15 too", one.lockReq(one.lock(fh, 15, 1), false, false), nlmGranted)
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	held := e.vol.FileLocks(a.ID)
	if len(held) != 3 || held[0].Holder != "client1 over NFS" {
		t.Fatalf("held = %+v", held)
	}

	// Across protocols: NFS locks bind the others, and theirs NFS.
	viaWebDAV := vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "webdav"})
	f, _ := e.vol.Open(viaWebDAV, "media/a.txt")
	if _, err := f.ReadAt(make([]byte, 1), 3); !errors.Is(err, vfs.ErrLockConflict) {
		t.Fatalf("another protocol reads what NFS locked: %v", err)
	}
	f.Close()
	smb := vfs.LockOwner{Protocol: "smb", ID: 9}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 30, End: 31}, false); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, "an NFS lock over an SMB one", two.lockReq(two.lock(fh, 31, 0), false, false), nlmDenied)
	if st, svid, off, n := two.testReq(two.lock(fh, 30, 1), false); st != nlmDenied || svid != 0 || off != 30 || n != 2 {
		t.Fatalf("a test against SMB's lock = %d, holder %d at %d+%d", st, svid, off, n)
	}
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)

	// Unlocking splits; a length of 0 reaches the end.
	expectStatus(t, "one unlocks 0-4", one.unlockReq(one.lock(fh, 0, 5)), nlmGranted)
	expectStatus(t, "two locks 0-4", two.lockReq(two.lock(fh, 0, 5), true, false), nlmGranted)
	expectStatus(t, "two locks 5-9", two.lockReq(two.lock(fh, 5, 5), true, false), nlmDenied)
	expectStatus(t, "one unlocks the rest", one.unlockReq(one.lock(fh, 0, 0)), nlmGranted)
	expectStatus(t, "two locks to the end", two.lockReq(two.lock(fh, 5, 0), true, false), nlmGranted)
	if st, _, _, _ := one.testReq(one.lock(fh, 1<<40, 1), false); st != nlmDenied {
		t.Fatalf("a test far past the end: %d", st)
	}

	// Handles that name nothing; a snapshot's file.
	expectStatus(t, "a forged handle", one.lockReq(one.lock([]byte("not a handle"), 0, 1), true, false), nlmStaleFH)
	if _, err := e.fs.TakeSnapshot(ctx, "v", ""); err != nil {
		t.Fatal(err)
	}
	snapFH := lookup(t, tgt, ".tritondrive-snapshots")
	expectStatus(t, "the snapshots folder", one.lockReq(one.lock(snapFH, 0, 1), true, false), nlmGranted)
}

// fakeClient is a client's port mapper and lock manager, which take the
// server's calls back.
type fakeClient struct {
	pmapPort int
	mu       sync.Mutex
	granted  []string // the cookies of GRANTED calls
	answer   uint32
}

func newFakeClient(t *testing.T) *fakeClient {
	c := &fakeClient{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	nlm, _ := net.Listen("tcp", "127.0.0.1:0")
	pmap, _ := net.Listen("tcp", "127.0.0.1:0")
	c.pmapPort = pmap.Addr().(*net.TCPAddr).Port
	nlmPort := uint32(nlm.Addr().(*net.TCPAddr).Port)
	go serveTCP(ctx, pmap, func(ctx context.Context, prog, vers, proc uint32, args []byte) (uint32, []byte) {
		w := &xdrWriter{}
		w.u32(nlmPort)
		return rpcSuccess, w.b
	})
	go serveTCP(ctx, nlm, func(ctx context.Context, prog, vers, proc uint32, args []byte) (uint32, []byte) {
		r := &xdrReader{b: args}
		cookie := r.opaque(1024)
		c.mu.Lock()
		c.granted = append(c.granted, string(cookie))
		answer := c.answer
		c.mu.Unlock()
		w := &xdrWriter{}
		w.opaque(cookie)
		w.u32(answer)
		return rpcSuccess, w.b
	})
	return c
}

func (c *fakeClient) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.granted...)
}

func TestNLMWaitingLocks(t *testing.T) {
	fake := newFakeClient(t)
	e := newEnv(t, time.Minute, func(c *Config) { c.ClientPortmapper = fake.pmapPort })
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	fh := lookup(t, e.target(), "a.txt")
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	one, two := e.nlmClient("client1", 1), e.nlmClient("client2", 2)
	expectStatus(t, "one locks", one.lockReq(one.lock(fh, 0, 0), true, false), nlmGranted)
	expectStatus(t, "two waits", two.lockReq(two.lock(fh, 0, 1), true, true), nlmBlocked)
	expectStatus(t, "two asks again", two.lockReq(two.lock(fh, 0, 1), true, true), nlmBlocked)
	time.Sleep(50 * time.Millisecond)
	if got := fake.calls(); len(got) != 0 {
		t.Fatalf("called back while one holds it: %q", got)
	}
	expectStatus(t, "one unlocks", one.unlockReq(one.lock(fh, 0, 0)), nlmGranted)
	waitFor(t, "a GRANTED call", func() bool { return len(fake.calls()) == 1 })
	if held := e.vol.FileLocks(a.ID); len(held) != 1 || held[0].Holder != "client2 over NFS" {
		t.Fatalf("held after the call back = %+v", held)
	}

	// A cancelled wait is never granted.
	expectStatus(t, "one waits", one.lockReq(one.lock(fh, 0, 1), true, true), nlmBlocked)
	expectStatus(t, "one cancels", one.cancelReq(one.lock(fh, 0, 1), true), nlmGranted)
	expectStatus(t, "one cancels nothing", one.cancelReq(one.lock(fh, 0, 1), true), nlmDenied)
	expectStatus(t, "two unlocks", two.unlockReq(two.lock(fh, 0, 1)), nlmGranted)
	time.Sleep(100 * time.Millisecond)
	if got := fake.calls(); len(got) != 1 {
		t.Fatalf("calls after a cancelled wait: %q", got)
	}
	if held := e.vol.FileLocks(a.ID); len(held) != 0 {
		t.Fatalf("held after the cancel = %+v", held)
	}

	// A client that no longer wants what it waited for: released.
	fake.answer = nlmDenied
	expectStatus(t, "two locks", two.lockReq(two.lock(fh, 0, 0), true, false), nlmGranted)
	expectStatus(t, "one waits", one.lockReq(one.lock(fh, 0, 1), true, true), nlmBlocked)
	expectStatus(t, "two unlocks", two.unlockReq(two.lock(fh, 0, 0)), nlmGranted)
	waitFor(t, "the second GRANTED call", func() bool { return len(fake.calls()) == 2 })
	waitFor(t, "the refused grant to go", func() bool { return len(e.vol.FileLocks(a.ID)) == 0 })
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("no %s", what)
}

func TestNLMRebootsAndRestarts(t *testing.T) {
	keep := &adaptertest.Keeper{}
	e := newEnv(t, time.Minute, func(c *Config) { c.Keeper = keep })
	volume := func(name string) (*vfs.Volume, error) { return e.fs.Volume(ctx, name) }
	if err := e.srv.Restore(ctx, volume); err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	fh := lookup(t, e.target(), "a.txt")
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	one, two := e.nlmClient("client1", 1), e.nlmClient("client2", 2)
	expectStatus(t, "one locks", one.lockReq(one.lock(fh, 0, 5), true, false), nlmGranted)
	expectStatus(t, "one locks more", one.lockReq(one.lock(fh, 7, 1), false, false), nlmGranted)
	if n := keep.Count("nfs"); n != 1 {
		t.Fatalf("saved = %d", n)
	}

	// The server restarts: the lock manager starts empty.
	held := e.vol.FileLocks(a.ID)
	e.vol.Unlock(a.ID, held[0].Owner, 0, vfs.MaxOffset)
	e.restart()
	if err := e.srv.Restore(ctx, volume); err != nil {
		t.Fatal(err)
	}
	if again := e.vol.FileLocks(a.ID); len(again) != 2 || !again[0].Since.Equal(held[0].Since) {
		t.Fatalf("restored = %+v, was %+v", again, held)
	}
	expectStatus(t, "two locks over one's", two.lockReq(two.lock(fh, 4, 1), true, false), nlmDenied)

	// An administrator releases it.
	if err := keep.Release(ctx, a.ID, held[0].Owner); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, "two locks once released", two.lockReq(two.lock(fh, 4, 1), true, false), nlmGranted)
	if n := keep.Count("nfs"); n != 1 { // two's
		t.Fatalf("saved after the release = %d", n)
	}

	// Client two reboots: its status monitor says so, over UDP.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go e.srv.ServeUDP(pc)
	w := &xdrWriter{}
	w.str("client2")
	w.i32(3)
	if _, err := udpCall(pc.LocalAddr().String(), nsmProg, 1, 6, w.b); err != nil {
		t.Fatal(err)
	}
	if held := e.vol.FileLocks(a.ID); len(held) != 0 {
		t.Fatalf("held after client two rebooted = %+v", held)
	}
	if n := keep.Count("nfs"); n != 0 {
		t.Fatalf("saved after client two rebooted = %d", n)
	}
	// FREE_ALL does the same for a client host.
	expectStatus(t, "one locks again", one.lockReq(one.lock(fh, 0, 1), true, false), nlmGranted)
	w = &xdrWriter{}
	w.str("client1")
	w.i32(5)
	one.call(23, w.b)
	if held := e.vol.FileLocks(a.ID); len(held) != 0 {
		t.Fatalf("held after FREE_ALL = %+v", held)
	}
}

// udpCall calls a procedure over UDP and returns the reply's body.
func udpCall(addr string, prog, vers, proc uint32, args []byte) (*xdrReader, error) {
	c, err := net.Dial("udp", addr)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write(encodeCall(7, prog, vers, proc, args)); err != nil {
		return nil, err
	}
	buf := make([]byte, 65536)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	r := &xdrReader{b: buf[:n]}
	r.u32() // xid
	r.u32() // reply
	if r.u32() != 0 {
		return nil, errors.New("denied")
	}
	r.u32()
	r.opaque(400)
	if st := r.u32(); st != rpcSuccess {
		return r, errors.New("not accepted")
	}
	return r, r.err
}

func TestPortmapper(t *testing.T) {
	e := newEnv(t, time.Minute, func(c *Config) { c.Port = 2049 })
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	pc, _ := net.ListenPacket("udp", "127.0.0.1:0")
	go e.srv.ServePortmapper(l)
	go e.srv.ServePortmapperUDP(pc)
	getport := func(call func(args []byte) (*xdrReader, error), prog, vers, prot uint32) uint32 {
		t.Helper()
		w := &xdrWriter{}
		w.u32(prog)
		w.u32(vers)
		w.u32(prot)
		w.u32(0)
		r, err := call(w.b)
		if err != nil {
			t.Fatal(err)
		}
		return r.u32()
	}
	tcp := func(proc, vers uint32) func([]byte) (*xdrReader, error) {
		return func(args []byte) (*xdrReader, error) {
			b, err := callTCP(ctx, netip.MustParseAddrPort(l.Addr().String()), pmapProg, vers, proc, args)
			return &xdrReader{b: b}, err
		}
	}
	udp := func(args []byte) (*xdrReader, error) { return udpCall(pc.LocalAddr().String(), pmapProg, 2, 3, args) }
	for _, c := range []struct {
		prog, vers, prot, want uint32
	}{{nfsProg, 3, ipTCP, 2049}, {mountProg, 3, ipTCP, 2049}, {nlmProg, 4, ipTCP, 2049}, {nlmProg, 4, ipUDP, 2049},
		{nsmProg, 1, ipUDP, 2049}, {nfsProg, 4, ipTCP, 2049}, {nfsProg, 4, ipUDP, 0}, {nfsProg, 3, ipUDP, 0}, {200000, 1, ipTCP, 0}} {
		if got := getport(tcp(3, 2), c.prog, c.vers, c.prot); got != c.want {
			t.Errorf("GETPORT %d.%d/%d over TCP = %d, want %d", c.prog, c.vers, c.prot, got, c.want)
		}
		if got := getport(udp, c.prog, c.vers, c.prot); got != c.want {
			t.Errorf("GETPORT %d.%d/%d over UDP = %d, want %d", c.prog, c.vers, c.prot, got, c.want)
		}
	}
	// A program on this machine registers, as a client's lock manager does.
	w := &xdrWriter{}
	w.u32(200000)
	w.u32(1)
	w.u32(ipTCP)
	w.u32(4045)
	if r, err := tcp(1, 2)(w.b); err != nil || !r.bool() {
		t.Fatalf("SET: %v", err)
	}
	if got := getport(tcp(3, 2), 200000, 1, ipTCP); got != 4045 {
		t.Fatalf("GETPORT of what was set = %d", got)
	}
	// Linux's lock manager, a client on this machine, unsets the lock
	// manager's program and registers its own: clients still find ours,
	// and calls back to the client go to its.
	w = &xdrWriter{}
	w.u32(nlmProg)
	w.u32(4)
	w.u32(0)
	w.u32(0)
	tcp(2, 2)(w.b)
	w = &xdrWriter{}
	w.u32(nlmProg)
	w.u32(4)
	w.u32(ipTCP)
	w.u32(4046)
	if r, err := tcp(1, 2)(w.b); err != nil || !r.bool() {
		t.Fatalf("SET of the client's lock manager: %v", err)
	}
	if got := getport(tcp(3, 2), nlmProg, 4, ipTCP); got != 2049 {
		t.Errorf("GETPORT of the lock manager after a client registered = %d, want ours", got)
	}
	if got := e.srv.pmap.registered(nlmProg, 4, "tcp"); got != 4046 {
		t.Errorf("the client's lock manager is at %d, want 4046", got)
	}
	// Another machine may ask, but not register or unregister.
	away := withClient(ctx, &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 700}, l.Addr())
	for _, c := range []struct {
		what       string
		proc, prog uint32
	}{{"SET of a new program", 1, 300000}, {"UNSET of the client's lock manager", 2, nlmProg}} {
		w = &xdrWriter{}
		w.u32(c.prog)
		w.u32(4)
		w.u32(ipTCP)
		w.u32(4047)
		if stat, reply := e.srv.pmap.serve(away, netip.MustParseAddr("127.0.0.1"), pmapProg, 2, c.proc, w.b); stat != rpcSuccess || (&xdrReader{b: reply}).bool() {
			t.Errorf("%s from another machine: %d %x", c.what, stat, reply)
		}
	}
	if got := e.srv.pmap.get(300000, 4, "tcp"); got != 0 {
		t.Errorf("another machine registered a program at %d", got)
	}
	if got := e.srv.pmap.registered(nlmProg, 4, "tcp"); got != 4046 {
		t.Errorf("after another machine's calls, the client's lock manager is at %d", got)
	}
	// Version 4's GETADDR, as rpcbind clients ask.
	w = &xdrWriter{}
	w.u32(nlmProg)
	w.u32(4)
	w.str("tcp")
	w.str("")
	w.str("")
	r, err := tcp(3, 4)(w.b)
	if err != nil || r.str(256) != "127.0.0.1.8.1" {
		t.Fatalf("GETADDR = %v", err)
	}
	// Version 5 is not served.
	if _, err := tcp(0, 5)(nil); err == nil {
		t.Fatal("version 5 answered")
	}
}
