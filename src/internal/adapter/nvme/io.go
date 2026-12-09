package nvme

import (
	"encoding/binary"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// io handles an I/O queue's command, on its own goroutine.
func (q *conn) io(cmd command) {
	c := q.ctrl
	op := ""
	var st status
	var n int64
	defer func() {
		if op != "" {
			outcome := adapter.OutcomeOK
			if st != stOK {
				outcome = adapter.OutcomeError
			}
			c.s.observe.ShareRequest(c.disk.Name, "nvme", op, outcome)
			if n > 0 && st == stOK {
				dir := "in"
				if op == "read" {
					dir = "out"
				}
				c.s.observe.ShareBytes(c.disk.Name, "nvme", dir, n)
			}
		}
	}()
	if ns := cmd.nsid(); ns != 1 && !(cmd.opcode() == opFlush && ns == 0xffffffff) {
		st = stInvalidNS
		q.complete(cmd, st, 0, 0)
		return
	}
	switch cmd.opcode() {
	case opRead, opWrite, opWriteZeroes:
		slba := cmd.u64(40)
		nlb := uint64(cmd.cdw(12)&0xffff) + 1
		off, size := int64(slba)*vfs.SectorSize, int64(nlb)*vfs.SectorSize
		switch {
		case !c.inRange(slba, nlb):
			st = stLBARange
		case cmd.opcode() != opWriteZeroes && size > maxXfer:
			st = stInvalidField
		case cmd.opcode() != opWriteZeroes && int64(cmd.sglLen()) != size:
			st = stSGLLength
		}
		if st != stOK {
			q.complete(cmd, st, 0, 0)
			return
		}
		switch cmd.opcode() {
		case opRead:
			op, n = "read", size
			buf := make([]byte, size)
			if st = ioStatus(c.vd.ReadAt(q.ctx, buf, off), false); st == stOK {
				q.sendData(cmd, buf)
			}
		case opWrite:
			op, n = "write", size
			fua := cmd.cdw(12)&(1<<30) != 0 || !c.writeCache()
			st = ioStatus(c.vd.WriteAt(q.ctx, cmd.data, off, fua), true)
		case opWriteZeroes:
			op = "zero"
			st = ioStatus(c.vd.Zero(q.ctx, off, size), true)
		}
	case opFlush:
		op = "flush"
		st = ioStatus(c.vd.Flush(q.ctx), true)
	case opDSM:
		op = "trim"
		st = q.dsm(cmd)
	default:
		st = stInvalidOpcode
	}
	q.complete(cmd, st, 0, 0)
}

// inRange reports whether nlb sectors from slba lie within the disk.
func (c *controller) inRange(slba, nlb uint64) bool {
	end := slba + nlb
	return end >= slba && end <= uint64(c.disk.Size/vfs.SectorSize)
}

// writeCache reports whether the host keeps the write cache on: off, each
// write is durable before it is answered.
func (c *controller) writeCache() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wce
}

// dsm handles Dataset Management: ranges to deallocate are zeroed,
// giving back their space; its other hints are ignored.
func (q *conn) dsm(cmd command) status {
	c := q.ctrl
	nr := int(cmd.cdw(10)&0xff) + 1
	if len(cmd.data) < nr*16 {
		return stSGLLength
	}
	if cmd.cdw(11)&(1<<2) == 0 {
		return stOK
	}
	le := binary.LittleEndian
	for i := range nr {
		r := cmd.data[i*16:]
		nlb, slba := uint64(le.Uint32(r[4:])), le.Uint64(r[8:])
		if !c.inRange(slba, nlb) {
			return stLBARange
		}
		if nlb == 0 {
			continue
		}
		if st := ioStatus(c.vd.Zero(q.ctx, int64(slba)*vfs.SectorSize, int64(nlb)*vfs.SectorSize), true); st != stOK {
			return st
		}
	}
	return stOK
}
