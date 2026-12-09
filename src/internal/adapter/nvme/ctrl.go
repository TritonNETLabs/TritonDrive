package nvme

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// A controller is one host's association with a disk, or with discovery:
// its admin queue and I/O queues. A disk has one at a time (ADR-0056):
// another host is refused while it lasts, and the same host connecting
// anew replaces it, once its commands have ended. It ends when its admin
// queue's connection does, when its keep-alive runs out, or when the disk
// is deleted or its host loses access; its disk is then closed, which
// commits what it buffered.
type controller struct {
	s     *Server
	id    uint16
	host  string // the host's NQN
	addr  netip.Addr
	disk  *adapter.Disk // nil for discovery
	nqn   string        // the subsystem's
	vd    *vfs.Disk
	since time.Time
	ctx   context.Context // ends with the controller
	stop  context.CancelFunc

	mu       sync.Mutex
	kato     time.Duration
	cc, csts uint32
	queues   map[uint16]*conn
	nq       int // I/O queues granted
	aers     int // asynchronous event requests held
	aenCfg   uint32
	wce      bool // the write cache is on: writes wait for no flush
	ended    bool

	seen atomic.Int64  // when the host last sent a command, in Unix nanoseconds
	done chan struct{} // closed once the controller has ended
	end  sync.Once
}

// touch records that the host is alive: any command counts (TBKAS).
func (c *controller) touch() { c.seen.Store(time.Now().UnixNano()) }

// detach takes a connection's queue off the controller: the admin
// queue's ends it.
func (c *controller) detach(q *conn) {
	c.mu.Lock()
	if c.queues[q.qid] == q {
		delete(c.queues, q.qid)
	}
	c.mu.Unlock()
	if q.qid == 0 {
		c.finish("the host disconnected")
	}
}

// finish ends the controller: its connections close, their commands end,
// and its disk is closed. Later calls wait for the first.
func (c *controller) finish(why string) {
	c.end.Do(func() {
		c.mu.Lock()
		c.ended = true
		qs := make([]*conn, 0, len(c.queues))
		for _, q := range c.queues {
			qs = append(qs, q)
		}
		c.mu.Unlock()
		c.stop()
		for _, q := range qs {
			q.close()
		}
		for _, q := range qs {
			q.wg.Wait()
		}
		if c.vd != nil {
			if err := c.vd.Close(context.WithoutCancel(c.s.ctx)); err != nil {
				c.s.log.Warn("nvme: closing a disk", "disk", c.disk.Name, "err", err)
			}
		}
		c.s.forget(c)
		if c.disk != nil {
			c.s.log.Info("nvme: machine disconnected", "disk", c.disk.Name, "host", c.host, "addr", c.addr, "why", why)
		}
		close(c.done)
	})
	<-c.done
}

// admin handles a command of the admin queue, or a Fabrics command of any
// queue, in order.
func (q *conn) admin(cmd command) {
	if cmd.opcode() == opFabrics {
		q.fabrics(cmd)
		return
	}
	c := q.ctrl
	switch cmd.opcode() {
	case opIdentify:
		q.identify(cmd)
	case opGetLogPage:
		q.getLogPage(cmd)
	case opSetFeatures:
		q.setFeatures(cmd)
	case opGetFeatures:
		q.getFeatures(cmd)
	case opKeepAlive:
		q.complete(cmd, stOK, 0, 0)
	case opAbort:
		q.complete(cmd, stOK, 1, 0) // not aborted: commands end soon enough
	case opAsyncEvent:
		// Held: no events are told yet. They end with the controller.
		c.mu.Lock()
		over := c.aers > aerl
		if !over {
			c.aers++
		}
		c.mu.Unlock()
		if over {
			q.complete(cmd, stAERLimit, 0, 0)
		}
	default:
		q.complete(cmd, stInvalidOpcode, 0, 0)
	}
}

func (q *conn) identify(cmd command) {
	c := q.ctrl
	cns := uint8(cmd.cdw(10))
	switch {
	case cns == 0x01:
		q.reply(cmd, c.identifyController())
	case c.disk == nil:
		q.complete(cmd, stInvalidField, 0, 0)
	case cns == 0x00 || cns == 0x03:
		if cmd.nsid() != 1 {
			q.complete(cmd, stInvalidNS, 0, 0)
			return
		}
		if cns == 0x00 {
			q.reply(cmd, c.identifyNamespace())
		} else {
			q.reply(cmd, c.namespaceIDs())
		}
	case cns == 0x02:
		b := make([]byte, 4096)
		if cmd.nsid() < 1 {
			binary.LittleEndian.PutUint32(b, 1)
		}
		q.reply(cmd, b)
	default:
		q.complete(cmd, stInvalidField, 0, 0)
	}
}

func (q *conn) getLogPage(cmd command) {
	lid := uint8(cmd.cdw(10))
	numd := uint64(cmd.cdw(11)&0xffff)<<16 | uint64(cmd.cdw(10)>>16)
	n := (numd + 1) * 4
	off := uint64(cmd.cdw(13))<<32 | uint64(cmd.cdw(12))
	page, ok := q.ctrl.logPage(lid, q.ctrl.host, q.local)
	switch {
	case !ok:
		q.complete(cmd, stInvalidField, 0, 0)
		return
	case off%4 != 0 || n > maxXfer || uint64(cmd.sglLen()) < n:
		q.complete(cmd, stInvalidField, 0, 0)
		return
	}
	out := make([]byte, n)
	if off < uint64(len(page)) {
		copy(out, page[off:])
	}
	q.reply(cmd, out)
}

// Features.
const (
	featArbitration = 0x01
	featPower       = 0x02
	featTemperature = 0x04
	featErrRecovery = 0x05
	featWriteCache  = 0x06
	featQueues      = 0x07
	featCoalescing  = 0x08
	featAsyncEvent  = 0x0b
	featKeepAlive   = 0x0f
)

func (q *conn) setFeatures(cmd command) {
	c := q.ctrl
	v := cmd.cdw(11)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch fid := uint8(cmd.cdw(10)); fid {
	case featQueues:
		if v&0xffff == 0xffff || v>>16 == 0xffff {
			q.complete(cmd, stInvalidField, 0, 0)
			return
		}
		if c.nq == 0 {
			c.nq = min(int(v&0xffff)+1, int(v>>16)+1, maxQueues)
		}
		n := uint32(c.nq - 1)
		q.complete(cmd, stOK, n|n<<16, 0)
	case featAsyncEvent:
		c.aenCfg = v
		q.complete(cmd, stOK, 0, 0)
	case featKeepAlive:
		c.kato = time.Duration(v) * time.Millisecond
		q.complete(cmd, stOK, 0, 0)
	case featWriteCache:
		c.wce = v&1 != 0
		q.complete(cmd, stOK, 0, 0)
	case featArbitration, featPower, featTemperature, featErrRecovery, featCoalescing:
		q.complete(cmd, stOK, 0, 0)
	default:
		q.complete(cmd, stInvalidField, 0, 0)
	}
}

func (q *conn) getFeatures(cmd command) {
	c := q.ctrl
	c.mu.Lock()
	defer c.mu.Unlock()
	switch fid := uint8(cmd.cdw(10)); fid {
	case featQueues:
		n := uint32(max(c.nq, 1) - 1)
		q.complete(cmd, stOK, n|n<<16, 0)
	case featAsyncEvent:
		q.complete(cmd, stOK, c.aenCfg, 0)
	case featKeepAlive:
		q.complete(cmd, stOK, uint32(c.kato/time.Millisecond), 0)
	case featWriteCache:
		var on uint32
		if c.wce {
			on = 1
		}
		q.complete(cmd, stOK, on, 0)
	case featTemperature:
		q.complete(cmd, stOK, 0x157, 0) // 343 K
	case featArbitration, featPower, featErrRecovery, featCoalescing:
		q.complete(cmd, stOK, 0, 0)
	default:
		q.complete(cmd, stInvalidField, 0, 0)
	}
}

// fabrics handles Connect, and the properties: the controller's
// registers.
func (q *conn) fabrics(cmd command) {
	switch cmd.fctype() {
	case fabricsConnect:
		if q.ctrl != nil {
			q.complete(cmd, stSequence, 0, 0)
			return
		}
		q.connect(cmd)
	case fabricsPropGet:
		if q.qid != 0 {
			q.complete(cmd, stInvalidField, 0, 0)
			return
		}
		v, ok := q.ctrl.property(cmd.cdw(11))
		if !ok {
			q.complete(cmd, stInvalidField, 0, 0)
			return
		}
		q.complete(cmd, stOK, uint32(v), uint32(v>>32))
	case fabricsPropSet:
		if q.qid != 0 || !q.ctrl.setProperty(cmd.cdw(11), cmd.u64(48)) {
			q.complete(cmd, stInvalidField, 0, 0)
			return
		}
		q.complete(cmd, stOK, 0, 0)
	case fabricsDisconn:
		q.complete(cmd, stOK, 0, 0)
	default:
		q.complete(cmd, stInvalidOpcode, 0, 0)
	}
}

func (c *controller) property(off uint32) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch off {
	case regCAP:
		return capRegister, true
	case regVS:
		return version, true
	case regCC:
		return uint64(c.cc), true
	case regCSTS:
		return uint64(c.csts), true
	}
	return 0, false
}

// setProperty writes a register: enabling the controller makes it ready
// at once; disabling or shutting it down flushes its disk first, in the
// background, while the host watches CSTS.
func (c *controller) setProperty(off uint32, v uint64) bool {
	if off != regCC {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.cc
	c.cc = uint32(v)
	en, shn := c.cc&1 != 0, (c.cc>>14)&3
	switch {
	case shn != 0 && (was>>14)&3 == 0:
		c.csts = c.csts&^(3<<2) | 1<<2 // shutting down
		go c.flushThen(func() { c.csts = c.csts&^(3<<2) | 2<<2 })
	case en && was&1 == 0:
		c.csts |= 1
	case !en && was&1 != 0:
		go c.flushThen(func() { c.csts &^= 1 | 3<<2 })
	}
	return true
}

// flushThen flushes the disk, then calls fn holding c.mu.
func (c *controller) flushThen(fn func()) {
	if c.vd != nil {
		if err := c.vd.Flush(c.ctx); err != nil && !errors.Is(err, context.Canceled) {
			c.s.log.Warn("nvme: flushing a disk", "disk", c.disk.Name, "err", err)
		}
	}
	c.mu.Lock()
	fn()
	c.mu.Unlock()
}

// connect handles Connect: on the admin queue it makes a controller, on an
// I/O queue it joins the host's.
func (q *conn) connect(cmd command) {
	if len(cmd.data) < 1024 {
		q.complete(cmd, stSGLLength, 0, 0)
		return
	}
	d := cmd.data
	recfmt, qid, sqsize := cmd.u16(40), cmd.u16(42), int(cmd.u16(44))+1
	kato := time.Duration(cmd.cdw(12)) * time.Millisecond
	cntlid := binary.LittleEndian.Uint16(d[16:])
	subnqn, hostnqn := nqnString(d[256:512]), nqnString(d[512:768])
	invalid := func(attr uint8, off uint16) {
		q.complete(cmd, stConnectParam, uint32(attr)|uint32(off)<<16, 0)
	}
	switch {
	case recfmt != 0:
		q.complete(cmd, specific(0x80)|dnr, 0, 0) // an incompatible format
		return
	case sqsize < 2 || sqsize > queueEntries:
		invalid(0, 44)
		return
	case hostnqn == "":
		invalid(1, 512)
		return
	}
	if qid == 0 {
		c, st, ipo := q.s.admit(q, subnqn, hostnqn, kato, d[:16])
		switch {
		case st == stConnectParam:
			invalid(1, ipo)
			return
		case st != stOK:
			q.complete(cmd, st, 0, 0)
			return
		}
		q.ctrl, q.qid, q.qsize = c, 0, sqsize
		q.nc.SetReadDeadline(time.Time{})
		q.complete(cmd, stOK, uint32(c.id), 0)
		return
	}
	c := q.s.controller(cntlid)
	switch {
	case c == nil || c.host != hostnqn || c.nqn != subnqn:
		invalid(1, 16)
		return
	case c.disk == nil:
		invalid(0, 42)
		return
	}
	c.mu.Lock()
	switch {
	case c.ended:
		c.mu.Unlock()
		invalid(1, 16)
		return
	case int(qid) > c.nq || c.queues[qid] != nil:
		c.mu.Unlock()
		invalid(0, 42)
		return
	}
	c.queues[qid] = q
	c.mu.Unlock()
	q.ctrl, q.qid, q.qsize = c, qid, sqsize
	q.nc.SetReadDeadline(time.Time{})
	q.complete(cmd, stOK, uint32(c.id), 0)
}

// nqnString reads an NQN, padded with NULs.
func nqnString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(bytes.TrimSpace(b))
}
