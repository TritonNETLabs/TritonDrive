package nvme

import (
	"encoding/binary"
	"hash/crc32"
)

// The NVMe/TCP transport (NVM Express TCP Transport Specification 1.0):
// every message is a PDU of an 8-byte common header, a header of its own
// type, then perhaps data, each followed by a CRC32C digest when the host
// asked for them.

// PDU types.
const (
	pduICReq       = 0x00
	pduICResp      = 0x01
	pduH2CTermReq  = 0x02
	pduC2HTermReq  = 0x03
	pduCapsuleCmd  = 0x04
	pduCapsuleResp = 0x05
	pduH2CData     = 0x06
	pduC2HData     = 0x07
	pduR2T         = 0x09
)

// Common header flags.
const (
	flagHDGST   = 0x01 // a header digest follows the header
	flagDDGST   = 0x02 // a data digest follows the data
	flagLast    = 0x04 // H2CData, C2HData: the command's last data
	flagSuccess = 0x08 // C2HData: no response follows (never sent here)
)

// Header lengths, common header included.
const (
	hlenIC   = 128
	hlenCmd  = 8 + sqeSize
	hlenResp = 8 + cqeSize
	hlenData = 24 // H2CData, C2HData, R2T, the TermReqs
)

// ICReq's digest bits.
const (
	dgstHeader = 0x01
	dgstData   = 0x02
)

// Fatal error statuses of a C2HTermReq.
const (
	fesInvalidHeader = 0x01 // FEI: the field's byte offset
	fesSequence      = 0x02
	fesHeaderDigest  = 0x03
	fesDataRange     = 0x04
	fesDataLimit     = 0x05
	fesUnsupported   = 0x06 // FEI: the field's byte offset
)

const digestSize = 4

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func digest(b []byte) uint32 { return crc32.Checksum(b, castagnoli) }

// header is a PDU's common header.
type header struct {
	typ, flags, hlen, pdo uint8
	plen                  uint32
}

func parseHeader(b []byte) header {
	return header{typ: b[0], flags: b[1], hlen: b[2], pdo: b[3], plen: binary.LittleEndian.Uint32(b[4:])}
}

// pdu is a PDU to send: its header, digest and padding included, then
// its data, whose digest the writer adds.
type pdu struct {
	head []byte
	data []byte
}

// newPDU lays out a PDU of type typ with a header of hlen bytes and n
// bytes of data, aligned to align, and returns it with its header for the
// caller to fill from byte 8. hdgst adds the header's digest, which the
// writer computes; ddgst counts the data's.
func newPDU(typ, flags uint8, hlen int, n int, align int, hdgst, ddgst bool) (pdu, []byte) {
	hd, pdo := 0, 0
	if hdgst {
		hd = digestSize
		flags |= flagHDGST
	}
	plen := hlen + hd
	if n > 0 {
		pdo = (plen + align - 1) / align * align
		plen = pdo + n
		if ddgst {
			plen += digestSize
			flags |= flagDDGST
		}
	}
	head := make([]byte, max(pdo, hlen+hd))
	head[0], head[1], head[2], head[3] = typ, flags, byte(hlen), byte(pdo)
	binary.LittleEndian.PutUint32(head[4:], uint32(plen))
	return pdu{head: head}, head[:hlen]
}

// seal adds the header's digest, if the header has room for one.
func (p pdu) seal() {
	if p.head[1]&flagHDGST != 0 {
		hlen := int(p.head[2])
		binary.LittleEndian.PutUint32(p.head[hlen:], digest(p.head[:hlen]))
	}
}
