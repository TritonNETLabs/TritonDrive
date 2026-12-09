package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// TestNVMeServed: the daemon serves disks over NVMe/TCP (ADR-0056), with
// discovery beside it. The API makes a disk, shows the command that
// connects a machine to it, and keeps its volume from being deleted while
// it is there. Off, there is neither.
func TestNVMeServed(t *testing.T) {
	dir := t.TempDir()
	d := startDaemon(t, dir, func(o *options) {
		o.nvmeListen, o.nvmeDiscovery, o.nvmePublicPort, o.nvmeAddress = "127.0.0.1:0", "127.0.0.1:0", 14420, "192.0.2.10"
	})
	if d.nvme == "" || d.nvmeDiscovery == "" {
		t.Fatalf("NVMe/TCP at %q, discovery at %q", d.nvme, d.nvmeDiscovery)
	}
	c := newClient(t, d.http)
	c.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, 201, nil)
	for i := 1; i <= 2; i++ {
		c.do("POST", "/api/accounts", map[string]any{"name": fmt.Sprintf("disk%d", i), "provider": "folder",
			"settings": map[string]string{"path": filepath.Join(dir, fmt.Sprintf("cloud%d", i))}}, 201, nil)
	}
	c.do("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2"}}, 200, nil)
	c.do("POST", "/api/volumes", map[string]any{"name": "family", "profile": "mirror"}, 201, nil)

	var state map[string]any
	c.do("GET", "/api/state", nil, 200, &state)
	if state["nvme_port"] != float64(14420) {
		t.Fatalf("state = %v", state)
	}
	var disk server.Disk
	c.do("POST", "/api/disks", map[string]any{"name": "vm", "volume": "family", "size": 64 << 20,
		"machines": []map[string]string{{"network": "127.0.0.1"}}}, 201, &disk)
	if disk.Connect != "nvme connect -t tcp -a 192.0.2.10 -s 14420 -n "+disk.NQN || disk.Size != 64<<20 {
		t.Fatalf("disk = %+v", disk)
	}
	c.do("POST", "/api/disks", map[string]any{"name": "vm", "volume": "family", "size": 64 << 20}, 409, nil)
	c.do("POST", "/api/disks", map[string]any{"name": "odd", "volume": "family", "size": 1000}, 400, nil)
	c.do("PUT", "/api/disks/vm", map[string]any{"machines": []map[string]string{{"host": "nqn.2014-08.org.nvmexpress:uuid:aaaa", "network": "10.0.0.0/8"}}}, 200, &disk)
	if len(disk.Machines) != 1 || disk.Machines[0].Network != "10.0.0.0/8" {
		t.Fatalf("after changing its machines = %+v", disk)
	}
	var list []server.Disk
	c.do("GET", "/api/disks", nil, 200, &list)
	if len(list) != 1 || list[0].Name != "vm" || list[0].User != nil {
		t.Fatalf("disks = %+v", list)
	}
	c.do("DELETE", "/api/volumes/family", nil, 409, nil)
	for _, addr := range []string{d.nvme, d.nvmeDiscovery} {
		nvmeAnswers(t, addr)
	}
	c.do("DELETE", "/api/disks/vm", nil, 204, nil)
	c.do("GET", "/api/disks", nil, 200, &list)
	if len(list) != 0 {
		t.Fatalf("after deleting = %+v", list)
	}

	d = startDaemon(t, t.TempDir(), func(o *options) { o.nvmeListen, o.nvmeDiscovery = "off", "off" })
	newClient(t, d.http).do("GET", "/api/state", nil, 200, &state)
	if d.nvme != "" || d.nvmeDiscovery != "" || state["nvme_port"] != float64(0) {
		t.Fatalf("off, NVMe/TCP at %q and %q, state %v", d.nvme, d.nvmeDiscovery, state)
	}
}

// nvmeAnswers checks addr speaks NVMe/TCP: an ICReq gets an ICResp.
func nvmeAnswers(t *testing.T, addr string) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	nc.SetDeadline(time.Now().Add(10 * time.Second))
	req := make([]byte, 128)
	req[2] = 128 // header length
	binary.LittleEndian.PutUint32(req[4:], 128)
	if _, err := nc.Write(req); err != nil {
		t.Fatal(err)
	}
	resp := make([]byte, 128)
	if _, err := io.ReadFull(nc, resp); err != nil || resp[0] != 0x01 {
		t.Fatalf("%s: ICResp %#x, %v", addr, resp[0], err)
	}
}
