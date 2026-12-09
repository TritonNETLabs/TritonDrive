package server

import (
	"bytes"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// fakeDiskUsers stands for the NVMe/TCP adapter.
type fakeDiskUsers struct {
	mu       sync.Mutex
	conns    []adapter.DiskConnection
	released []int64
	// onRelease, if set, does what the adapter does as it lets go of a
	// disk: closes it.
	onRelease func(id int64)
}

func (f *fakeDiskUsers) Connections() []adapter.DiskConnection {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]adapter.DiskConnection(nil), f.conns...)
}

func (f *fakeDiskUsers) Release(id int64) {
	f.mu.Lock()
	f.released = append(f.released, id)
	on := f.onRelease
	f.mu.Unlock()
	if on != nil {
		on(id)
	}
}

func (f *fakeDiskUsers) set(conns ...adapter.DiskConnection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.conns = conns
}

const (
	hostA = "nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-0000-4000-8000-000000000001"
	hostB = "nqn.2014-08.org.nvmexpress:uuid:bbbbbbbb-0000-4000-8000-000000000002"
)

// TestDisks: disks are made in volumes, reached by the machines they
// list, follow their volume's rename, keep it from being deleted, and are
// not deleted while a machine uses them (ADR-0056).
func TestDisks(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.NVMePort = 4420 })
	x.admin()
	x.pool(2)
	if _, err := x.s.CreateVolume(ctx, "v", "mirror", 0); err != nil {
		t.Fatal(err)
	}
	users := &fakeDiskUsers{}
	x.s.ServeDisks(users)

	ch := x.s.Changed()
	d, err := x.s.CreateDisk(ctx, DiskRequest{Name: "vm", Volume: "v", Size: 8 << 20, Machines: []DiskMachine{
		{Host: hostA, Network: "192.168.1.20"},
		{Network: "::ffff:10.0.0.0/104"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !changed(ch) {
		t.Fatal("making a disk did not signal a change")
	}
	if !strings.HasPrefix(d.NQN, diskNQNPrefix) || d.Size != 8<<20 || d.Volume != "v" || d.User != nil {
		t.Fatalf("disk = %+v", d)
	}
	if d.Connect != "nvme connect -t tcp -a nas.example.com -s 4420 -n "+d.NQN {
		t.Fatalf("connect command = %q", d.Connect)
	}
	if want := []DiskMachine{{Network: "10.0.0.0/8"}, {Host: hostA, Network: "192.168.1.20/32"}}; len(d.Machines) != 2 || d.Machines[0] != want[0] || d.Machines[1] != want[1] {
		t.Fatalf("machines = %+v", d.Machines)
	}

	for name, req := range map[string]DiskRequest{
		"a bad name":             {Name: "a b", Volume: "v", Size: 1 << 20},
		"no size":                {Name: "d", Volume: "v"},
		"part of a MiB":          {Name: "d", Volume: "v", Size: 1<<20 + 4096},
		"too big":                {Name: "d", Volume: "v", Size: 65 << 40},
		"every address":          {Name: "d", Volume: "v", Size: 1 << 20, Machines: []DiskMachine{{Network: "0.0.0.0/0"}}},
		"not a host NQN":         {Name: "d", Volume: "v", Size: 1 << 20, Machines: []DiskMachine{{Host: "iqn.2020-01.com.example:x", Network: "10.0.0.1"}}},
		"a name for an address":  {Name: "d", Volume: "v", Size: 1 << 20, Machines: []DiskMachine{{Network: "nas.local"}}},
		"a machine listed twice": {Name: "d", Volume: "v", Size: 1 << 20, Machines: []DiskMachine{{Network: "10.0.0.1"}, {Network: "10.0.0.1/32"}}},
	} {
		if _, err := x.s.CreateDisk(ctx, req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := x.s.CreateDisk(ctx, DiskRequest{Name: "vm", Volume: "v", Size: 1 << 20}); !errors.Is(err, ErrConflict) {
		t.Errorf("the same name again: %v", err)
	}
	if _, err := x.s.CreateDisk(ctx, DiskRequest{Name: "d", Volume: "nowhere", Size: 1 << 20}); err == nil {
		t.Error("a disk in a missing volume")
	}

	disks := func(host, addr string) []adapter.Disk {
		t.Helper()
		ds, err := x.s.HostDisks(ctx, host, netip.MustParseAddr(addr))
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	got := disks(hostA, "192.168.1.20")
	if len(got) != 1 || got[0].Name != "vm" || got[0].NQN != d.NQN || got[0].Size != 8<<20 || got[0].Volume.Name() != "v" || got[0].ID == 0 ||
		d.NQN != diskNQNPrefix+got[0].Key() {
		t.Fatalf("the listed machine = %+v", got)
	}
	id := got[0].ID
	for _, m := range []struct{ host, addr string }{{hostB, "192.168.1.20"}, {hostA, "192.168.1.21"}, {hostA, "172.16.0.1"}} {
		if g := disks(m.host, m.addr); len(g) != 0 {
			t.Errorf("%s at %s may use %+v", m.host, m.addr, g)
		}
	}
	for _, addr := range []string{"10.1.2.3", "::ffff:10.1.2.3"} {
		if g := disks(hostB, addr); len(g) != 1 {
			t.Errorf("any machine in the network, at %s = %+v", addr, g)
		}
	}

	// What is written stays, through a rename of the volume.
	data := bytes.Repeat([]byte("disk"), 4096)
	vd, err := got[0].Volume.OpenDisk(ctx, got[0].Key())
	if err != nil {
		t.Fatal(err)
	}
	if err := vd.WriteAt(ctx, data, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	if err := vd.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Who may use it changes; the volume and size stay.
	ch = x.s.Changed()
	d, err = x.s.UpdateDisk(ctx, "vm", DiskRequest{Machines: []DiskMachine{{Host: hostB, Network: "192.168.1.0/24"}}})
	if err != nil || len(d.Machines) != 1 || d.Machines[0].Host != hostB {
		t.Fatalf("UpdateDisk = %+v, %v", d, err)
	}
	if !changed(ch) {
		t.Fatal("changing a disk's machines did not signal a change")
	}
	if g := disks(hostA, "192.168.1.20"); len(g) != 0 {
		t.Errorf("a machine taken off the list = %+v", g)
	}
	if g := disks(hostB, "192.168.1.20"); len(g) != 1 {
		t.Errorf("a machine put on it = %+v", g)
	}
	if _, err := x.s.UpdateDisk(ctx, "vm", DiskRequest{Size: 16 << 20}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a new size: %v", err)
	}
	if _, err := x.s.UpdateDisk(ctx, "vm", DiskRequest{Volume: "other"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("another volume: %v", err)
	}
	if _, err := x.s.UpdateDisk(ctx, "ghost", DiskRequest{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing disk: %v", err)
	}

	if err := x.s.DeleteVolume(ctx, "v"); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleting a volume holding a disk: %v", err)
	}
	if err := x.s.RenameVolume(ctx, "v", "w"); err != nil {
		t.Fatal(err)
	}
	if d, err := x.s.Disk(ctx, "vm"); err != nil || d.Volume != "w" {
		t.Fatalf("after renaming its volume = %+v, %v", d, err)
	}
	got = disks(hostB, "192.168.1.20")
	if len(got) != 1 || got[0].Volume.Name() != "w" {
		t.Fatalf("after renaming its volume = %+v", got)
	}
	vd, err = got[0].Volume.OpenDisk(ctx, got[0].Key())
	if err != nil {
		t.Fatal(err)
	}
	back := make([]byte, len(data))
	if err := vd.ReadAt(ctx, back, 1<<20); err != nil || !bytes.Equal(back, data) {
		t.Fatalf("read back after the rename: %v", err)
	}
	vd.Close(ctx)

	// In use, it is not deleted.
	since := time.Now()
	users.set(adapter.DiskConnection{DiskID: id, Disk: "vm", Host: hostB, Addr: netip.MustParseAddr("192.168.1.20"), Since: since, Queues: 4})
	all, err := x.s.Disks(ctx)
	if err != nil || len(all) != 1 || all[0].User == nil || all[0].User.Host != hostB || all[0].User.Address != "192.168.1.20" || all[0].User.Queues != 4 {
		t.Fatalf("Disks with a user = %+v, %v", all, err)
	}
	if err := x.s.DeleteDisk(ctx, "vm"); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleting a disk in use: %v", err)
	}
	users.set()
	if err := x.s.DeleteDisk(ctx, "vm"); err != nil {
		t.Fatal(err)
	}
	if len(users.released) != 1 || users.released[0] != id {
		t.Errorf("released = %v", users.released)
	}
	if all, _ := x.s.Disks(ctx); len(all) != 0 {
		t.Errorf("after deleting = %+v", all)
	}
	if g := disks(hostB, "192.168.1.20"); len(g) != 0 {
		t.Errorf("a deleted disk is listed: %+v", g)
	}
	if _, err := got[0].Volume.OpenDisk(ctx, got[0].Key()); err == nil {
		t.Error("a deleted disk's pieces are still there")
	}
	if err := x.s.DeleteDisk(ctx, "vm"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting it again: %v", err)
	}
	if err := x.s.DeleteVolume(ctx, "w"); err != nil {
		t.Errorf("deleting the volume once its disk is gone: %v", err)
	}
}

// TestDisksWithoutNVMe: a node that does not serve NVMe/TCP keeps disks
// but shows no command to connect to them.
func TestDisksWithoutNVMe(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(1)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	d, err := x.s.CreateDisk(ctx, DiskRequest{Name: "vm", Volume: "v", Size: 1 << 20})
	if err != nil || d.Connect != "" || len(d.Machines) != 0 || d.Machines == nil {
		t.Fatalf("CreateDisk = %+v, %v", d, err)
	}
}

// TestDiskOnALockedVolume: locking a private volume first lets go of its
// disks in use, which write what they hold. While it is locked, machines
// still find its disks, but they do not open, and no disk is made in it.
// Once it opens, a disk reads back what was written before the lock.
// Disks of other volumes are left alone.
func TestDiskOnALockedVolume(t *testing.T) {
	x := newFixture(t)
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "plain", "", 0); err != nil {
		t.Fatal(err)
	}
	lan := []DiskMachine{{Network: "192.168.1.0/24"}}
	for _, r := range []DiskRequest{
		{Name: "vm", Volume: "secret", Size: 8 << 20, Machines: lan},
		{Name: "other", Volume: "plain", Size: 8 << 20, Machines: lan},
	} {
		if _, err := x.s.CreateDisk(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	addr := netip.MustParseAddr("192.168.1.20")
	named := func(name string) adapter.Disk {
		t.Helper()
		got, err := x.s.HostDisks(ctx, hostA, addr)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range got {
			if d.Name == name {
				return d
			}
		}
		t.Fatalf("disk %s is not listed for the machine: %+v", name, got)
		return adapter.Disk{}
	}

	// Both in use, each with a write only in its write cache.
	data := bytes.Repeat([]byte("cached"), 4096)
	var mu sync.Mutex
	open := map[int64]*vfs.Disk{}
	var conns []adapter.DiskConnection
	for _, name := range []string{"vm", "other"} {
		d := named(name)
		vd, err := d.Volume.OpenDisk(ctx, d.Key())
		if err != nil {
			t.Fatal(err)
		}
		if err := vd.WriteAt(ctx, data, 1<<20, false); err != nil {
			t.Fatal(err)
		}
		open[d.ID] = vd
		conns = append(conns, adapter.DiskConnection{DiskID: d.ID, Disk: name, Host: hostA, Addr: addr, Since: time.Now(), Queues: 1})
	}
	users := &fakeDiskUsers{}
	users.onRelease = func(id int64) {
		mu.Lock()
		vd := open[id]
		delete(open, id)
		mu.Unlock()
		if vd != nil {
			if err := vd.Close(ctx); err != nil {
				t.Errorf("closing a disk let go of: %v", err)
			}
		}
		users.set(slices.DeleteFunc(slices.Clone(users.Connections()), func(c adapter.DiskConnection) bool { return c.DiskID == id })...)
	}
	users.set(conns...)
	x.s.ServeDisks(users)

	if info, err := x.s.LockVolume(ctx, tok, "secret"); err != nil || !info.Locked {
		t.Fatalf("LockVolume = %+v, %v", info, err)
	}
	vm, other := named("vm"), named("other")
	if len(users.released) != 1 || users.released[0] != vm.ID {
		t.Fatalf("released = %v; want only vm's %d", users.released, vm.ID)
	}
	if _, err := vm.Volume.OpenDisk(ctx, vm.Key()); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("opening a disk of a locked volume: %v", err)
	}
	if _, err := x.s.CreateDisk(ctx, DiskRequest{Name: "new", Volume: "secret", Size: 1 << 20}); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("making a disk in a locked volume: %v", err)
	}
	if all, err := x.s.Disks(ctx); err != nil || len(all) != 2 {
		t.Fatalf("Disks after a refused one = %+v, %v", all, err)
	}

	if _, err := x.s.OpenVolume(ctx, tok, "secret", "correct horse"); err != nil {
		t.Fatal(err)
	}
	vd, err := named("vm").Volume.OpenDisk(ctx, vm.Key())
	if err != nil {
		t.Fatal(err)
	}
	back := make([]byte, len(data))
	if err := vd.ReadAt(ctx, back, 1<<20); err != nil || !bytes.Equal(back, data) {
		t.Fatalf("what was written before the lock reads back wrong: %v", err)
	}
	vd.Close(ctx)
	mu.Lock()
	still := open[other.ID]
	mu.Unlock()
	if still == nil {
		t.Fatal("a disk of another volume was let go of")
	}
	if err := still.ReadAt(ctx, back, 1<<20); err != nil || !bytes.Equal(back, data) {
		t.Fatalf("a disk of another volume: %v", err)
	}
	still.Close(ctx)
}
