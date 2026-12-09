package nfs

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv3"
)

// The port mapper (RFC 1833), on port 111, which NFS clients ask where the
// lock manager and status monitor are (ADR-0030). It answers for this
// server's own services, and takes registrations from programs on the same
// machine -- the container -- as rpcbind does, so a client there can lock
// too. Linux's lock manager registers itself for each transport, IPv4's and
// IPv6's apart, and gives up if one is refused; it registers the lock
// manager's program, as this server has it too. The server's own services
// answer first and are never unregistered; calls back to a client on this
// machine go where it registered (registered).

// Program numbers.
const (
	pmapProg  = 100000
	nfsProg   = 100003
	mountProg = 100005
	nlmProg   = 100021
	nsmProg   = 100024
)

// Transport protocol numbers, as version 2 names them.
const (
	ipTCP = 6
	ipUDP = 17
)

// mapping is one service's port on one transport, named as versions 3 and
// 4 name them: tcp, udp, tcp6, udp6.
type mapping struct {
	prog, vers uint32
	netid      string
	port       uint32
}

type portmap struct {
	own []mapping // this server's services

	mu  sync.Mutex
	reg []mapping // registered by programs on this machine
}

// newPortmap maps this server's services: NFS and MOUNT over TCP on port,
// the lock manager and status monitor over TCP and UDP on it.
func newPortmap(port uint32) *portmap {
	m := &portmap{}
	for _, v := range []uint32{2, 3, 4} {
		m.own = append(m.own, mapping{pmapProg, v, "tcp", 111}, mapping{pmapProg, v, "udp", 111})
	}
	m.own = append(m.own,
		mapping{nfsProg, 3, "tcp", port}, mapping{nfsProg, 4, "tcp", port},
		mapping{mountProg, 1, "tcp", port}, mapping{mountProg, 3, "tcp", port},
		mapping{nlmProg, 4, "tcp", port}, mapping{nlmProg, 4, "udp", port},
		mapping{nsmProg, 1, "tcp", port}, mapping{nsmProg, 1, "udp", port},
	)
	return m
}

// netidOf names a version 2 protocol number's transport.
func netidOf(prot uint32) string { return map[uint32]string{ipTCP: "tcp", ipUDP: "udp"}[prot] }

func protOf(netid string) uint32 { return map[string]uint32{"tcp": ipTCP, "udp": ipUDP}[netid] }

func find(maps []mapping, prog, vers uint32, netid string) uint32 {
	for _, x := range maps {
		if x.prog == prog && x.vers == vers && x.netid == netid {
			return x.port
		}
	}
	return 0
}

// get is a service's port: this server's, or else a registered one's.
func (m *portmap) get(prog, vers uint32, netid string) uint32 {
	if port := find(m.own, prog, vers, netid); port != 0 {
		return port
	}
	return m.registered(prog, vers, netid)
}

// registered is the port a program on this machine registered.
func (m *portmap) registered(prog, vers uint32, netid string) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return find(m.reg, prog, vers, netid)
}

func (m *portmap) set(x mapping) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if x.netid == "" || find(m.reg, x.prog, x.vers, x.netid) != 0 {
		return false
	}
	m.reg = append(m.reg, x)
	return true
}

// unset removes a program version's mappings: one transport's, or with
// netid "" every one's.
func (m *portmap) unset(prog, vers uint32, netid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.reg)
	m.reg = slices.DeleteFunc(m.reg, func(x mapping) bool {
		return x.prog == prog && x.vers == vers && (netid == "" || x.netid == netid)
	})
	return len(m.reg) < n
}

func (m *portmap) all() []mapping {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append(slices.Clone(m.own), m.reg...)
}

// local reports whether a call comes from this machine, the only place
// registrations are taken from.
func local(ctx context.Context) bool {
	a, ok := nfsv3.ClientAddr(ctx)
	return ok && a.IsLoopback()
}

// uaddr is a universal address (RFC 5665): h1.h2.h3.h4.p1.p2, or for IPv6
// the address, then .p1.p2.
func uaddr(a netip.Addr, port uint32) string {
	return fmt.Sprintf("%s.%d.%d", a.Unmap(), port>>8, port&0xff)
}

func parseUaddr(s string) (uint32, bool) {
	i := strings.LastIndexByte(s, '.')
	j := strings.LastIndexByte(s[:max(i, 0)], '.')
	if i < 0 || j < 0 {
		return 0, false
	}
	hi, err1 := strconv.Atoi(s[j+1 : i])
	lo, err2 := strconv.Atoi(s[i+1:])
	if err1 != nil || err2 != nil || hi < 0 || hi > 255 || lo < 0 || lo > 255 {
		return 0, false
	}
	return uint32(hi<<8 | lo), true
}

// serve answers the port mapper's procedures. self is the address the
// caller reached us at, for the addresses versions 3 and 4 give.
func (m *portmap) serve(ctx context.Context, self netip.Addr, prog, vers, proc uint32, args []byte) (uint32, []byte) {
	if prog != pmapProg {
		return rpcProgUnavail, nil
	}
	r, w := &xdrReader{b: args}, &xdrWriter{}
	switch vers {
	case 2:
		switch proc {
		case 0: // NULL
		case 1, 2, 3: // SET, UNSET, GETPORT
			p, v, prot, port := r.u32(), r.u32(), r.u32(), r.u32()
			if r.err != nil {
				return rpcGarbageArgs, nil
			}
			switch proc {
			case 1:
				w.bool(local(ctx) && m.set(mapping{p, v, netidOf(prot), port}))
			case 2: // every transport's, as version 2 has it
				w.bool(local(ctx) && m.unset(p, v, ""))
			default:
				w.u32(m.get(p, v, netidOf(prot)))
			}
		case 4: // DUMP: the transports version 2 can name
			for _, x := range m.all() {
				if prot := protOf(x.netid); prot != 0 {
					w.bool(true)
					w.u32(x.prog)
					w.u32(x.vers)
					w.u32(prot)
					w.u32(x.port)
				}
			}
			w.bool(false)
		default:
			return rpcProcUnavail, nil
		}
	case 3, 4:
		switch proc {
		case 0: // NULL
		case 1, 2, 3, 9: // SET, UNSET, GETADDR, and version 4's GETVERSADDR
			p, v, netid, addr := r.u32(), r.u32(), r.str(64), r.str(256)
			r.str(256) // owner
			if r.err != nil {
				return rpcGarbageArgs, nil
			}
			switch proc {
			case 1:
				port, ok := parseUaddr(addr)
				w.bool(local(ctx) && ok && m.set(mapping{p, v, netid, port}))
			case 2:
				w.bool(local(ctx) && m.unset(p, v, netid))
			default:
				if port := m.get(p, v, netid); port != 0 {
					w.str(uaddr(self, port))
				} else {
					w.str("")
				}
			}
		case 4: // DUMP
			for _, x := range m.all() {
				w.bool(true)
				w.u32(x.prog)
				w.u32(x.vers)
				w.str(x.netid)
				w.str(uaddr(self, x.port))
				w.str("superuser")
			}
			w.bool(false)
		default:
			return rpcProcUnavail, nil
		}
	default:
		return rpcProgMismatch, mismatch(2, 4)
	}
	return rpcSuccess, w.b
}
