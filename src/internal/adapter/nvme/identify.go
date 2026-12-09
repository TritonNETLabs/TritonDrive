package nvme

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// What the controllers tell of themselves: Identify's structures, the log
// pages and the registers.

// DiscoveryNQN is the discovery subsystem's name, the same everywhere.
const DiscoveryNQN = "nqn.2014-08.org.nvmexpress.discovery"

const (
	// version is the NVMe version the controllers follow: 1.3.
	version = 0x00010300
	// queueEntries is how many commands a queue may hold: CAP.MQES + 1.
	queueEntries = 128
	// maxQueues is how many I/O queues a controller grants at most.
	maxQueues = 16
	// mdts is the largest transfer, as a power of two of 4 KiB pages:
	// 1 MiB.
	mdts     = 8
	maxXfer  = 4096 << mdts
	capsule  = 8192 // the most data a command's capsule may hold
	ioccsz   = (sqeSize + capsule) / 16
	aerl     = 3 // up to 4 asynchronous event requests held
	kasUnits = 10
	// maxH2C is the most data the host sends in one H2CData PDU.
	maxH2C = maxXfer
)

// registers' offsets.
const (
	regCAP  = 0x00
	regVS   = 0x08
	regCC   = 0x14
	regCSTS = 0x1c
)

// capRegister: MQES, contiguous queues required, a 7.5 s timeout, the NVM
// command set, 4 KiB pages.
const capRegister = uint64(queueEntries-1) | 1<<16 | 15<<24 | 1<<37

func putString(b []byte, s string) {
	n := copy(b, s)
	for i := n; i < len(b); i++ {
		b[i] = ' '
	}
}

// identifyController is Identify's controller structure (CNS 01h).
func (c *controller) identifyController() []byte {
	b := make([]byte, 4096)
	le := binary.LittleEndian
	serial := "discovery"
	if c.disk != nil {
		serial = fmt.Sprintf("%x", c.disk.UUID[:10])
	}
	putString(b[4:24], serial)
	putString(b[24:64], "TritonDrive disk")
	putString(b[64:72], c.s.cfg.Version)
	b[72] = 6 // recommended arbitration burst
	b[77] = mdts
	le.PutUint16(b[78:], c.id)
	le.PutUint32(b[80:], version)
	// A 128-bit host identifier; keep alive counted from any command.
	le.PutUint32(b[96:], 1|1<<6)
	b[111] = 1 // an I/O controller
	if c.disk == nil {
		b[111] = 2 // a discovery controller
		b[77] = 0
	}
	b[258] = 3    // abort limit, 0-based
	b[259] = aerl // asynchronous event request limit, 0-based
	b[260] = 0x03 // firmware: one slot, read-only
	b[261] = 0x04 // log pages: offsets and long lengths
	le.PutUint16(b[320:], kasUnits)
	b[512] = 0x66 // submission queue entries of 64 bytes
	b[513] = 0x44 // completion queue entries of 16 bytes
	le.PutUint16(b[514:], queueEntries)
	if c.disk != nil {
		le.PutUint32(b[516:], 1)    // one namespace
		le.PutUint16(b[520:], 0x0c) // Dataset Management and Write Zeroes
		b[525] = 0x07               // a write cache; flushing every namespace with one command
	}
	// SGLs, with offsets into the capsule's data.
	le.PutUint32(b[536:], 1|1<<20)
	copy(b[768:1024], c.nqn)
	le.PutUint32(b[1792:], ioccsz)
	le.PutUint32(b[1796:], cqeSize/16)
	b[1803] = 1 // one SGL descriptor per command
	// Power state 0: 25 W, the latencies Linux's own target gives.
	le.PutUint16(b[2048:], 0x9c4)
	le.PutUint32(b[2052:], 0x10)
	le.PutUint32(b[2056:], 0x04)
	return b
}

// identifyNamespace is Identify's namespace structure (CNS 00h) for the
// disk: 4 KiB sectors, deallocated ones reading as zeros.
func (c *controller) identifyNamespace() []byte {
	b := make([]byte, 4096)
	le := binary.LittleEndian
	n := uint64(c.disk.Size / vfs.SectorSize)
	le.PutUint64(b[0:], n)  // size
	le.PutUint64(b[8:], n)  // capacity
	le.PutUint64(b[16:], n) // utilization
	b[33] = 0x09            // deallocated sectors read as zeros; Write Zeroes may deallocate
	copy(b[104:120], c.disk.UUID[:])
	b[128+2] = 12 // format 0: 2^12-byte sectors, no metadata
	return b
}

// namespaceIDs is Identify's namespace identification descriptors (CNS
// 03h): the disk's NGUID and UUID, both its lasting id.
func (c *controller) namespaceIDs() []byte {
	b := make([]byte, 4096)
	b[0], b[1] = 0x02, 16 // NGUID
	copy(b[4:20], c.disk.UUID[:])
	b[20], b[21] = 0x03, 16 // UUID
	copy(b[24:40], c.disk.UUID[:])
	return b
}

// Log page identifiers.
const (
	logError     = 0x01
	logSMART     = 0x02
	logFirmware  = 0x03
	logChangedNS = 0x04
	logDiscovery = 0x70
)

// logPage returns log page lid, or false if the controller has none such.
func (c *controller) logPage(lid uint8, host string, local netip.AddrPort) ([]byte, bool) {
	if c.disk == nil {
		if lid != logDiscovery {
			return nil, false
		}
		return c.s.discoveryLog(c, host, local), true
	}
	switch lid {
	case logError, logChangedNS:
		return make([]byte, 4096), true
	case logSMART:
		b := make([]byte, 512)
		b[1], b[2] = 0x3f, 0x01 // 319 K, a temperature that worries no one
		b[3], b[4] = 100, 10    // all spare left, of a threshold of 10%
		return b, true
	case logFirmware:
		b := make([]byte, 512)
		b[0] = 1
		putString(b[8:16], c.s.cfg.Version)
		return b, true
	}
	return nil, false
}

// discoveryLog is the discovery log page: a record for each disk the
// host may use, at the address it reached this node on.
func (s *Server) discoveryLog(c *controller, host string, local netip.AddrPort) []byte {
	disks, err := s.cfg.Directory.HostDisks(c.ctx, host, c.addr)
	if err != nil {
		s.log.Warn("nvme: listing disks for discovery", "host", host, "err", err)
		disks = nil
	}
	b := make([]byte, 1024*(1+len(disks)))
	le := binary.LittleEndian
	le.PutUint64(b[0:], s.generation.Load())
	le.PutUint64(b[8:], uint64(len(disks)))
	addr := local.Addr().Unmap()
	if s.cfg.Address.IsValid() {
		addr = s.cfg.Address.Unmap()
	}
	family := byte(1)
	if addr.Is6() {
		family = 2
	}
	for i, d := range disks {
		e := b[1024*(i+1):]
		e[0] = 3 // TCP
		e[1] = family
		e[2] = 2                    // an NVM subsystem
		e[3] = 0x02                 // a secure channel is not required
		le.PutUint16(e[4:], 1)      // port id
		le.PutUint16(e[6:], 0xffff) // controllers made as they connect
		le.PutUint16(e[8:], 32)     // admin queue entries at most
		copy(e[32:64], strconv.Itoa(s.port()))
		copy(e[256:512], d.NQN)
		copy(e[512:768], addr.String())
	}
	return b
}

// diskNamed returns the disk of nqn among disks.
func diskNamed(disks []adapter.Disk, nqn string) (adapter.Disk, bool) {
	for _, d := range disks {
		if d.NQN == nqn {
			return d, true
		}
	}
	return adapter.Disk{}, false
}
