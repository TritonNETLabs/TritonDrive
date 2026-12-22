package runner

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Disks over NVMe/TCP (ADR-0056), through Linux's own NVMe/TCP client:
// nvme-cli in the client container, and nvme-tcp in the Docker host's
// kernel, which every container shares. A privileged container's /dev does
// not get devices made after it started, so a disk's device node is made
// in a folder of the scenario's own.

// NVMePort is where TritonDrive serves disks on the bench (compose.yaml).
const NVMePort = "4420"

// NeedNVMe skips a scenario when the Docker host's kernel has no NVMe/TCP
// client: modprobe nvme-tcp there first. It is not loaded for you.
func (b *Bench) NeedNVMe(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/sys/module/nvme_tcp"); err != nil {
		b.Skipf(t, "the Docker host's kernel has no NVMe/TCP client loaded: modprobe nvme-tcp there to run disk scenarios")
	}
}

// uuidNQN starts a host NQN made from a UUID, which is then also the
// host's id.
const uuidNQN = "nqn.2014-08.org.nvmexpress:uuid:"

// NewHostNQN makes a host NQN, as another machine has.
func NewHostNQN() string {
	var u [16]byte
	rand.Read(u[:])
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return fmt.Sprintf("%s%x-%x-%x-%x-%x", uuidNQN, u[0:4], u[4:6], u[6:8], u[8:10], u[10:])
}

// NVMeHost returns the client container's host NQN, making one the first
// time, as installing nvme-cli does on a machine.
func (b *Bench) NVMeHost() (string, error) {
	const file, idFile = "/etc/nvme/hostnqn", "/etc/nvme/hostid"
	if raw, err := os.ReadFile(file); err == nil && strings.TrimSpace(string(raw)) != "" {
		return strings.TrimSpace(string(raw)), nil
	}
	host := NewHostNQN()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(idFile, []byte(strings.TrimPrefix(host, uuidNQN)+"\n"), 0o644); err != nil {
		return "", err
	}
	return host, os.WriteFile(file, []byte(host+"\n"), 0o644)
}

// Disk is a disk on the bench as one machine, the client container, uses
// it.
type Disk struct {
	b    *Bench
	t    *testing.T
	Name string
	NQN  string
	// Host is the client container's host NQN.
	Host string
	addr string // TritonDrive's address: nvme-cli wants an IP address
	// Dev is the disk's device node while connected, else "".
	Dev  string
	made bool // a file system is on it
}

// DiskUser is the machine TritonDrive says uses a disk.
type DiskUser struct {
	Host    string `json:"host"`
	Address string `json:"address"`
	Queues  int    `json:"queues"`
}

// MakeDisk makes a disk of size in the bench's volume, which the client
// container may use: its host NQN, on the bench network. It is
// disconnected and deleted when the scenario ends.
func (b *Bench) MakeDisk(ctx context.Context, t *testing.T, name string, size int64) (*Disk, error) {
	host, err := b.NVMeHost()
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", b.Host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("TritonDrive's address: %v", err)
	}
	var made struct {
		NQN string `json:"nqn"`
	}
	err = b.API(ctx, "POST", "/api/disks", map[string]any{"name": name, "volume": b.Creds.Volume, "size": size,
		"machines": []map[string]string{{"host": host, "network": b.Subnet}}}, &made)
	if err != nil {
		return nil, err
	}
	d := &Disk{b: b, t: t, Name: name, NQN: made.NQN, Host: host, addr: ips[0].String()}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		d.Disconnect(ctx)
		if _, err := d.WaitUser(ctx, false, time.Minute); err != nil {
			t.Logf("disk %s after disconnecting: %v", name, err)
		}
		if err := b.API(ctx, "DELETE", "/api/disks/"+url.PathEscape(name), nil, nil); err != nil {
			t.Logf("deleting disk %s: %s", name, b.Redact(err.Error()))
		}
	})
	return d, nil
}

// Machines sets the machines that may use the disk: host NQN ("" for
// any) and network of each.
func (d *Disk) Machines(ctx context.Context, machines ...[2]string) error {
	list := make([]map[string]string, len(machines))
	for i, m := range machines {
		list[i] = map[string]string{"host": m[0], "network": m[1]}
	}
	return d.b.API(ctx, "PUT", "/api/disks/"+url.PathEscape(d.Name), map[string]any{"machines": list}, nil)
}

// Connect connects the client container to the disk and returns its
// device node.
func (d *Disk) Connect(ctx context.Context) (string, error) {
	dev, err := d.ConnectAs(ctx, d.Host)
	if err == nil {
		d.Dev = dev
	}
	return dev, err
}

var namespace = regexp.MustCompile(`^nvme\d+n1$`)

// ConnectAs connects to the disk as the machine of a host NQN and returns
// its device node. From the client container Linux can't reconnect by
// itself if the connection is lost: see recovery_test.go.
func (d *Disk) ConnectAs(ctx context.Context, host string) (string, error) {
	args := []string{"connect", "-t", "tcp", "-a", d.addr, "-s", NVMePort, "-n", d.NQN, "--hostnqn", host}
	opts := fmt.Sprintf("transport=tcp,traddr=%s,trsvcid=%s,nqn=%s,hostnqn=%s,duplicate_connect", d.addr, NVMePort, d.NQN, host)
	if id, ok := strings.CutPrefix(host, uuidNQN); ok {
		// Linux refuses a host id another host NQN has.
		args = append(args, "--hostid", id)
		opts += ",hostid=" + id
	}
	var err error
	if host == d.Host {
		_, err = d.b.Run(ctx, nil, "nvme", args...)
	} else {
		// nvme-cli refuses a second connection to a disk at one address
		// itself, whatever the host NQN and even with --duplicate-connect:
		// the kernel is asked directly, as nvme-cli asks it, and
		// TritonDrive decides.
		_, err = d.b.Run(ctx, nil, "sh", "-c", `printf %s "$1" > /dev/nvme-fabrics`, "sh", opts)
	}
	if err != nil {
		return "", err
	}
	// The controller is the one of this disk and host; the namespace's
	// block device is under its subsystem, with the kernel's multipath,
	// else under the controller.
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctrls, _ := filepath.Glob("/sys/class/nvme/nvme*")
		for _, c := range ctrls {
			if read(c+"/subsysnqn") != d.NQN || read(c+"/hostnqn") != host {
				continue
			}
			dirs, _ := filepath.Glob(c + "/nvme-subsys*")
			for _, dir := range append(dirs, c) {
				ents, _ := os.ReadDir(dir)
				for _, e := range ents {
					num := read("/sys/block/" + e.Name() + "/dev")
					if num == "" || !namespace.MatchString(e.Name()) {
						continue
					}
					node := filepath.Join(d.t.TempDir(), e.Name())
					mm := strings.SplitN(num, ":", 2)
					if _, err := d.b.Run(ctx, nil, "mknod", node, "b", mm[0], mm[1]); err != nil {
						return "", err
					}
					return node, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("no namespace appeared for disk %s", d.Name)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// read reads a sysfs file, trimmed: "" if it can't.
func read(p string) string {
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// Disconnect disconnects the client container from the disk, as every
// machine it connected as.
func (d *Disk) Disconnect(ctx context.Context) error {
	d.Dev = ""
	_, err := d.b.Run(ctx, nil, "nvme", "disconnect", "-n", d.NQN)
	return err
}

// User is the machine TritonDrive says uses the disk: nil for none.
func (d *Disk) User(ctx context.Context) (*DiskUser, error) {
	var disks []struct {
		Name string    `json:"name"`
		User *DiskUser `json:"user"`
	}
	if err := d.b.API(ctx, "GET", "/api/disks", nil, &disks); err != nil {
		return nil, err
	}
	for _, x := range disks {
		if x.Name == d.Name {
			return x.User, nil
		}
	}
	return nil, fmt.Errorf("no disk %s", d.Name)
}

// WaitUser waits until TritonDrive says the disk is in use, or not: what
// want says.
func (d *Disk) WaitUser(ctx context.Context, want bool, within time.Duration) (*DiskUser, error) {
	deadline := time.Now().Add(within)
	for {
		u, err := d.User(ctx)
		if err == nil && (u != nil) == want {
			return u, nil
		}
		if time.Now().After(deadline) {
			return u, fmt.Errorf("after %v the disk's user is %+v (%v); want in use: %v", within, u, err, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// WriteAt writes data to the connected disk at off, past the client's
// cache, and flushes it, as a database commits: dd with O_DIRECT, then
// fsync. off and len(data) are whole 4 KiB sectors.
func (d *Disk) WriteAt(ctx context.Context, data []byte, off int64) error {
	src := filepath.Join(d.t.TempDir(), "data")
	if err := os.WriteFile(src, data, 0o600); err != nil {
		return err
	}
	_, err := d.b.Run(ctx, nil, "dd", "if="+src, "of="+d.Dev, "bs=1M", "oflag=direct,seek_bytes",
		"seek="+strconv.FormatInt(off, 10), "conv=fsync,notrunc", "status=none")
	return err
}

// ReadAt reads n bytes of the connected disk at off, past the client's
// cache: from TritonDrive. off and n are whole 4 KiB sectors.
func (d *Disk) ReadAt(ctx context.Context, off, n int64) ([]byte, error) {
	dst := filepath.Join(d.t.TempDir(), "read")
	_, err := d.b.Run(ctx, nil, "dd", "if="+d.Dev, "of="+dst, "bs=1M", "iflag=direct,skip_bytes,count_bytes",
		"skip="+strconv.FormatInt(off, 10), "count="+strconv.FormatInt(n, 10), "status=none")
	if err != nil {
		return nil, err
	}
	return os.ReadFile(dst)
}

// Client is the disk as a mounted client: connected if it is not, given
// an ext4 file system the first time, and mounted. What it writes is on
// the disk alone, not in the share.
func (d *Disk) Client(t *testing.T) Client {
	c := d.b.mounted(t, "nvme", "kernel", func(ctx context.Context, dir string) error {
		if d.Dev == "" {
			if _, err := d.Connect(ctx); err != nil {
				return err
			}
		}
		if !d.made {
			if _, err := d.b.Run(ctx, nil, "mkfs.ext4", "-q", "-F", d.Dev); err != nil {
				return err
			}
			d.made = true
		}
		// noinit_itable: ext4 writes no inode tables in the background, as
		// it does at first on a new file system, beside what is measured.
		_, err := d.b.Run(ctx, nil, "mount", "-o", "noinit_itable", d.Dev, dir)
		return err
	})
	c.Apart = true
	return c
}
