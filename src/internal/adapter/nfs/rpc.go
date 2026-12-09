package nfs

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv3"
)

// A small ONC RPC layer (RFC 5531) for the services NFS locking needs
// besides NFS itself (ADR-0030): the port mapper on port 111, the lock
// manager and status monitor over UDP, and calls back to clients. Over
// TCP on the NFS port the NFS server's own connections carry the lock
// manager and status monitor (nfsv3.Server.Programs).

// accept_stat values.
const (
	rpcSuccess      = 0
	rpcProgUnavail  = 1
	rpcProgMismatch = 2
	rpcProcUnavail  = 3
	rpcGarbageArgs  = 4
	rpcSystemErr    = 5
)

// ---- XDR (RFC 4506) ------------------------------------------------------------------

type xdrWriter struct{ b []byte }

func (w *xdrWriter) u32(v uint32) { w.b = binary.BigEndian.AppendUint32(w.b, v) }
func (w *xdrWriter) i32(v int32)  { w.u32(uint32(v)) }
func (w *xdrWriter) u64(v uint64) { w.b = binary.BigEndian.AppendUint64(w.b, v) }
func (w *xdrWriter) bool(v bool) {
	if v {
		w.u32(1)
	} else {
		w.u32(0)
	}
}
func (w *xdrWriter) opaque(b []byte) {
	w.u32(uint32(len(b)))
	w.b = append(w.b, b...)
	w.b = append(w.b, make([]byte, (4-len(b)%4)%4)...)
}
func (w *xdrWriter) str(s string) { w.opaque([]byte(s)) }

// xdrReader reads XDR; the first failure sticks, and reads after it give
// zeros.
type xdrReader struct {
	b   []byte
	err error
}

var errXDR = errors.New("malformed XDR")

func (r *xdrReader) take(n int) []byte {
	if r.err != nil || n < 0 || len(r.b) < n {
		r.err = errXDR
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *xdrReader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}
func (r *xdrReader) i32() int32 { return int32(r.u32()) }
func (r *xdrReader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}
func (r *xdrReader) bool() bool { return r.u32() != 0 }

// opaque reads variable-length opaque data of at most max bytes.
func (r *xdrReader) opaque(max int) []byte {
	n := r.u32()
	if r.err == nil && n > uint32(max) {
		r.err = errXDR
	}
	b := r.take(int(n))
	r.take(int((4 - n%4) % 4))
	return append([]byte(nil), b...)
}
func (r *xdrReader) str(max int) string { return string(r.opaque(max)) }

// ---- Calls and replies ----------------------------------------------------------------

// rpcCall is a call to one of our programs.
type rpcCall struct {
	xid, prog, vers, proc uint32
	args                  []byte
}

// errNotCall means a message that is not a call: a reply, or garbage.
var errNotCall = errors.New("not an RPC call")

// parseCall reads a call message; a call of another RPC version gets
// mismatch, the reply to send.
func parseCall(msg []byte) (c rpcCall, mismatch []byte, err error) {
	r := &xdrReader{b: msg}
	c.xid = r.u32()
	if r.u32() != 0 || r.err != nil {
		return c, nil, errNotCall
	}
	if vers := r.u32(); vers != 2 {
		w := &xdrWriter{}
		w.u32(c.xid)
		w.u32(1) // REPLY
		w.u32(1) // MSG_DENIED
		w.u32(0) // RPC_MISMATCH
		w.u32(2)
		w.u32(2)
		return c, w.b, nil
	}
	c.prog, c.vers, c.proc = r.u32(), r.u32(), r.u32()
	r.u32()
	r.opaque(400) // credential
	r.u32()
	r.opaque(400) // verifier
	if r.err != nil {
		return c, nil, errNotCall
	}
	c.args = r.b
	return c, nil, nil
}

// acceptedReply is a reply to a call, with its accept_stat and body.
func acceptedReply(xid, stat uint32, body []byte) []byte {
	w := &xdrWriter{}
	w.u32(xid)
	w.u32(1) // REPLY
	w.u32(0) // MSG_ACCEPTED
	w.u32(0) // AUTH_NULL verifier
	w.u32(0)
	w.u32(stat)
	w.b = append(w.b, body...)
	return w.b
}

// mismatch is the body of a PROG_MISMATCH reply.
func mismatch(low, high uint32) []byte {
	w := &xdrWriter{}
	w.u32(low)
	w.u32(high)
	return w.b
}

// dispatcher answers calls to the programs it serves.
type dispatcher func(ctx context.Context, prog, vers, proc uint32, args []byte) (stat uint32, reply []byte)

// answer runs a call through d and returns the reply, or nil for none.
func answer(ctx context.Context, d dispatcher, msg []byte) []byte {
	c, mis, err := parseCall(msg)
	switch {
	case err != nil:
		return nil
	case mis != nil:
		return mis
	}
	stat, body := d(ctx, c.prog, c.vers, c.proc, c.args)
	return acceptedReply(c.xid, stat, body)
}

// withClient is ctx for a request from addr to self, as the NFS server's
// own connections make them.
func withClient(ctx context.Context, addr, self net.Addr) context.Context {
	ctx = context.WithValue(ctx, selfKey{}, self)
	if ap, err := netip.ParseAddrPort(addr.String()); err == nil {
		return nfsv3.WithClient(ctx, ap.Addr().Unmap())
	}
	return ctx
}

type selfKey struct{}

// selfOf is the address a request reached us at; the unspecified address
// when unknown, as for UDP.
func selfOf(ctx context.Context) netip.Addr {
	if a, ok := ctx.Value(selfKey{}).(net.Addr); ok {
		if ap, err := netip.ParseAddrPort(a.String()); err == nil {
			return ap.Addr().Unmap()
		}
	}
	return netip.IPv4Unspecified()
}

// maxRecord bounds the calls these services take.
const maxRecord = 64 << 10

// readRecord reads one record-marked message (RFC 5531, section 11).
func readRecord(r *bufio.Reader) ([]byte, error) {
	var msg []byte
	for {
		var h [4]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return nil, err
		}
		n := binary.BigEndian.Uint32(h[:])
		last, size := n&(1<<31) != 0, int(n&^(1<<31))
		if len(msg)+size > maxRecord {
			return nil, fmt.Errorf("rpc: record of more than %d bytes", maxRecord)
		}
		frag := make([]byte, size)
		if _, err := io.ReadFull(r, frag); err != nil {
			return nil, err
		}
		msg = append(msg, frag...)
		if last {
			return msg, nil
		}
	}
}

func writeRecord(w io.Writer, msg []byte) error {
	var h [4]byte
	binary.BigEndian.PutUint32(h[:], uint32(len(msg))|1<<31)
	_, err := w.Write(append(h[:], msg...))
	return err
}

// serveTCP answers calls on every connection l accepts, until ctx ends.
func serveTCP(ctx context.Context, l net.Listener, d dispatcher) error {
	go func() {
		<-ctx.Done()
		l.Close()
	}()
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return err
		}
		go func() {
			defer c.Close()
			cctx := withClient(ctx, c.RemoteAddr(), c.LocalAddr())
			stop := context.AfterFunc(ctx, func() { c.Close() })
			defer stop()
			r := bufio.NewReader(c)
			for {
				msg, err := readRecord(r)
				if err != nil {
					return
				}
				if reply := answer(cctx, d, msg); reply != nil {
					if err := writeRecord(c, reply); err != nil {
						return
					}
				}
			}
		}()
	}
}

// serveUDP answers calls on pc, until ctx ends.
func serveUDP(ctx context.Context, pc net.PacketConn, d dispatcher) error {
	go func() {
		<-ctx.Done()
		pc.Close()
	}()
	buf := make([]byte, maxRecord)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		msg := append([]byte(nil), buf[:n]...)
		go func() {
			if reply := answer(withClient(ctx, from, pc.LocalAddr()), d, msg); reply != nil {
				pc.WriteTo(reply, from)
			}
		}()
	}
}

// ---- Calling clients -------------------------------------------------------------------

// rpcTimeout bounds a call to a client.
const rpcTimeout = 5 * time.Second

// encodeCall is a call message, with an AUTH_UNIX credential as root of a
// host named tritondrive.
func encodeCall(xid, prog, vers, proc uint32, args []byte) []byte {
	w := &xdrWriter{}
	w.u32(xid)
	w.u32(0) // CALL
	w.u32(2)
	w.u32(prog)
	w.u32(vers)
	w.u32(proc)
	cred := &xdrWriter{}
	cred.u32(uint32(time.Now().Unix()))
	cred.str("tritondrive")
	cred.u32(0) // uid
	cred.u32(0) // gid
	cred.u32(0) // no other groups
	w.u32(1)    // AUTH_UNIX
	w.opaque(cred.b)
	w.u32(0) // AUTH_NULL verifier
	w.u32(0)
	return append(w.b, args...)
}

// callTCP calls a procedure over TCP at addr, with an AUTH_UNIX credential
// as root of a host named tritondrive, and returns the reply's body.
func callTCP(ctx context.Context, addr netip.AddrPort, prog, vers, proc uint32, args []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	}
	xid := uint32(time.Now().UnixNano())
	if err := writeRecord(c, encodeCall(xid, prog, vers, proc, args)); err != nil {
		return nil, err
	}
	r := bufio.NewReader(c)
	for {
		msg, err := readRecord(r)
		if err != nil {
			return nil, err
		}
		x := &xdrReader{b: msg}
		if x.u32() != xid || x.u32() != 1 {
			continue // not ours
		}
		if x.u32() != 0 {
			return nil, errors.New("rpc: call denied")
		}
		x.u32()
		x.opaque(400) // verifier
		if stat := x.u32(); stat != rpcSuccess || x.err != nil {
			return nil, fmt.Errorf("rpc: call not accepted (%d)", stat)
		}
		return x.b, nil
	}
}
