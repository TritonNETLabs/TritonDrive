package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/alert"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Disks served over NVMe/TCP (ADR-0056). A disk is a fixed number of
// bytes kept in a volume, in pieces in its hidden disk area; a machine
// connects to it with its own NVMe/TCP client and uses it as a disk of its
// own. NVMe/TCP has no sign-in here: each disk lists the machines that may
// use it, by host NQN and network, and one machine uses it at a time.

// diskNQNPrefix starts every disk's NQN; its UUID follows.
const diskNQNPrefix = "nqn.2014-08.org.nvmexpress:uuid:"

// Disk sizes: whole MiB, from 1 MiB to 64 TiB.
const (
	diskUnit    = 1 << 20
	maxDiskSize = 64 << 40
)

// DiskMachine lets machines use a disk: those with the host NQN, at an
// address in the network.
type DiskMachine struct {
	// Host is the machine's host NQN -- /etc/nvme/hostnqn on Linux; ""
	// lets any machine in the network.
	Host string `json:"host"`
	// Network is an address or a CIDR prefix, such as 192.168.1.20.
	Network string `json:"network"`
}

// DiskUser is a machine using a disk now.
type DiskUser struct {
	Host    string    `json:"host"`
	Address string    `json:"address"`
	Since   time.Time `json:"since"`
	Queues  int       `json:"queues"`
}

// Disk is a disk served over NVMe/TCP.
type Disk struct {
	Name     string        `json:"name"`
	Volume   string        `json:"volume"`
	Size     int64         `json:"size"`
	NQN      string        `json:"nqn"`
	Machines []DiskMachine `json:"machines"`
	Created  time.Time     `json:"created"`
	// User is the machine using the disk now, if any.
	User *DiskUser `json:"user,omitempty"`
	// Connect is the command a Linux machine connects with; empty when
	// this node does not serve NVMe/TCP.
	Connect string `json:"connect,omitempty"`
}

// DiskRequest creates a disk or changes who may use it. A disk's volume
// and size stay as made.
type DiskRequest struct {
	Name     string        `json:"name"`
	Volume   string        `json:"volume"`
	Size     int64         `json:"size"`
	Machines []DiskMachine `json:"machines"`
}

// DiskUsers is the NVMe/TCP adapter as the control plane sees it: the
// machines using disks, and ending a machine's use of one.
type DiskUsers interface {
	Connections() []adapter.DiskConnection
	// Release ends the use of a disk, if any, and returns once it has.
	Release(id int64)
}

// diskState is what the control plane keeps of disks in memory.
type diskState struct {
	mu       sync.Mutex
	users    DiskUsers
	deleting map[int64]bool // hidden from machines while deleted
}

// ServeDisks tells the server what serves its disks, for who uses each.
func (s *Server) ServeDisks(u DiskUsers) {
	s.disks.mu.Lock()
	defer s.disks.mu.Unlock()
	s.disks.users = u
}

func (s *Server) diskUsers() DiskUsers {
	s.disks.mu.Lock()
	defer s.disks.mu.Unlock()
	return s.disks.users
}

// connections returns who uses each disk, by its id.
func (s *Server) connections() map[int64]adapter.DiskConnection {
	out := map[int64]adapter.DiskConnection{}
	if u := s.diskUsers(); u != nil {
		for _, c := range u.Connections() {
			out[c.DiskID] = c
		}
	}
	return out
}

func diskNQN(uuid string) string { return diskNQNPrefix + uuid }

// newDiskUUID returns a random (version 4) UUID.
func newDiskUUID() string {
	var u [16]byte
	rand.Read(u[:])
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func parseDiskUUID(s string) ([16]byte, bool) {
	var u [16]byte
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != 16 {
		return u, false
	}
	copy(u[:], b)
	return u, true
}

// connectCommand is the nvme-cli command that connects a Linux machine to
// a disk; "" when NVMe/TCP is off.
func (s *Server) connectCommand(nqn string) string {
	if s.cfg.NVMePort <= 0 {
		return ""
	}
	host := s.cfg.NVMeAddress
	if host == "" {
		host = s.host()
	}
	return fmt.Sprintf("nvme connect -t tcp -a %s -s %d -n %s", host, s.cfg.NVMePort, nqn)
}

func (s *Server) diskOut(r systemstore.Disk, users map[int64]adapter.DiskConnection) Disk {
	d := Disk{Name: r.Name, Volume: r.Volume, Size: r.Size, NQN: diskNQN(r.UUID), Created: r.Created, Machines: []DiskMachine{}}
	for _, m := range r.Machines {
		d.Machines = append(d.Machines, DiskMachine(m))
	}
	if c, ok := users[r.ID]; ok {
		d.User = &DiskUser{Host: c.Host, Address: c.Addr.String(), Since: c.Since, Queues: c.Queues}
	}
	d.Connect = s.connectCommand(d.NQN)
	return d
}

// Disks lists every disk, with the machine using each.
func (s *Server) Disks(ctx context.Context) ([]Disk, error) {
	var all []systemstore.Disk
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		all, err = tx.Disks()
		return err
	})
	if err != nil {
		return nil, err
	}
	users := s.connections()
	out := make([]Disk, 0, len(all))
	for _, r := range all {
		out = append(out, s.diskOut(r, users))
	}
	return out, nil
}

// Disk returns one disk.
func (s *Server) Disk(ctx context.Context, name string) (Disk, error) {
	r, err := s.diskRecord(ctx, name)
	if err != nil {
		return Disk{}, err
	}
	return s.diskOut(r, s.connections()), nil
}

func (s *Server) diskRecord(ctx context.Context, name string) (systemstore.Disk, error) {
	var all []systemstore.Disk
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		all, err = tx.Disks()
		return err
	})
	if err != nil {
		return systemstore.Disk{}, err
	}
	for _, r := range all {
		if r.Name == name {
			return r, nil
		}
	}
	return systemstore.Disk{}, fmt.Errorf("%w: disk %s", ErrNotFound, name)
}

// cleanMachines validates a disk's machines and puts them in canonical
// form, as cleanNFS does networks.
func cleanMachines(in []DiskMachine) ([]DiskMachine, error) {
	out := make([]DiskMachine, 0, len(in))
	seen := map[DiskMachine]bool{}
	for _, m := range in {
		m.Host = strings.TrimSpace(m.Host)
		if m.Host != "" && (!strings.HasPrefix(m.Host, "nqn.") || len(m.Host) > 223 || strings.ContainsAny(m.Host, " \t\r\n\x00")) {
			return nil, invalid("%q is not a host NQN: on Linux, it is in /etc/nvme/hostnqn and starts with nqn.", m.Host)
		}
		p, err := netip.ParsePrefix(strings.TrimSpace(m.Network))
		if err != nil {
			a, aerr := netip.ParseAddr(strings.TrimSpace(m.Network))
			if aerr != nil || a.Zone() != "" {
				return nil, invalid("%q is not an address or a network such as 192.168.1.0/24", m.Network)
			}
			p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		if p.Bits() == 0 {
			return nil, invalid("a disk cannot be opened to every address; list your machines' addresses or networks")
		}
		m.Network = p.Masked().String()
		if seen[m] {
			return nil, invalid("machine %s at %s is listed twice", m.Host, m.Network)
		}
		seen[m] = true
		out = append(out, m)
	}
	return out, nil
}

func toStoreMachines(in []DiskMachine) []systemstore.DiskMachine {
	out := make([]systemstore.DiskMachine, len(in))
	for i, m := range in {
		out[i] = systemstore.DiskMachine(m)
	}
	return out
}

// CreateDisk makes a disk in a volume. It takes no space until written.
func (s *Server) CreateDisk(ctx context.Context, req DiskRequest) (Disk, error) {
	if !shareName.MatchString(req.Name) {
		return Disk{}, invalid("disk names are 1-64 letters, digits, dots, hyphens and underscores")
	}
	if req.Size < diskUnit || req.Size > maxDiskSize || req.Size%diskUnit != 0 {
		return Disk{}, invalid("a disk's size is a whole number of MiB, from 1 MiB to 64 TiB")
	}
	machines, err := cleanMachines(req.Machines)
	if err != nil {
		return Disk{}, err
	}
	vol, err := s.Volume(ctx, req.Volume)
	if err != nil {
		return Disk{}, err
	}
	if _, err := s.diskRecord(ctx, req.Name); err == nil {
		return Disk{}, fmt.Errorf("%w: disk %s exists", ErrConflict, req.Name)
	}
	// The disk's folder goes first: a record never names a disk that is
	// not there, and a folder left by a failure holds nothing.
	uuid := newDiskUUID()
	if err := vol.CreateDisk(ctx, uuid, req.Size); err != nil {
		return Disk{}, err
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateDisk(systemstore.Disk{Name: req.Name, Volume: req.Volume, UUID: uuid, Size: req.Size,
			Created: s.now(), Machines: toStoreMachines(machines)})
		return err
	})
	if err != nil {
		vol.DeleteDisk(context.WithoutCancel(ctx), uuid)
		if errors.Is(err, systemstore.ErrExists) {
			return Disk{}, fmt.Errorf("%w: disk %s exists", ErrConflict, req.Name)
		}
		return Disk{}, err
	}
	s.changes.notify()
	s.log.Info("disk created", "disk", req.Name, "volume", req.Volume, "size", req.Size)
	s.Record(ctx, Entry{Area: AreaDisks, Action: "disk.add", Text: "Added disk " + req.Name + " in volume " + req.Volume + ".",
		Changes: []Change{{What: "Size", To: alert.FormatBytes(req.Size)}, {What: "Machines", To: machinesText(toStoreMachines(machines))}}})
	return s.Disk(ctx, req.Name)
}

// machinesText says which machines may use a disk.
func machinesText(ms []systemstore.DiskMachine) string {
	var out []string
	for _, m := range ms {
		if m.Host == "" {
			out = append(out, "any machine in "+m.Network)
		} else {
			out = append(out, m.Host+" in "+m.Network)
		}
	}
	return list(out)
}

// UpdateDisk changes the machines that may use a disk. One using it that
// may no longer is disconnected.
func (s *Server) UpdateDisk(ctx context.Context, name string, req DiskRequest) (Disk, error) {
	machines, err := cleanMachines(req.Machines)
	if err != nil {
		return Disk{}, err
	}
	r, err := s.diskRecord(ctx, name)
	if err != nil {
		return Disk{}, err
	}
	if req.Volume != "" && req.Volume != r.Volume {
		return Disk{}, invalid("a disk stays in the volume it was made in")
	}
	if req.Size != 0 && req.Size != r.Size {
		return Disk{}, invalid("a disk's size cannot change")
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		return tx.UpdateDisk(systemstore.Disk{Name: name, Volume: r.Volume, Machines: toStoreMachines(machines)})
	})
	if errors.Is(err, systemstore.ErrNotFound) {
		return Disk{}, fmt.Errorf("%w: disk %s", ErrNotFound, name)
	}
	if err != nil {
		return Disk{}, err
	}
	s.changes.notify()
	var c changes
	c.add("Machines", machinesText(r.Machines), machinesText(toStoreMachines(machines)))
	if len(c) == 0 {
		s.unchanged(ctx)
	} else {
		s.Record(ctx, Entry{Area: AreaDisks, Action: "disk.change", Text: "Changed the machines that may use disk " + name + ".", Changes: c})
	}
	return s.Disk(ctx, name)
}

// releaseDisksOn ends the use of the volume's disks: each writes what it
// holds as it closes. Their machines connect again by themselves.
func (s *Server) releaseDisksOn(ctx context.Context, volume string) {
	u := s.diskUsers()
	if u == nil {
		return
	}
	conns := s.connections()
	if len(conns) == 0 {
		return
	}
	var all []systemstore.Disk
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { all, err = tx.Disks(); return err }); err != nil {
		s.log.Warn("listing the disks of a volume", "volume", volume, "err", err)
		return
	}
	for _, r := range all {
		if _, ok := conns[r.ID]; ok && r.Volume == volume {
			u.Release(r.ID)
			s.log.Info("disk let go: its volume locks", "disk", r.Name, "volume", volume)
		}
	}
}

// DeleteDisk deletes a disk and everything on it. A disk a machine uses
// is not deleted: disconnect it first.
func (s *Server) DeleteDisk(ctx context.Context, name string) error {
	r, err := s.diskRecord(ctx, name)
	if err != nil {
		return err
	}
	if c, ok := s.connections()[r.ID]; ok {
		return fmt.Errorf("%w: disk %s is in use by %s at %s; disconnect it there first", ErrConflict, name, c.Host, c.Addr)
	}
	vol, err := s.Volume(ctx, r.Volume)
	if err != nil {
		return err
	}
	// Hidden from machines first, so none connects while it goes.
	s.disks.mu.Lock()
	if s.disks.deleting == nil {
		s.disks.deleting = map[int64]bool{}
	}
	s.disks.deleting[r.ID] = true
	s.disks.mu.Unlock()
	defer func() {
		s.disks.mu.Lock()
		delete(s.disks.deleting, r.ID)
		s.disks.mu.Unlock()
	}()
	s.changes.notify()
	if u := s.diskUsers(); u != nil {
		u.Release(r.ID)
	}
	if err := vol.DeleteDisk(ctx, r.UUID); err != nil && !errors.Is(err, vfs.ErrNotDisk) {
		return err
	}
	err = s.update(ctx, func(tx systemstore.Tx) error { return tx.DeleteDisk(name) })
	if errors.Is(err, systemstore.ErrNotFound) {
		return fmt.Errorf("%w: disk %s", ErrNotFound, name)
	}
	if err != nil {
		return err
	}
	s.changes.notify()
	s.log.Info("disk deleted", "disk", name, "volume", r.Volume)
	s.Record(ctx, Entry{Area: AreaDisks, Action: "disk.delete", Text: "Deleted disk " + name + " in volume " + r.Volume + ", with everything on it."})
	return nil
}

// HostDisks implements adapter.DiskDirectory: the disks a machine -- its
// host NQN and address -- may use, with their volumes opened. While the
// node is locked it fails, and machines try again (ADR-0049).
func (s *Server) HostDisks(ctx context.Context, host string, addr netip.Addr) ([]adapter.Disk, error) {
	f, err := s.FS()
	if err != nil {
		if s.Locked() {
			return nil, ErrLocked
		}
		return nil, nil // no pool: no disks
	}
	var all []systemstore.Disk
	err = s.view(ctx, func(tx systemstore.Tx) (err error) {
		all, err = tx.Disks()
		return err
	})
	if err != nil {
		return nil, err
	}
	addr = addr.Unmap()
	s.disks.mu.Lock()
	deleting := make(map[int64]bool, len(s.disks.deleting))
	for id := range s.disks.deleting {
		deleting[id] = true
	}
	s.disks.mu.Unlock()
	var out []adapter.Disk
	for _, r := range all {
		if deleting[r.ID] || !machineMayUse(r.Machines, host, addr) {
			continue
		}
		u, ok := parseDiskUUID(r.UUID)
		if !ok {
			continue
		}
		v, err := f.Volume(ctx, r.Volume)
		if err != nil {
			continue
		}
		out = append(out, adapter.Disk{ID: r.ID, Name: r.Name, NQN: diskNQN(r.UUID), UUID: u, Size: r.Size, Volume: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// machineMayUse reports whether a machine is one of ms.
func machineMayUse(ms []systemstore.DiskMachine, host string, addr netip.Addr) bool {
	for _, m := range ms {
		if m.Host != "" && m.Host != host {
			continue
		}
		if p, err := netip.ParsePrefix(m.Network); err == nil && p.Contains(addr) {
			return true
		}
	}
	return false
}
