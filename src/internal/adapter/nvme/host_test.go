package nvme

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

// hostWait is how long a test host waits on each write and on each PDU it
// reads: a hang fails within it, however long the whole test takes, as it
// may under a full race run's load. Tests that wait for the connection to
// close set their own read deadline before reading.
const hostWait = 30 * time.Second

// host is a test's NVMe/TCP host: one queue's connection, whose commands
// it sends one at a time, or several before reading their answers.
type host struct {
	t            *testing.T
	nc           net.Conn
	br           *bufio.Reader
	hdgst, ddgst bool
	cid          uint16
	qid          uint16
}

// dial connects a queue and exchanges ICReq and ICResp.
func dial(t *testing.T, addr string, hdgst, ddgst bool) *host {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	nc.SetDeadline(time.Now().Add(hostWait))
	h := &host{t: t, nc: nc, br: bufio.NewReader(nc), hdgst: hdgst, ddgst: ddgst}
	b := make([]byte, hlenIC)
	b[2] = hlenIC
	binary.LittleEndian.PutUint32(b[4:], hlenIC)
	if hdgst {
		b[11] |= dgstHeader
	}
	if ddgst {
		b[11] |= dgstData
	}
	if _, err := nc.Write(b); err != nil {
		t.Fatal(err)
	}
	r := make([]byte, hlenIC)
	if _, err := io.ReadFull(h.br, r); err != nil {
		t.Fatal(err)
	}
	if r[0] != pduICResp || r[11] != b[11] {
		t.Fatalf("ICResp: type %#x, digests %#x", r[0], r[11])
	}
	return h
}

// sqe builds a command: dwords 10 to 15 from cdw, the SGL for n bytes of
// data, in the capsule or sent apart.
func sqe(op uint8, nsid uint32, cdw map[int]uint32, n int, inCapsule bool) []byte {
	b := make([]byte, sqeSize)
	b[0] = op
	b[1] = 1 << 6 // SGLs
	binary.LittleEndian.PutUint32(b[4:], nsid)
	for i, v := range cdw {
		binary.LittleEndian.PutUint32(b[4*i:], v)
	}
	binary.LittleEndian.PutUint32(b[32:], uint32(n))
	b[39] = sglTransport
	if inCapsule {
		b[39] = sglInCapsule
	}
	return b
}

// send sends a command, with data in its capsule, and returns its id.
func (h *host) send(cmd []byte, data []byte) uint16 {
	h.t.Helper()
	h.cid++
	binary.LittleEndian.PutUint16(cmd[2:], h.cid)
	p, head := newPDU(pduCapsuleCmd, 0, hlenCmd, len(data), 4, h.hdgst, h.ddgst)
	copy(head[8:], cmd)
	p.data = data
	h.write(p)
	return h.cid
}

func (h *host) write(p pdu) {
	h.t.Helper()
	p.seal()
	b := append([]byte(nil), p.head...)
	if len(p.data) > 0 {
		b = append(b, p.data...)
		if p.head[1]&flagDDGST != 0 {
			b = binary.LittleEndian.AppendUint32(b, digest(p.data))
		}
	}
	h.nc.SetWriteDeadline(time.Now().Add(hostWait))
	if _, err := h.nc.Write(b); err != nil {
		h.t.Fatal(err)
	}
}

// recv reads one PDU: its type, header and data.
func (h *host) recv() (uint8, []byte, []byte) {
	h.t.Helper()
	h.nc.SetReadDeadline(time.Now().Add(hostWait))
	var ch [8]byte
	if _, err := io.ReadFull(h.br, ch[:]); err != nil {
		h.t.Fatal(err)
	}
	hd := parseHeader(ch[:])
	head := make([]byte, hd.plen)
	copy(head, ch[:])
	if _, err := io.ReadFull(h.br, head[8:]); err != nil {
		h.t.Fatal(err)
	}
	dg := 0
	if h.hdgst && hd.typ != pduICResp && hd.typ != pduC2HTermReq {
		if hd.flags&flagHDGST == 0 || binary.LittleEndian.Uint32(head[hd.hlen:]) != digest(head[:hd.hlen]) {
			h.t.Fatalf("PDU %#x: header digest missing or wrong", hd.typ)
		}
		dg = digestSize
	}
	var data []byte
	if int(hd.plen) > int(hd.hlen)+dg && hd.typ != pduC2HTermReq {
		data = head[hd.pdo:]
		if h.ddgst {
			if hd.flags&flagDDGST == 0 || binary.LittleEndian.Uint32(data[len(data)-4:]) != digest(data[:len(data)-4]) {
				h.t.Fatalf("PDU %#x: data digest missing or wrong", hd.typ)
			}
			data = data[:len(data)-4]
		}
	}
	return hd.typ, head[:hd.hlen], data
}

// cqe is a completion.
type cqe struct {
	dw0, dw1 uint32
	cid      uint16
	sc, sct  uint8
	dnr      bool
}

func (c cqe) ok() bool { return c.sc == 0 && c.sct == 0 }

// result reads PDUs until a completion: data read with it is appended to
// *got; an R2T is answered with out, in H2CData PDUs of at most chunk.
func (h *host) result(out []byte, got *[]byte) cqe {
	h.t.Helper()
	le := binary.LittleEndian
	for {
		typ, head, data := h.recv()
		switch typ {
		case pduC2HData:
			if got != nil {
				off := int(le.Uint32(head[12:]))
				for len(*got) < off+len(data) {
					*got = append(*got, 0)
				}
				copy((*got)[off:], data)
			}
		case pduR2T:
			cid, ttag, off, n := le.Uint16(head[8:]), le.Uint16(head[10:]), le.Uint32(head[12:]), le.Uint32(head[16:])
			for pos := off; pos < off+n; {
				k := min(off+n-pos, 32<<10)
				flags := uint8(0)
				if pos+k == off+n {
					flags = flagLast
				}
				p, hh := newPDU(pduH2CData, flags, hlenData, int(k), 4, h.hdgst, h.ddgst)
				le.PutUint16(hh[8:], cid)
				le.PutUint16(hh[10:], ttag)
				le.PutUint32(hh[12:], pos)
				le.PutUint32(hh[16:], k)
				p.data = out[pos : pos+k]
				h.write(p)
				pos += k
			}
		case pduCapsuleResp:
			st := le.Uint16(head[22:])
			return cqe{dw0: le.Uint32(head[8:]), dw1: le.Uint32(head[12:]), cid: le.Uint16(head[20:]),
				sc: uint8(st >> 1), sct: uint8(st>>9) & 7, dnr: st&(1<<15) != 0}
		case pduC2HTermReq:
			h.t.Fatalf("the controller ended the connection: status %#x", le.Uint16(head[8:]))
		default:
			h.t.Fatalf("an unexpected PDU %#x", typ)
		}
	}
}

// call sends a command and waits for its completion: out is the data it
// sends, in the capsule if inCapsule, else when asked; what it reads is
// returned.
func (h *host) call(cmd []byte, out []byte, inCapsule bool) (cqe, []byte) {
	h.t.Helper()
	var capsule []byte
	if inCapsule {
		capsule = out
	}
	h.send(cmd, capsule)
	var got []byte
	c := h.result(out, &got)
	return c, got
}

// connect connects the queue qid to subnqn as hostnqn; for an I/O queue,
// to the controller cntlid. It returns the completion.
func (h *host) connect(qid uint16, subnqn, hostnqn string, cntlid uint16, kato time.Duration) cqe {
	h.t.Helper()
	data := make([]byte, 1024)
	binary.LittleEndian.PutUint16(data[16:], cntlid)
	copy(data[256:], subnqn)
	copy(data[512:], hostnqn)
	cmd := sqe(opFabrics, 0, map[int]uint32{12: uint32(kato / time.Millisecond)}, len(data), true)
	cmd[4] = fabricsConnect
	binary.LittleEndian.PutUint16(cmd[42:], qid)
	sqsize := uint16(31) // Linux's: 32 admin entries, 128 of each I/O queue
	if qid > 0 {
		sqsize = queueEntries - 1
	}
	binary.LittleEndian.PutUint16(cmd[44:], sqsize)
	h.qid = qid
	c, _ := h.call(cmd, data, true)
	return c
}

func (h *host) propGet(off uint32) uint64 {
	h.t.Helper()
	cmd := sqe(opFabrics, 0, map[int]uint32{10: 1, 11: off}, 0, false)
	cmd[4] = fabricsPropGet
	c, _ := h.call(cmd, nil, false)
	if !c.ok() {
		h.t.Fatalf("property %#x: %+v", off, c)
	}
	return uint64(c.dw0) | uint64(c.dw1)<<32
}

func (h *host) propSet(off uint32, v uint64) {
	h.t.Helper()
	cmd := sqe(opFabrics, 0, map[int]uint32{11: off}, 0, false)
	cmd[4] = fabricsPropSet
	binary.LittleEndian.PutUint64(cmd[48:], v)
	if c, _ := h.call(cmd, nil, false); !c.ok() {
		h.t.Fatalf("set property %#x: %+v", off, c)
	}
}

// admin4k runs an admin command reading 4 KiB.
func (h *host) admin4k(op uint8, nsid uint32, cdw map[int]uint32) (cqe, []byte) {
	h.t.Helper()
	return h.call(sqe(op, nsid, cdw, 4096, false), nil, false)
}

// rw builds a read or write of n bytes at sector slba.
func rw(op uint8, slba uint64, n int, inCapsule bool, cdw12 uint32) []byte {
	return sqe(op, 1, map[int]uint32{10: uint32(slba), 11: uint32(slba >> 32), 12: uint32(n/4096-1) | cdw12}, n, inCapsule)
}
