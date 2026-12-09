package nvme

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

// The test hosts send no keep-alives, as Linux does, and the test
// filesystem's tiny blocks make writes slow: under a full run's load,
// TestCommandsAtOnce's 64 writes took up to 9.6 s, near the 10 s a silent
// host is given. So in tests the slack is a minute; the test hosts' own
// 30 s deadlines still catch a hang. TestKeepAliveRunsOut sets its own,
// and the kernel tests, whose host sends keep-alives, keep the server's.
var serverSlack = keepAliveSlack

func TestMain(m *testing.M) {
	keepAliveSlack = time.Minute
	os.Exit(m.Run())
}

// setSlack sets the keep-alive slack for t, restored once t's servers
// have stopped and read it no more: call it before newEnv.
func setSlack(t *testing.T, d time.Duration) {
	t.Helper()
	old := keepAliveSlack
	t.Cleanup(func() { keepAliveSlack = old })
	keepAliveSlack = d
}

const (
	hostA = "nqn.2014-08.org.nvmexpress:uuid:0000000a-0000-0000-0000-000000000000"
	hostB = "nqn.2014-08.org.nvmexpress:uuid:0000000b-0000-0000-0000-000000000000"
	diskN = "nqn.2014-08.org.nvmexpress:uuid:01020304-0506-0708-090a-0b0c0d0e0f10"
	size  = 1 << 20
)

// dir is a test's directory: hosts allowed the one disk.
type dir struct {
	mu    sync.Mutex
	disk  adapter.Disk
	allow map[string]bool
	ch    chan struct{}
}

func (d *dir) HostDisks(ctx context.Context, host string, addr netip.Addr) ([]adapter.Disk, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.allow[host] {
		return nil, nil
	}
	return []adapter.Disk{d.disk}, nil
}

func (d *dir) Changed() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ch
}

// change changes who may use the disk, and tells the server.
func (d *dir) change(fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn()
	close(d.ch)
	d.ch = make(chan struct{})
}

type env struct {
	t    *testing.T
	s    *Server
	addr string
	dir  *dir
	fs   *vfs.FS
	vol  *vfs.Volume
}

func newEnv(t *testing.T) *env { return newEnvWith(t, size) }

// newEnvWith serves a disk of n bytes on a filesystem tweak changes.
func newEnvWith(t *testing.T, n int64, tweak ...func(*vfs.Options)) *env {
	t.Helper()
	fsys, _ := vfstest.New(t, tweak...)
	vol := vfstest.Volume(t, fsys, "vol")
	d := adapter.Disk{ID: 1, Name: "d1", NQN: diskN, UUID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, Size: n, Volume: vol}
	if err := vol.CreateDisk(ctx, d.Key(), n); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, fs: fsys, vol: vol, dir: &dir{disk: d, allow: map[string]bool{hostA: true, hostB: true}, ch: make(chan struct{})}}
	e.s = New(Config{Directory: e.dir, Port: 4420, Version: "test"})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = l.Addr().String()
	go e.s.Serve(l)
	t.Cleanup(func() { e.s.Close() })
	return e
}

// session is a host's controller of the disk: its admin queue and I/O
// queues.
type session struct {
	admin  *host
	io     []*host
	cntlid uint16
}

// open connects host to the disk with queues I/O queues, enabled, as
// Linux does.
func (e *env) open(hostnqn string, queues int, digests bool) *session {
	e.t.Helper()
	a := dial(e.t, e.addr, digests, digests)
	c := a.connect(0, diskN, hostnqn, 0xffff, 5*time.Second)
	if !c.ok() {
		e.t.Fatalf("connect: %+v", c)
	}
	s := &session{admin: a, cntlid: uint16(c.dw0)}
	if cp := a.propGet(regCAP); cp&0xffff != queueEntries-1 {
		e.t.Fatalf("CAP %#x", cp)
	}
	a.propSet(regCC, 1|6<<16|4<<20)
	if a.propGet(regCSTS)&1 != 1 {
		e.t.Fatal("not ready once enabled")
	}
	n := uint32(queues - 1)
	r, _ := a.call(sqe(opSetFeatures, 0, map[int]uint32{10: featQueues, 11: n | n<<16}, 0, false), nil, false)
	if !r.ok() || r.dw0 != n|n<<16 {
		e.t.Fatalf("set the number of queues: %+v", r)
	}
	for q := 1; q <= queues; q++ {
		h := dial(e.t, e.addr, digests, digests)
		if c := h.connect(uint16(q), diskN, hostnqn, s.cntlid, 0); !c.ok() {
			e.t.Fatalf("connect queue %d: %+v", q, c)
		}
		s.io = append(s.io, h)
	}
	return s
}

func random(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 7))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// readBack reads n bytes at sector slba through q.
func readBack(t *testing.T, q *host, slba uint64, n int) []byte {
	t.Helper()
	c, got := q.call(rw(opRead, slba, n, false, 0), nil, false)
	if !c.ok() {
		t.Fatalf("read %d at %d: %+v", n, slba, c)
	}
	return got
}

// TestIdentify: a controller of a disk tells of itself and its one
// namespace as Linux expects.
func TestIdentify(t *testing.T) {
	e := newEnv(t)
	s := e.open(hostA, 1, false)
	c, id := s.admin.admin4k(opIdentify, 0, map[int]uint32{10: 1})
	le := binary.LittleEndian
	if !c.ok() || len(id) != 4096 {
		t.Fatalf("identify the controller: %+v, %d bytes", c, len(id))
	}
	switch {
	case strings.TrimSpace(string(id[24:64])) != "TritonDrive disk":
		t.Errorf("model %q", id[24:64])
	case le.Uint16(id[78:]) != s.cntlid:
		t.Errorf("controller id %d; connected as %d", le.Uint16(id[78:]), s.cntlid)
	case le.Uint32(id[516:]) != 1:
		t.Errorf("%d namespaces", le.Uint32(id[516:]))
	case nqnString(id[768:1024]) != diskN:
		t.Errorf("subsystem %q", nqnString(id[768:1024]))
	case le.Uint32(id[1792:]) != ioccsz || id[111] != 1 || id[525]&1 != 1:
		t.Errorf("ioccsz %d, type %d, write cache %d", le.Uint32(id[1792:]), id[111], id[525])
	}
	c, ns := s.admin.admin4k(opIdentify, 1, map[int]uint32{10: 0})
	if !c.ok() || le.Uint64(ns[0:]) != size/4096 || ns[130] != 12 || !bytes.Equal(ns[104:120], e.dir.disk.UUID[:]) {
		t.Fatalf("identify the namespace: %+v, size %d, sector 2^%d", c, le.Uint64(ns[0:]), ns[130])
	}
	c, list := s.admin.admin4k(opIdentify, 0, map[int]uint32{10: 2})
	if !c.ok() || le.Uint32(list) != 1 || le.Uint32(list[4:]) != 0 {
		t.Fatalf("active namespaces: %+v, %v", c, list[:8])
	}
	if c, _ := s.admin.admin4k(opIdentify, 2, map[int]uint32{10: 0}); c.ok() || c.sc != 0x0b {
		t.Fatalf("identify namespace 2: %+v; want invalid namespace", c)
	}
	if c, _ := s.admin.admin4k(opGetLogPage, 0, map[int]uint32{10: logSMART | (512/4-1)<<16}); !c.ok() {
		t.Fatalf("SMART log: %+v", c)
	}
	if c, _ := s.admin.call(sqe(0x80, 0, nil, 0, false), nil, false); c.sc != 0x01 || !c.dnr {
		t.Fatalf("an unknown opcode: %+v", c)
	}
}

// TestReadWrite: writes in the capsule and through R2T, across pieces,
// read back, with and without digests.
func TestReadWrite(t *testing.T) {
	for _, digests := range []bool{false, true} {
		name := "plain"
		if digests {
			name = "digests"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			s := e.open(hostA, 2, digests)
			q := s.io[0]
			small := random(8192, 1)
			if c, _ := q.call(rw(opWrite, 3, len(small), true, 0), small, true); !c.ok() {
				t.Fatalf("write in the capsule: %+v", c)
			}
			big := random(256<<10, 2)
			if c, _ := q.call(rw(opWrite, 10, len(big), false, 0), big, false); !c.ok() {
				t.Fatalf("write through R2T: %+v", c)
			}
			if got := readBack(t, s.io[1], 3, len(small)); !bytes.Equal(got, small) {
				t.Fatal("the small write does not read back")
			}
			if got := readBack(t, q, 10, len(big)); !bytes.Equal(got, big) {
				t.Fatal("the large write does not read back")
			}
			if got := readBack(t, q, 200, 4096); !bytes.Equal(got, make([]byte, 4096)) {
				t.Fatal("a sector never written does not read zeros")
			}
			if c, _ := q.call(sqe(opFlush, 1, nil, 0, false), nil, false); !c.ok() {
				t.Fatalf("flush: %+v", c)
			}
			if c, _ := q.call(rw(opRead, size/4096-1, 8192, false, 0), nil, false); c.sc != 0x80 {
				t.Fatalf("a read past the end: %+v", c)
			}
			wrong := rw(opWrite, 0, 4096, true, 0)
			binary.LittleEndian.PutUint32(wrong[32:], 8192)
			if c, _ := q.call(wrong, make([]byte, 8192), true); c.sc != 0x0f {
				t.Fatalf("a write whose data is not its length: %+v", c)
			}
		})
	}
}

// TestCommandsAtOnce: commands sent together are all answered, each with
// its own result.
func TestCommandsAtOnce(t *testing.T) {
	e := newEnv(t)
	s := e.open(hostA, 1, false)
	q := s.io[0]
	const n = 64
	var want [][]byte
	for i := range n {
		b := random(4096, uint64(i))
		q.send(rw(opWrite, uint64(i*3), 4096, true, 0), b)
		want = append(want, b)
	}
	for range n {
		if c := q.result(nil, nil); !c.ok() {
			t.Fatalf("write %d: %+v", c.cid, c)
		}
	}
	reads := map[uint16]uint64{}
	for i := range n {
		reads[q.send(rw(opRead, uint64(i*3), 4096, false, 0), nil)] = uint64(i)
	}
	// Answers come in any order: match each read's data to its id.
	got := map[uint16][]byte{}
	for len(got) < n {
		typ, head, data := q.recv()
		cid := binary.LittleEndian.Uint16(head[8:])
		switch typ {
		case pduC2HData:
			got[cid] = append([]byte(nil), data...)
		case pduCapsuleResp:
			if st := binary.LittleEndian.Uint16(head[22:]); st != 0 {
				t.Fatalf("read %d: status %#x", binary.LittleEndian.Uint16(head[20:]), st)
			}
		}
	}
	for cid, i := range reads {
		if !bytes.Equal(got[cid], want[i]) {
			t.Fatalf("read %d of sector %d does not match its write", cid, i*3)
		}
	}
}

// TestTrim: Dataset Management's deallocation and Write Zeroes make
// sectors read as zeros.
func TestTrim(t *testing.T) {
	e := newEnv(t)
	s := e.open(hostA, 1, false)
	q := s.io[0]
	data := random(128<<10, 3)
	if c, _ := q.call(rw(opWrite, 0, len(data), false, 0), data, false); !c.ok() {
		t.Fatalf("write: %+v", c)
	}
	ranges := make([]byte, 32)
	binary.LittleEndian.PutUint32(ranges[4:], 4) // sectors 2 to 5
	binary.LittleEndian.PutUint64(ranges[8:], 2)
	binary.LittleEndian.PutUint32(ranges[16+4:], 1) // sector 20
	binary.LittleEndian.PutUint64(ranges[16+8:], 20)
	if c, _ := q.call(sqe(opDSM, 1, map[int]uint32{10: 1, 11: 1 << 2}, len(ranges), true), ranges, true); !c.ok() {
		t.Fatalf("deallocate: %+v", c)
	}
	if c, _ := q.call(sqe(opWriteZeroes, 1, map[int]uint32{10: 25, 12: 2}, 0, false), nil, false); !c.ok() {
		t.Fatalf("write zeroes: %+v", c)
	}
	want := append([]byte(nil), data...)
	for _, r := range [][2]int{{2, 6}, {20, 21}, {25, 28}} {
		clear(want[r[0]*4096 : r[1]*4096])
	}
	if got := readBack(t, q, 0, len(data)); !bytes.Equal(got, want) {
		t.Fatal("deallocated sectors do not read as zeros")
	}
}

// TestShutdownCommits: writes never flushed are committed when the host
// shuts the controller down and disconnects.
func TestShutdownCommits(t *testing.T) {
	e := newEnv(t)
	s := e.open(hostA, 1, false)
	data := random(64<<10, 4)
	if c, _ := s.io[0].call(rw(opWrite, 7, len(data), false, 0), data, false); !c.ok() {
		t.Fatalf("write: %+v", c)
	}
	s.io[0].nc.Close()
	s.admin.propSet(regCC, 1|6<<16|4<<20|1<<14)
	deadline := time.Now().Add(10 * time.Second)
	for s.admin.propGet(regCSTS)>>2&3 != 2 {
		if time.Now().After(deadline) {
			t.Fatal("the shutdown never completed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.admin.nc.Close()
	waitGone(t, e.s)
	d, err := e.vol.OpenDisk(ctx, e.dir.disk.Key())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close(ctx)
	got := make([]byte, len(data))
	if err := d.ReadAt(ctx, got, 7*4096); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("after the shutdown: %v; the write is there: %v", err, bytes.Equal(got, data))
	}
}

// waitGone waits until no machine uses a disk.
func waitGone(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(s.Connections()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("still connected: %+v", s.Connections())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestOneMachineAtATime: a second machine is refused while one uses the
// disk; the same machine connecting again replaces its controller; a
// machine not allowed is refused for good.
func TestOneMachineAtATime(t *testing.T) {
	e := newEnv(t)
	first := e.open(hostA, 1, false)
	b := dial(t, e.addr, false, false)
	if c := b.connect(0, diskN, hostB, 0xffff, 5*time.Second); c.sct != 1 || c.sc != 0x81 || c.dnr {
		t.Fatalf("a second machine: %+v; want the controller busy, to try again", c)
	}
	if cs := e.s.Connections(); len(cs) != 1 || cs[0].Host != hostA || cs[0].Queues != 1 {
		t.Fatalf("connections %+v", cs)
	}
	again := e.open(hostA, 1, false)
	first.admin.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := first.admin.br.ReadByte(); err != io.EOF {
		t.Fatalf("the replaced controller's admin queue: %v; want it closed", err)
	}
	if got := readBack(t, again.io[0], 0, 4096); len(got) != 4096 {
		t.Fatal("the new controller does not read")
	}
	stranger := "nqn.2014-08.org.nvmexpress:uuid:0000000c-0000-0000-0000-000000000000"
	c := dial(t, e.addr, false, false).connect(0, diskN, stranger, 0xffff, 5*time.Second)
	if c.sct != 1 || c.sc != 0x82 || !c.dnr || c.dw0>>16 != 256 {
		t.Fatalf("a machine not allowed: %+v; want invalid parameters at the subsystem's name", c)
	}
}

// TestLockedVolume: a machine connecting to a disk of a locked private
// volume is told the controller is busy, to try again, as Linux does;
// once the volume opens, it connects and reads what was written before.
func TestLockedVolume(t *testing.T) {
	e := newEnv(t)
	vk, err := keys.NewLocal("", bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.fs.CreatePrivateVolume(ctx, "p", "standard", 0, vk); err != nil {
		t.Fatal(err)
	}
	pv, err := e.fs.Volume(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	d := e.dir.disk
	d.Volume = pv
	if err := pv.CreateDisk(ctx, d.Key(), size); err != nil {
		t.Fatal(err)
	}
	e.dir.change(func() { e.dir.disk = d })
	s := e.open(hostA, 1, false)
	data := bytes.Repeat([]byte{0x5a}, 4096)
	if c, _ := s.io[0].call(rw(opWrite, 2, 4096, true, 0), data, true); !c.ok() {
		t.Fatalf("write: %+v", c)
	}
	s.admin.nc.Close()
	waitGone(t, e.s)

	if err := e.fs.LockVolume(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	c := dial(t, e.addr, false, false).connect(0, diskN, hostA, 0xffff, 5*time.Second)
	if c.sct != 1 || c.sc != 0x81 || c.dnr {
		t.Fatalf("connecting while the volume is locked: %+v; want the controller busy, to try again", c)
	}
	if cs := e.s.Connections(); len(cs) != 0 {
		t.Fatalf("connections while locked: %+v", cs)
	}
	if err := e.fs.OpenVolume(ctx, "p", vk); err != nil {
		t.Fatal(err)
	}
	again := e.open(hostA, 1, false)
	if got := readBack(t, again.io[0], 2, 4096); !bytes.Equal(got, data) {
		t.Fatal("once the volume opened, the write does not read back")
	}
}

// TestAccessLost: a machine that loses access to the disk is
// disconnected, and the disk is free for another.
func TestAccessLost(t *testing.T) {
	e := newEnv(t)
	s := e.open(hostA, 1, false)
	e.dir.change(func() { delete(e.dir.allow, hostA) })
	s.admin.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := s.admin.br.ReadByte(); err != io.EOF {
		t.Fatalf("after losing access: %v; want the connection closed", err)
	}
	waitGone(t, e.s)
	e.open(hostB, 1, false)
}

// TestKeepAliveRunsOut: a host that sends nothing for longer than its
// keep-alive timeout loses its controller.
func TestKeepAliveRunsOut(t *testing.T) {
	setSlack(t, 0)
	e := newEnv(t)
	a := dial(t, e.addr, false, false)
	if c := a.connect(0, diskN, hostA, 0xffff, 200*time.Millisecond); !c.ok() {
		t.Fatalf("connect: %+v", c)
	}
	a.nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := a.br.ReadByte(); err != io.EOF {
		t.Fatalf("after the keep-alive ran out: %v; want the connection closed", err)
	}
	waitGone(t, e.s)
}

// TestDiscovery: the discovery controller lists the disks the host may
// use, at the address it was reached on, or the one it is told.
func TestDiscovery(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		host string
		n    int
	}{{hostA, 1}, {"nqn.2014-08.org.nvmexpress:uuid:0000000c-0000-0000-0000-000000000000", 0}} {
		a := dial(t, e.addr, false, false)
		if c := a.connect(0, DiscoveryNQN, tc.host, 0xffff, 0); !c.ok() {
			t.Fatalf("connect to discovery: %+v", c)
		}
		c, id := a.admin4k(opIdentify, 0, map[int]uint32{10: 1})
		if !c.ok() || id[111] != 2 || nqnString(id[768:1024]) != DiscoveryNQN {
			t.Fatalf("identify the discovery controller: %+v, type %d", c, id[111])
		}
		c, log := a.admin4k(opGetLogPage, 0, map[int]uint32{10: logDiscovery | (4096/4-1)<<16})
		le := binary.LittleEndian
		if !c.ok() || le.Uint64(log[8:]) != uint64(tc.n) {
			t.Fatalf("discovery log: %+v, %d records; want %d", c, le.Uint64(log[8:]), tc.n)
		}
		if tc.n == 0 {
			continue
		}
		r := log[1024:]
		if r[0] != 3 || r[1] != 1 || r[2] != 2 || nqnString(r[32:64]) != "4420" || nqnString(r[256:512]) != diskN || nqnString(r[512:768]) != "127.0.0.1" {
			t.Fatalf("the record: type %d, family %d, subtype %d, port %q, nqn %q, address %q",
				r[0], r[1], r[2], nqnString(r[32:64]), nqnString(r[256:512]), nqnString(r[512:768]))
		}
		if c, _ := a.admin4k(opIdentify, 1, map[int]uint32{10: 0}); c.ok() {
			t.Fatal("discovery identified a namespace")
		}
	}

	// Behind a port mapping, discovery tells hosts the address and port
	// they are given.
	s := New(Config{Directory: e.dir, Port: 14420, Address: netip.MustParseAddr("192.0.2.10")})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(l)
	t.Cleanup(func() { s.Close() })
	a := dial(t, l.Addr().String(), false, false)
	if c := a.connect(0, DiscoveryNQN, hostA, 0xffff, 0); !c.ok() {
		t.Fatalf("connect to discovery: %+v", c)
	}
	c, log := a.admin4k(opGetLogPage, 0, map[int]uint32{10: logDiscovery | (4096/4-1)<<16})
	if r := log[1024:]; !c.ok() || nqnString(r[32:64]) != "14420" || nqnString(r[512:768]) != "192.0.2.10" {
		t.Fatalf("the record behind a port mapping: %+v, port %q, address %q", c, nqnString(r[32:64]), nqnString(r[512:768]))
	}
}
