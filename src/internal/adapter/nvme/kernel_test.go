package nvme

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// The kernel tests: Linux's own NVMe/TCP client (ADR-0056), in the "disks"
// test service -- root, nvme-cli, and nvme-tcp loaded in the host's
// kernel. Elsewhere they skip.

func needKernel(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/sys/module/nvme_tcp"); err != nil {
		t.Skip("needs the kernel's NVMe/TCP client: modprobe nvme-tcp")
	}
	if _, err := exec.LookPath("nvme"); err != nil {
		t.Skip("needs nvme-cli")
	}
}

func sh(t *testing.T, cmd string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

// kconnect connects the kernel to the disk as hostA and returns a device
// node for its namespace. The node is made here: a container's /dev does
// not get devices made after it starts.
func (e *env) kconnect() string {
	t := e.t
	t.Helper()
	_, port, _ := net.SplitHostPort(e.addr)
	out := sh(t, fmt.Sprintf("nvme connect -t tcp -a 127.0.0.1 -s %s -n %s --hostnqn %s -l 30 -o json", port, diskN, hostA))
	t.Cleanup(func() { exec.Command("nvme", "disconnect", "-n", diskN).Run() })
	var res struct{ Device string }
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Device == "" {
		t.Fatalf("nvme connect: %v\n%s", err, out)
	}
	name := ""
	re := regexp.MustCompile(`^nvme\d+n1$`)
	deadline := time.Now().Add(15 * time.Second)
	for name == "" {
		for _, dir := range []string{"/sys/class/nvme/" + res.Device} {
			subsys, _ := filepath.Glob(dir + "/nvme-subsys*")
			for _, d := range append(subsys, dir) {
				ents, _ := os.ReadDir(d)
				for _, en := range ents {
					if _, err := os.Stat("/sys/block/" + en.Name() + "/dev"); err == nil && re.MatchString(en.Name()) {
						name = en.Name()
					}
				}
			}
		}
		if name == "" {
			if time.Now().After(deadline) {
				t.Fatalf("no namespace appeared for %s", res.Device)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	num, err := os.ReadFile("/sys/block/" + name + "/dev")
	if err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(t.TempDir(), name)
	sh(t, fmt.Sprintf("mknod %s b %s", dev, strings.Replace(strings.TrimSpace(string(num)), ":", " ", 1)))
	return dev
}

// kdisconnect disconnects the kernel and waits until the server has
// closed the disk.
func (e *env) kdisconnect() {
	e.t.Helper()
	sh(e.t, "nvme disconnect -n "+diskN)
	waitGone(e.t, e.s)
}

func mount(t *testing.T, dev string) string {
	t.Helper()
	mnt := t.TempDir()
	sh(t, "mount "+dev+" "+mnt)
	t.Cleanup(func() { exec.Command("umount", "-l", mnt).Run() })
	return mnt
}

// TestKernelDisk: Linux's client connects, makes a filesystem, writes
// files and trims what it deletes; connected again, it finds them as
// written.
func TestKernelDisk(t *testing.T) {
	needKernel(t)
	setSlack(t, serverSlack)
	e := newEnvWith(t, 256<<20, func(o *vfs.Options) { o.Crypto = crypto.Options{} })
	dev := e.kconnect()
	if got := strings.TrimSpace(sh(t, "blockdev --getsize64 "+dev)); got != fmt.Sprint(256<<20) {
		t.Fatalf("the disk is %s bytes", got)
	}
	if got := strings.TrimSpace(sh(t, "blockdev --getss "+dev)); got != "4096" {
		t.Fatalf("its sectors are %s bytes", got)
	}
	sh(t, "mkfs.ext4 -q -F "+dev)
	mnt := mount(t, dev)
	files := map[string][]byte{"big": random(20<<20, 1)}
	for i := range 100 {
		files[fmt.Sprintf("small-%d", i)] = random(1000+i*37, uint64(i)+10)
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(mnt, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mnt, "gone"), random(8<<20, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, "sync")
	if err := os.Remove(filepath.Join(mnt, "gone")); err != nil {
		t.Fatal(err)
	}
	sh(t, "fstrim "+mnt)
	sh(t, "umount "+mnt)
	e.kdisconnect()

	dev = e.kconnect()
	mnt = mount(t, dev)
	for name, b := range files {
		got, err := os.ReadFile(filepath.Join(mnt, name))
		if err != nil || !bytes.Equal(got, b) {
			t.Fatalf("%s after connecting again: %v; same: %v", name, err, sha256.Sum256(got) == sha256.Sum256(b))
		}
	}
	sh(t, "umount "+mnt)
	e.kdisconnect()
}
