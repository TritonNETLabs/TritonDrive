package nvme

import (
	"encoding/binary"
	"errors"
	"io/fs"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Commands and completions (NVM Express Base Specification 2.0, and its
// Fabrics part for Connect and the properties).

const (
	sqeSize = 64
	cqeSize = 16
)

// Admin command opcodes.
const (
	opGetLogPage   = 0x02
	opIdentify     = 0x06
	opAbort        = 0x08
	opSetFeatures  = 0x09
	opGetFeatures  = 0x0a
	opAsyncEvent   = 0x0c
	opKeepAlive    = 0x18
	opFabrics      = 0x7f
	fabricsPropSet = 0x00
	fabricsConnect = 0x01
	fabricsPropGet = 0x04
	fabricsDisconn = 0x08
)

// I/O command opcodes (the NVM command set).
const (
	opFlush       = 0x00
	opWrite       = 0x01
	opRead        = 0x02
	opWriteZeroes = 0x08
	opDSM         = 0x09
)

// SGL descriptor types, as NVMe/TCP uses them.
const (
	sglInCapsule = 0x01 // a data block at an offset into the capsule's data
	sglTransport = 0x5a // data sent in H2CData PDUs, or read in C2HData
)

// command is a submission queue entry, and its data from the host.
type command struct {
	raw  []byte // the 64 bytes
	data []byte // what the host sent with it; nil for none
}

func (c command) opcode() uint8      { return c.raw[0] }
func (c command) fused() bool        { return c.raw[1]&0x03 != 0 }
func (c command) cid() uint16        { return binary.LittleEndian.Uint16(c.raw[2:]) }
func (c command) nsid() uint32       { return binary.LittleEndian.Uint32(c.raw[4:]) }
func (c command) fctype() uint8      { return c.raw[4] }
func (c command) sglAddr() uint64    { return binary.LittleEndian.Uint64(c.raw[24:]) }
func (c command) sglLen() uint32     { return binary.LittleEndian.Uint32(c.raw[32:]) }
func (c command) sglType() uint8     { return c.raw[39] }
func (c command) cdw(n int) uint32   { return binary.LittleEndian.Uint32(c.raw[4*n:]) }
func (c command) u16(off int) uint16 { return binary.LittleEndian.Uint16(c.raw[off:]) }
func (c command) u64(off int) uint64 { return binary.LittleEndian.Uint64(c.raw[off:]) }

// hostData reports whether the command carries data from the host, and so
// may have it in the capsule or ask for it with an R2T.
func (c command) hostData(admin bool) bool {
	switch {
	case c.opcode() == opFabrics:
		return c.fctype() == fabricsConnect
	case admin:
		return false
	}
	return c.opcode() == opWrite || c.opcode() == opDSM
}

// status is a completion's status: its type (SCT) and code (SC), and
// whether the host should not retry (DNR).
type status uint16

const dnr status = 1 << 15

func generic(sc uint8) status  { return status(sc) }
func specific(sc uint8) status { return 1<<8 | status(sc) }
func media(sc uint8) status    { return 2<<8 | status(sc) }

// Statuses.
var (
	stOK             = generic(0x00)
	stInvalidOpcode  = generic(0x01) | dnr
	stInvalidField   = generic(0x02) | dnr
	stInternal       = generic(0x06)
	stAborted        = generic(0x07)
	stInvalidNS      = generic(0x0b) | dnr
	stSequence       = generic(0x0c) | dnr
	stSGLLength      = generic(0x0f) | dnr
	stSGLType        = generic(0x11) | dnr
	stLBARange       = generic(0x80) | dnr
	stCapacity       = generic(0x81) | dnr
	stNotReady       = generic(0x82)
	stAERLimit       = specific(0x05) | dnr
	stConnectBusy    = specific(0x81)
	stConnectParam   = specific(0x82) | dnr
	stConnectHost    = specific(0x84) | dnr
	stWriteFault     = media(0x80)
	stUnrecoveredRd  = media(0x81) | dnr
	stInvalidQueueID = specific(0x01) | dnr
)

// field returns the completion's status field: bit 0, the phase tag, is
// unused over fabrics.
func (s status) field() uint16 {
	sct, sc := uint16(s>>8)&0x7, uint16(s&0xff)
	f := sc<<1 | sct<<9
	if s&dnr != 0 {
		f |= 1 << 15
	}
	return f
}

// ioStatus maps a disk's error to a status: a locked volume is not ready,
// and the host tries again; a full one is out of capacity.
func ioStatus(err error, write bool) status {
	switch {
	case err == nil:
		return stOK
	case errors.Is(err, vfs.ErrVolumeLocked):
		return stNotReady
	case errors.Is(err, vfs.ErrNoSpace):
		return stCapacity
	case errors.Is(err, fs.ErrInvalid):
		return stLBARange
	case errors.Is(err, fs.ErrClosed):
		return stAborted
	case write:
		return stWriteFault
	}
	return stUnrecoveredRd
}
