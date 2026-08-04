package nfs

import (
	"bufio"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"
)

// The NFS port speaks NFSv3 -- with MOUNT, NLM and NSM -- and NFSv4
// (ADR-0031). A connection's first call says which: one to NFS version 4
// gives the connection to the NFSv4 server for good, anything else to the
// NFSv3 one. Clients keep the versions on connections of their own.

// firstCallWithin is how long a new connection has to make its first call.
const firstCallWithin = 30 * time.Second

// demux is a listener whose Accept returns the NFSv3 connections, handing
// the NFSv4 ones to v4.
type demux struct {
	net.Listener
	v4     func(net.Conn)
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
	err    error
}

func newDemux(l net.Listener, v4 func(net.Conn)) *demux {
	d := &demux{Listener: l, v4: v4, conns: make(chan net.Conn), closed: make(chan struct{})}
	go d.run()
	return d
}

func (d *demux) run() {
	var delay time.Duration
	for {
		c, err := d.Listener.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				delay = min(max(2*delay, 5*time.Millisecond), time.Second)
				time.Sleep(delay)
				continue
			}
			d.once.Do(func() { d.err = err; close(d.closed) })
			return
		}
		delay = 0
		go d.route(c)
	}
}

// route reads a connection's first call's header -- the record mark, the
// xid, the message type, the RPC version, the program and its version --
// and passes the connection on.
func (d *demux) route(c net.Conn) {
	c.SetReadDeadline(time.Now().Add(firstCallWithin))
	br := bufio.NewReader(c)
	hdr, err := br.Peek(24)
	c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}
	pc := &peeked{Conn: c, r: br}
	if binary.BigEndian.Uint32(hdr[8:]) == 0 && binary.BigEndian.Uint32(hdr[16:]) == nfsProg && binary.BigEndian.Uint32(hdr[20:]) == 4 {
		d.v4(pc)
		return
	}
	select {
	case d.conns <- pc:
	case <-d.closed:
		c.Close()
	}
}

// Accept implements net.Listener.
func (d *demux) Accept() (net.Conn, error) {
	select {
	case c := <-d.conns:
		return c, nil
	case <-d.closed:
		return nil, d.err
	}
}

// peeked is a connection whose first bytes were read ahead.
type peeked struct {
	net.Conn
	r *bufio.Reader
}

func (p *peeked) Read(b []byte) (int, error) { return p.r.Read(b) }
