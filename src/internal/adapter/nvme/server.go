// Package nvme serves disks over NVMe/TCP (ADR-0056): a machine such as a
// Linux server connects to a disk with its own NVMe/TCP client and uses it
// as a plain disk. Each disk is an NVM subsystem of one namespace, kept in
// its volume as pieces (vfs.Disk); a discovery controller lists the disks
// each machine may use.
//
// The transport is NVMe/TCP 1.0 without TLS or in-band authentication: a
// disk is reached by machine -- its host NQN and address -- so the
// network it is served on is what protects it.
package nvme

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// Config configures a Server.
type Config struct {
	Directory adapter.DiskDirectory
	Observe   adapter.Observer
	Logger    *slog.Logger
	// Port is the port disks are served on, which discovery tells hosts:
	// 4420 if 0.
	Port int
	// Address is the address discovery tells hosts to connect to; if
	// unset, the one each host reached discovery at. Behind a port
	// mapping, such as Docker's, that is the container's own, which hosts
	// cannot reach.
	Address netip.Addr
	// Version is told as the controllers' firmware revision, at most 8
	// characters of it.
	Version string
}

// Server serves disks and discovery on any number of listeners.
type Server struct {
	cfg     Config
	log     *slog.Logger
	observe adapter.Observer
	ctx     context.Context
	cancel  context.CancelFunc

	mu      sync.Mutex
	ctrls   map[uint16]*controller
	byDisk  map[int64]*controller
	nextID  uint16
	lns     map[net.Listener]bool
	open    map[*conn]bool
	conns   sync.WaitGroup
	closed  bool
	watched sync.Once

	// generation counts changes to the disks, for discovery's log.
	generation atomic.Uint64
}

// keepAliveSlack is added to a controller's keep-alive timeout before it
// ends: the host's keep-alive may be late by a network's delay.
var keepAliveSlack = 5 * time.Second

// New returns a server.
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Observe == nil {
		cfg.Observe = adapter.NopObserver{}
	}
	if cfg.Version == "" {
		cfg.Version = "1.0"
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{cfg: cfg, log: cfg.Logger, observe: cfg.Observe, ctx: ctx, cancel: cancel,
		ctrls: map[uint16]*controller{}, byDisk: map[int64]*controller{}, nextID: 1, lns: map[net.Listener]bool{}, open: map[*conn]bool{}}
	s.generation.Store(1)
	return s
}

func (s *Server) port() int {
	if s.cfg.Port > 0 {
		return s.cfg.Port
	}
	return 4420
}

// Serve accepts connections on l until it is closed or the server is.
func (s *Server) Serve(l net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	s.lns[l] = true
	s.conns.Add(1)
	s.mu.Unlock()
	defer s.conns.Done()
	s.watched.Do(func() {
		go s.watch()
		go s.keepAlive()
	})
	for {
		nc, err := l.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			delete(s.lns, l)
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if tc, ok := nc.(*net.TCPConn); ok {
			tc.SetNoDelay(true)
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			nc.Close()
			return nil
		}
		c := s.newConn(nc)
		s.open[c] = true
		s.conns.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.conns.Done()
			c.serve()
			s.mu.Lock()
			delete(s.open, c)
			s.mu.Unlock()
		}()
	}
}

// Close stops serving: listeners close, controllers end -- their disks
// closed, committing what they buffered -- and it returns once every
// connection has ended.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for l := range s.lns {
		l.Close()
	}
	var cs []*controller
	for _, c := range s.ctrls {
		cs = append(cs, c)
	}
	s.mu.Unlock()
	for _, c := range cs {
		c.finish("the server is stopping")
	}
	s.cancel()
	s.mu.Lock()
	for c := range s.open {
		c.close()
	}
	s.mu.Unlock()
	s.conns.Wait()
	return nil
}

// Connections lists the machines using disks.
func (s *Server) Connections() []adapter.DiskConnection {
	s.mu.Lock()
	cs := make([]*controller, 0, len(s.byDisk))
	for _, c := range s.byDisk {
		cs = append(cs, c)
	}
	s.mu.Unlock()
	out := make([]adapter.DiskConnection, 0, len(cs))
	for _, c := range cs {
		c.mu.Lock()
		n := len(c.queues)
		if c.queues[0] != nil {
			n--
		}
		c.mu.Unlock()
		out = append(out, adapter.DiskConnection{DiskID: c.disk.ID, Disk: c.disk.Name, Host: c.host, Addr: c.addr, Since: c.since, Queues: n})
	}
	return out
}

// Release ends the controller using disk id, if any, closing the disk,
// and returns once it has.
func (s *Server) Release(id int64) {
	s.mu.Lock()
	c := s.byDisk[id]
	s.mu.Unlock()
	if c != nil {
		c.finish("the disk was released")
	}
}

// admit makes a controller for q's host, of the disk subnqn or of
// discovery. A disk another host uses refuses it; the same host's
// controller of it ends first.
func (s *Server) admit(q *conn, subnqn, host string, kato time.Duration, hostID []byte) (*controller, status, uint16) {
	c := &controller{s: s, host: host, addr: q.addr, nqn: subnqn, since: time.Now(), kato: kato, wce: true,
		queues: map[uint16]*conn{0: q}, done: make(chan struct{})}
	c.ctx, c.stop = context.WithCancel(s.ctx)
	c.touch()
	if subnqn != DiscoveryNQN {
		disks, err := s.cfg.Directory.HostDisks(c.ctx, host, q.addr)
		if err != nil {
			s.log.Warn("nvme: looking up disks", "host", host, "err", err)
			return nil, stConnectBusy, 0
		}
		d, ok := diskNamed(disks, subnqn)
		if !ok {
			s.log.Info("nvme: machine refused", "nqn", subnqn, "host", host, "addr", q.addr)
			return nil, stConnectParam, 256
		}
		c.disk = &d
		for {
			s.mu.Lock()
			old := s.byDisk[d.ID]
			if old == nil {
				s.byDisk[d.ID] = c // held: no other controller of the disk is made meanwhile
				s.mu.Unlock()
				break
			}
			s.mu.Unlock()
			if old.host != host {
				s.log.Info("nvme: disk in use by another machine", "disk", d.Name, "host", host, "user", old.host)
				return nil, stConnectBusy, 0
			}
			old.finish("the machine connected again")
		}
		vd, err := d.Volume.OpenDisk(c.ctx, d.Key())
		if err != nil {
			s.mu.Lock()
			delete(s.byDisk, d.ID)
			s.mu.Unlock()
			s.log.Warn("nvme: opening a disk", "disk", d.Name, "err", err)
			return nil, stConnectBusy, 0 // a locked volume: the host tries again
		}
		c.vd = vd
	}
	s.mu.Lock()
	if s.closed {
		if c.disk != nil {
			delete(s.byDisk, c.disk.ID)
		}
		s.mu.Unlock()
		if c.vd != nil {
			c.vd.Close(c.ctx)
		}
		return nil, stConnectBusy, 0
	}
	for s.ctrls[s.nextID] != nil || s.nextID == 0 || s.nextID > 0xffef {
		s.nextID++
		if s.nextID > 0xffef {
			s.nextID = 1
		}
	}
	c.id = s.nextID
	s.nextID++
	s.ctrls[c.id] = c
	s.mu.Unlock()
	if c.disk != nil {
		s.log.Info("nvme: machine connected", "disk", c.disk.Name, "host", host, "addr", q.addr)
	}
	return c, stOK, 0
}

// controller returns the controller of id, or nil.
func (s *Server) controller(id uint16) *controller {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctrls[id]
}

// forget takes an ended controller out of the server's lists.
func (s *Server) forget(c *controller) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctrls[c.id] == c {
		delete(s.ctrls, c.id)
	}
	if c.disk != nil && s.byDisk[c.disk.ID] == c {
		delete(s.byDisk, c.disk.ID)
	}
}

// keepAlive ends controllers whose hosts have sent nothing for longer than
// their keep-alive timeout.
func (s *Server) keepAlive() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		var late []*controller
		now := time.Now().UnixNano()
		for _, c := range s.ctrls {
			c.mu.Lock()
			kato := c.kato
			c.mu.Unlock()
			if kato > 0 && time.Duration(now-c.seen.Load()) > kato+keepAliveSlack {
				late = append(late, c)
			}
		}
		s.mu.Unlock()
		for _, c := range late {
			go c.finish("its keep-alive ran out")
		}
	}
}

// watch ends the controllers of disks deleted, or whose hosts lost
// access, as the directory changes.
func (s *Server) watch() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.cfg.Directory.Changed():
		}
		s.generation.Add(1)
		s.mu.Lock()
		cs := make([]*controller, 0, len(s.byDisk))
		for _, c := range s.byDisk {
			cs = append(cs, c)
		}
		s.mu.Unlock()
		for _, c := range cs {
			disks, err := s.cfg.Directory.HostDisks(s.ctx, c.host, c.addr)
			if err != nil {
				continue
			}
			if d, ok := diskNamed(disks, c.nqn); !ok || d.ID != c.disk.ID {
				go c.finish("the machine lost access to the disk")
			}
		}
	}
}
