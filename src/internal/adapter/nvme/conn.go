package nvme

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// A connection is one queue of a controller: its admin queue or one of
// its I/O queues, each a TCP connection of its own. Its reader reads PDUs
// in order; its I/O commands run at once, up to the queue's size, each
// answered as it ends (as ADR-0055 has NFS's); a writer sends what they
// answer, one PDU at a time.

var (
	// handshakeTimeout bounds the wait for a new connection's ICReq and
	// Connect.
	handshakeTimeout = 30 * time.Second
	// writeTimeout bounds sending one PDU: a host that stops reading for
	// that long loses the connection.
	writeTimeout = 2 * time.Minute
)

type conn struct {
	s      *Server
	nc     net.Conn
	addr   netip.Addr     // the host's
	local  netip.AddrPort // where it reached this node
	ctx    context.Context
	cancel context.CancelFunc
	br     *bufio.Reader
	out    chan pdu

	hdgst, ddgst bool
	align        int // the host's data alignment: what PDUs sent to it keep

	// Set by Connect, before any other command is read.
	ctrl  *controller
	qid   uint16
	qsize int
	sqhd  atomic.Uint32

	mu       sync.Mutex
	pending  map[uint16]*command // writes waiting for their data, by transfer tag
	running  int                 // commands being handled
	wg       sync.WaitGroup      // commands being handled
	closed   bool
	closeErr sync.Once
}

func (s *Server) newConn(nc net.Conn) *conn {
	ctx, cancel := context.WithCancel(s.ctx)
	c := &conn{s: s, nc: nc, ctx: ctx, cancel: cancel, br: bufio.NewReaderSize(nc, 64<<10),
		out: make(chan pdu, queueEntries*2), pending: map[uint16]*command{}, align: 4}
	if ap, err := netip.ParseAddrPort(nc.RemoteAddr().String()); err == nil {
		c.addr = ap.Addr().Unmap()
	}
	if ap, err := netip.ParseAddrPort(nc.LocalAddr().String()); err == nil {
		c.local = ap
	}
	return c
}

// serve runs the connection until it ends, then detaches it from its
// controller -- ending the controller, if it is its admin queue.
func (c *conn) serve() {
	defer c.finish()
	if err := c.handshake(); err != nil {
		c.s.log.Debug("nvme: handshake", "addr", c.addr, "err", err)
		return
	}
	go c.writer()
	for {
		err := c.next()
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && c.ctx.Err() == nil {
			c.s.log.Debug("nvme: connection", "addr", c.addr, "qid", c.qid, "err", err)
		}
		return
	}
}

// finish closes the connection once its commands end.
func (c *conn) finish() {
	c.close()
	c.wg.Wait()
	if c.ctrl != nil {
		c.ctrl.detach(c)
	}
}

// close ends the connection: commands being handled end with its context.
func (c *conn) close() {
	c.closeErr.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		c.cancel()
		c.nc.Close()
	})
}

// handshake reads the host's ICReq and answers it.
func (c *conn) handshake() error {
	c.nc.SetReadDeadline(time.Now().Add(handshakeTimeout))
	b := make([]byte, hlenIC)
	if _, err := io.ReadFull(c.br, b); err != nil {
		return err
	}
	h := parseHeader(b)
	switch {
	case h.typ != pduICReq:
		return c.terminate(fesSequence, 0, "the first PDU is not an ICReq")
	case h.hlen != hlenIC || h.plen != hlenIC:
		return c.terminate(fesInvalidHeader, 2, "a bad ICReq length")
	case binary.LittleEndian.Uint16(b[8:]) != 0:
		return c.terminate(fesUnsupported, 8, "an unknown PDU format version")
	case b[10] > 31:
		return c.terminate(fesUnsupported, 10, "a bad data alignment")
	}
	c.align = (int(b[10]) + 1) * 4
	c.hdgst, c.ddgst = b[11]&dgstHeader != 0, b[11]&dgstData != 0
	r := make([]byte, hlenIC)
	r[0], r[2] = pduICResp, hlenIC
	binary.LittleEndian.PutUint32(r[4:], hlenIC)
	r[11] = b[11] & (dgstHeader | dgstData)
	binary.LittleEndian.PutUint32(r[12:], maxH2C)
	c.nc.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.nc.Write(r)
	c.nc.SetWriteDeadline(time.Time{})
	return err
}

// terminate sends a C2HTermReq and returns an error saying why.
func (c *conn) terminate(fes uint16, fei uint32, why string) error {
	b := make([]byte, hlenData)
	b[0], b[2] = pduC2HTermReq, hlenData
	binary.LittleEndian.PutUint32(b[4:], hlenData)
	binary.LittleEndian.PutUint16(b[8:], fes)
	binary.LittleEndian.PutUint32(b[10:], fei)
	c.nc.SetWriteDeadline(time.Now().Add(time.Second))
	c.nc.Write(b)
	return fmt.Errorf("nvme: %s", why)
}

// writer sends PDUs as they come, until the connection ends. A PDU that
// can't be sent ends it.
func (c *conn) writer() {
	var dd [digestSize]byte
	for {
		select {
		case <-c.ctx.Done():
			return
		case p := <-c.out:
			p.seal()
			bufs := net.Buffers{p.head}
			if len(p.data) > 0 {
				bufs = append(bufs, p.data)
				if p.head[1]&flagDDGST != 0 {
					binary.LittleEndian.PutUint32(dd[:], digest(p.data))
					bufs = append(bufs, dd[:])
				}
			}
			c.nc.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, err := bufs.WriteTo(c.nc); err != nil {
				c.close()
				return
			}
		}
	}
}

// send queues p for the writer; false if the connection has ended.
func (c *conn) send(p pdu) bool {
	select {
	case c.out <- p:
		return true
	case <-c.ctx.Done():
		return false
	}
}

// next reads and handles one PDU.
func (c *conn) next() error {
	var ch [8]byte
	if _, err := io.ReadFull(c.br, ch[:]); err != nil {
		return err
	}
	h := parseHeader(ch[:])
	var want uint8
	switch h.typ {
	case pduCapsuleCmd:
		want = hlenCmd
	case pduH2CData, pduH2CTermReq:
		want = hlenData
	default:
		return c.terminate(fesInvalidHeader, 0, fmt.Sprintf("an unexpected PDU of type %#x", h.typ))
	}
	if h.hlen != want {
		return c.terminate(fesInvalidHeader, 2, "a bad header length")
	}
	head := make([]byte, int(h.hlen)+digestSize)
	copy(head, ch[:])
	hd := 0
	if h.typ != pduH2CTermReq && c.hdgst {
		if h.flags&flagHDGST == 0 {
			return c.terminate(fesInvalidHeader, 1, "a header without its digest")
		}
		hd = digestSize
	}
	if _, err := io.ReadFull(c.br, head[8:int(h.hlen)+hd]); err != nil {
		return err
	}
	if hd > 0 && binary.LittleEndian.Uint32(head[h.hlen:]) != digest(head[:h.hlen]) {
		return c.terminate(fesHeaderDigest, 0, "a header digest that does not match")
	}
	head = head[:h.hlen]
	n, err := c.dataLength(h, hd)
	if err != nil {
		return err
	}
	switch h.typ {
	case pduH2CTermReq:
		io.CopyN(io.Discard, c.br, int64(h.plen)-int64(h.hlen))
		return io.EOF
	case pduH2CData:
		return c.h2cData(h, head, n)
	}
	cmd := command{raw: head[8:]}
	if n > 0 {
		if n > capsule {
			return c.terminate(fesDataLimit, 0, "too much data in a capsule")
		}
		cmd.data = make([]byte, n)
		if err := c.readData(h, cmd.data); err != nil {
			return err
		}
	}
	return c.capsule(cmd)
}

// dataLength returns how much data follows the header of a PDU, after
// its padding, and checks its offset.
func (c *conn) dataLength(h header, hd int) (int, error) {
	rest := int(h.plen) - int(h.hlen) - hd
	if rest < 0 {
		return 0, c.terminate(fesInvalidHeader, 4, "a PDU shorter than its header")
	}
	if rest == 0 || h.typ == pduH2CTermReq {
		return 0, nil
	}
	if int(h.pdo) < int(h.hlen)+hd || int(h.pdo) > int(h.plen) {
		return 0, c.terminate(fesInvalidHeader, 3, "a bad data offset")
	}
	n := int(h.plen) - int(h.pdo)
	if c.ddgst {
		if h.flags&flagDDGST == 0 {
			return 0, c.terminate(fesInvalidHeader, 1, "data without its digest")
		}
		n -= digestSize
	}
	if n < 0 {
		return 0, c.terminate(fesInvalidHeader, 4, "a bad data length")
	}
	return n, nil
}

// readData reads a PDU's padding, data into dst, and data digest.
func (c *conn) readData(h header, dst []byte) error {
	hd := 0
	if c.hdgst {
		hd = digestSize
	}
	if pad := int(h.pdo) - int(h.hlen) - hd; pad > 0 {
		if _, err := io.CopyN(io.Discard, c.br, int64(pad)); err != nil {
			return err
		}
	}
	if _, err := io.ReadFull(c.br, dst); err != nil {
		return err
	}
	if c.ddgst {
		var d [digestSize]byte
		if _, err := io.ReadFull(c.br, d[:]); err != nil {
			return err
		}
		if binary.LittleEndian.Uint32(d[:]) != digest(dst) {
			// A data digest error fails the command, not the connection,
			// but the command can't be found from here: end both.
			return c.terminate(fesHeaderDigest, 0, "a data digest that does not match")
		}
	}
	return nil
}

// capsule handles a command: at once if it has all its data, else once
// an R2T has fetched it.
func (c *conn) capsule(cmd command) error {
	c.sqhd.Store((c.sqhd.Load() + 1) % uint32(max(c.qsize, 1)))
	if c.ctrl == nil {
		if cmd.opcode() != opFabrics || cmd.fctype() != fabricsConnect {
			c.complete(cmd, stSequence, 0, 0)
			return nil
		}
	}
	if cmd.fused() {
		c.complete(cmd, stInvalidField, 0, 0)
		return nil
	}
	admin := c.ctrl == nil || c.qid == 0
	if cmd.hostData(admin) {
		n := cmd.sglLen()
		switch cmd.sglType() {
		case sglInCapsule:
			off := cmd.sglAddr()
			if off > uint64(len(cmd.data)) || uint64(n) > uint64(len(cmd.data))-off {
				c.complete(cmd, stSGLLength, 0, 0)
				return nil
			}
			cmd.data = cmd.data[off : off+uint64(n)]
		case sglTransport:
			if len(cmd.data) > 0 {
				c.complete(cmd, stSGLType, 0, 0)
				return nil
			}
			if n > maxXfer {
				c.complete(cmd, stInvalidField, 0, 0)
				return nil
			}
			if n > 0 {
				return c.fetch(cmd, n)
			}
		default:
			c.complete(cmd, stSGLType, 0, 0)
			return nil
		}
	}
	c.dispatch(cmd)
	return nil
}

// fetch asks the host for a command's data with an R2T.
func (c *conn) fetch(cmd command, n uint32) error {
	ttag := cmd.cid()
	c.mu.Lock()
	if _, dup := c.pending[ttag]; dup {
		c.mu.Unlock()
		return c.terminate(fesSequence, 0, "a command id in use")
	}
	cmd.data = make([]byte, 0, n)
	cmd.raw = append([]byte(nil), cmd.raw...)
	c.pending[ttag] = &cmd
	c.mu.Unlock()
	p, h := newPDU(pduR2T, 0, hlenData, 0, c.align, c.hdgst, false)
	binary.LittleEndian.PutUint16(h[8:], cmd.cid())
	binary.LittleEndian.PutUint16(h[10:], ttag)
	binary.LittleEndian.PutUint32(h[12:], 0)
	binary.LittleEndian.PutUint32(h[16:], n)
	c.send(p)
	return nil
}

// h2cData reads data for a command waiting for it, and handles the
// command once it has all of it.
func (c *conn) h2cData(h header, head []byte, n int) error {
	le := binary.LittleEndian
	cid, ttag, off, l := le.Uint16(head[8:]), le.Uint16(head[10:]), le.Uint32(head[12:]), le.Uint32(head[16:])
	c.mu.Lock()
	cmd := c.pending[ttag]
	c.mu.Unlock()
	switch {
	case cmd == nil || cmd.cid() != cid:
		return c.terminate(fesInvalidHeader, 10, "data for no transfer")
	case int(l) != n || l > maxH2C:
		return c.terminate(fesDataLimit, 16, "a bad data length")
	case int(off) != len(cmd.data) || uint64(off)+uint64(l) > uint64(cap(cmd.data)):
		return c.terminate(fesDataRange, 12, "data out of order or range")
	}
	cmd.data = cmd.data[:int(off)+n]
	if err := c.readData(h, cmd.data[off:]); err != nil {
		return err
	}
	if len(cmd.data) < cap(cmd.data) {
		return nil
	}
	if h.flags&flagLast == 0 {
		return c.terminate(fesSequence, 1, "the last data without its flag")
	}
	c.mu.Lock()
	delete(c.pending, ttag)
	c.mu.Unlock()
	c.dispatch(*cmd)
	return nil
}

// dispatch handles a command with its data: the admin queue's in order,
// an I/O queue's at once.
func (c *conn) dispatch(cmd command) {
	if c.ctrl != nil {
		c.ctrl.touch()
	}
	if c.ctrl == nil || c.qid == 0 || cmd.opcode() == opFabrics {
		c.admin(cmd)
		return
	}
	c.mu.Lock()
	if c.closed || c.running >= c.qsize {
		c.mu.Unlock()
		// The host keeps no more commands outstanding than the queue
		// holds; one that does is answered, not held.
		c.complete(cmd, stInternal, 0, 0)
		return
	}
	c.running++
	c.wg.Add(1)
	c.mu.Unlock()
	cmd.raw = append([]byte(nil), cmd.raw...)
	go func() {
		defer func() {
			c.mu.Lock()
			c.running--
			c.mu.Unlock()
			c.wg.Done()
		}()
		c.io(cmd)
	}()
}

// complete answers a command.
func (c *conn) complete(cmd command, st status, dw0, dw1 uint32) {
	p, h := newPDU(pduCapsuleResp, 0, hlenResp, 0, c.align, c.hdgst, false)
	le := binary.LittleEndian
	le.PutUint32(h[8:], dw0)
	le.PutUint32(h[12:], dw1)
	le.PutUint16(h[16:], uint16(c.sqhd.Load()))
	le.PutUint16(h[18:], c.qid)
	le.PutUint16(h[20:], cmd.cid())
	le.PutUint16(h[22:], st.field())
	c.send(p)
}

// reply sends data to the host for a command, then its completion. The
// data is cut or padded with zeros to what the host asked for.
func (c *conn) reply(cmd command, data []byte) {
	n := int(cmd.sglLen())
	if cmd.sglType() != sglTransport || n == 0 {
		c.complete(cmd, stSGLType, 0, 0)
		return
	}
	if len(data) < n {
		data = append(data, make([]byte, n-len(data))...)
	}
	c.sendData(cmd, data[:n])
	c.complete(cmd, stOK, 0, 0)
}

// sendData sends data in one C2HData PDU.
func (c *conn) sendData(cmd command, data []byte) {
	p, h := newPDU(pduC2HData, flagLast, hlenData, len(data), c.align, c.hdgst, c.ddgst)
	le := binary.LittleEndian
	le.PutUint16(h[8:], cmd.cid())
	le.PutUint32(h[12:], 0)
	le.PutUint32(h[16:], uint32(len(data)))
	p.data = data
	c.send(p)
}
