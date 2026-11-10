package nfsv3

// TritonDrive: this file is an addition to go-nfs.

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	billy "github.com/go-git/go-billy/v5"
)

// heldHandler answers GETATTR of any handle with NFS3ERR_STALE. A request
// for the handle "held" waits until release is closed, whatever its
// context says. Each handle goes to started as its request is handled.
type heldHandler struct {
	started chan string
	release chan struct{}
	once    sync.Once
}

func (h *heldHandler) releaseAll() { h.once.Do(func() { close(h.release) }) }

func (h *heldHandler) Mount(context.Context, net.Conn, MountRequest) (MountStatus, billy.Filesystem, []AuthFlavor) {
	return MountStatusErrNoEnt, nil, nil
}
func (h *heldHandler) Change(billy.Filesystem) billy.Change                    { return nil }
func (h *heldHandler) FSStat(context.Context, billy.Filesystem, *FSStat) error { return nil }
func (h *heldHandler) ToHandle(billy.Filesystem, []string) []byte              { return nil }
func (h *heldHandler) InvalidateHandle(billy.Filesystem, []byte) error         { return nil }
func (h *heldHandler) HandleLimit() int                                        { return 1 }

func (h *heldHandler) FromHandle(ctx context.Context, fh []byte) (billy.Filesystem, []string, error) {
	h.started <- string(fh)
	if string(fh) == "held" {
		<-h.release
	}
	return nil, nil, &NFSStatusError{NFSStatusStale, os.ErrNotExist}
}

// testServer is a Server on a loopback port, and one connection to it.
type testServer struct {
	t       *testing.T
	h       *heldHandler
	l       net.Listener
	conn    net.Conn
	cancel  context.CancelFunc
	track   sync.WaitGroup
	replies chan uint32 // each reply's xid, as it comes; closed with the connection
}

func startServer(t *testing.T, programs map[uint32]Program) *testServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ts := &testServer{
		t:       t,
		h:       &heldHandler{started: make(chan string, 1000), release: make(chan struct{})},
		l:       l,
		cancel:  cancel,
		replies: make(chan uint32, 1000),
	}
	srv := &Server{Handler: ts.h, Context: ctx, Programs: programs, Track: &ts.track}
	ts.track.Add(1)
	go func() {
		defer ts.track.Done()
		srv.Serve(l)
	}()
	if ts.conn, err = net.Dial("tcp", l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(ts.replies)
		br := bufio.NewReader(ts.conn)
		for {
			var mark [4]byte
			if _, err := io.ReadFull(br, mark[:]); err != nil {
				return
			}
			msg := make([]byte, binary.BigEndian.Uint32(mark[:])&^(1<<31))
			if _, err := io.ReadFull(br, msg); err != nil || len(msg) < 4 {
				return
			}
			ts.replies <- binary.BigEndian.Uint32(msg)
		}
	}()
	t.Cleanup(func() {
		ts.h.releaseAll()
		cancel()
		l.Close()
		ts.conn.Close()
		ts.track.Wait()
	})
	return ts
}

// send sends a call of prog's proc, with AUTH_NULL, and args.
func (ts *testServer) send(xid, prog, vers, proc uint32, args []byte) {
	ts.t.Helper()
	b := make([]byte, 4, 44+len(args))
	for _, v := range []uint32{xid, 0, 2, prog, vers, proc, 0, 0, 0, 0} {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	b = append(b, args...)
	binary.BigEndian.PutUint32(b, uint32(len(b)-4)|1<<31)
	if _, err := ts.conn.Write(b); err != nil {
		ts.t.Fatal(err)
	}
}

// getattr sends a GETATTR of handle: four bytes, as XDR needs no padding.
func (ts *testServer) getattr(xid uint32, handle string) {
	ts.t.Helper()
	args := binary.BigEndian.AppendUint32(nil, uint32(len(handle)))
	ts.send(xid, nfsServiceID, 3, uint32(NFSProcedureGetAttr), append(args, handle...))
}

// started waits until the request for handle is being handled.
func (ts *testServer) started(handle string) {
	ts.t.Helper()
	select {
	case got := <-ts.h.started:
		if got != handle {
			ts.t.Fatalf("%q started; want %q", got, handle)
		}
	case <-time.After(5 * time.Second):
		ts.t.Fatalf("%q never started", handle)
	}
}

// reply waits for the next reply and returns its xid.
func (ts *testServer) reply() uint32 {
	ts.t.Helper()
	select {
	case xid, ok := <-ts.replies:
		if !ok {
			ts.t.Fatal("the connection closed")
		}
		return xid
	case <-time.After(5 * time.Second):
		ts.t.Fatal("no reply")
	}
	return 0
}

// quiet checks that no reply comes for a while.
func (ts *testServer) quiet() {
	ts.t.Helper()
	select {
	case xid := <-ts.replies:
		ts.t.Fatalf("reply %d came", xid)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestRequestsAnsweredAsTheyEnd: a connection's NFS requests are handled
// at once. One that waits holds up neither the requests after it nor
// their replies (ADR-0055).
func TestRequestsAnsweredAsTheyEnd(t *testing.T) {
	ts := startServer(t, nil)
	ts.getattr(1, "held")
	ts.started("held")
	ts.getattr(2, "fast")
	if xid := ts.reply(); xid != 2 {
		t.Fatalf("reply %d came first; want 2, past the request that waits", xid)
	}
	ts.h.releaseAll()
	if xid := ts.reply(); xid != 1 {
		t.Fatalf("reply %d; want 1", xid)
	}
}

// TestRequestsInFlightAreCapped: past maxInflight requests being handled,
// the connection is not read until one ends.
func TestRequestsInFlightAreCapped(t *testing.T) {
	t.Cleanup(func(n int) func() { return func() { maxInflight = n } }(maxInflight))
	maxInflight = 2
	ts := startServer(t, nil)
	ts.getattr(1, "held")
	ts.getattr(2, "held")
	ts.getattr(3, "fast")
	ts.started("held")
	ts.started("held")
	ts.quiet()
	select {
	case h := <-ts.h.started:
		t.Fatalf("%q started past the cap", h)
	default:
	}
	ts.h.releaseAll()
	got := map[uint32]bool{}
	for range 3 {
		got[ts.reply()] = true
	}
	if !got[1] || !got[2] || !got[3] {
		t.Fatalf("replies %v; want 1, 2 and 3", got)
	}
}

// TestOtherProgramsAnsweredInOrder: the lock manager's calls are handled
// one at a time, in the order they came: a client may send a lock and its
// unlock without waiting for either.
func TestOtherProgramsAnsweredInOrder(t *testing.T) {
	var mu sync.Mutex
	var procs []uint32
	first, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	nlm := func(ctx context.Context, vers, proc uint32, args []byte) (uint32, []byte) {
		mu.Lock()
		procs = append(procs, proc)
		mu.Unlock()
		if proc == 1 {
			close(first)
			<-release
		}
		return 0, nil
	}
	ts := startServer(t, map[uint32]Program{100021: nlm})
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	ts.send(1, 100021, 4, 1, nil)
	<-first
	ts.send(2, 100021, 4, 2, nil)
	ts.quiet()
	mu.Lock()
	n := len(procs)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d calls handled while the first waits; want 1", n)
	}
	once.Do(func() { close(release) })
	if xid := ts.reply(); xid != 1 {
		t.Fatalf("reply %d; want 1", xid)
	}
	if xid := ts.reply(); xid != 2 {
		t.Fatalf("reply %d; want 2", xid)
	}
}

// TestTrackCountsRequests: once the server's context ends, a wait on Track
// lasts until the requests being handled end, so the caller can commit
// what they wrote after them.
func TestTrackCountsRequests(t *testing.T) {
	ts := startServer(t, nil)
	ts.getattr(1, "held")
	ts.started("held")
	ts.cancel()
	ts.l.Close()
	waited := make(chan struct{})
	go func() {
		ts.track.Wait()
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("the wait ended with a request still being handled")
	case <-time.After(200 * time.Millisecond):
	}
	ts.h.releaseAll()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end with the request")
	}
}

// TestOversizedRecordClosesTheConnection: a record past maxRequest is not
// read: the connection closes.
func TestOversizedRecordClosesTheConnection(t *testing.T) {
	ts := startServer(t, nil)
	var mark [4]byte
	binary.BigEndian.PutUint32(mark[:], uint32(maxRequest+1)|1<<31)
	if _, err := ts.conn.Write(mark[:]); err != nil {
		t.Fatal(err)
	}
	select {
	case xid, ok := <-ts.replies:
		if ok {
			t.Fatalf("reply %d", xid)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the connection stayed open")
	}
}
