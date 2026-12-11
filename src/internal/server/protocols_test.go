package server

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

func TestNTHash(t *testing.T) {
	// Known answers: the NT hash of "password", and of a non-ASCII one
	// (UTF-16LE, not UTF-8).
	for pw, want := range map[string]string{
		"password": "8846f7eaee8fb117ad06bdd830b7586c",
		"":         "31d6cfe0d16ae931b73c59d7e0c089c0",
	} {
		if got := hex.EncodeToString(ntHash(pw)); got != want {
			t.Errorf("ntHash(%q) = %s, want %s", pw, got, want)
		}
	}
}

// changed reports whether ch is closed within a moment.
func changed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(time.Second):
		return false
	}
}

// TestFileChanges: the volumes' changes reach WatchFiles, from the
// filesystem the pool opens after the watch began (ADR-0028).
func TestFileChanges(t *testing.T) {
	x := newFixture(t)
	x.admin()
	var mu sync.Mutex
	var got []vfs.Change
	stop := x.s.WatchFiles(func(c vfs.Change) {
		mu.Lock()
		got = append(got, c)
		mu.Unlock()
	})
	x.pool(1)
	x.s.CreateVolume(ctx, "v", "single", 0)
	f, err := x.s.FS()
	if err != nil {
		t.Fatal(err)
	}
	v, _ := f.Volume(ctx, "v")
	if err := v.Mkdir(vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "web"}), "/d", 0o755); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 1 || got[0].Name != "d" || got[0].Protocol != "web" {
		t.Errorf("changes = %+v", got)
	}
	mu.Unlock()
	stop()
	v.Mkdir(ctx, "/e", 0o755)
	mu.Lock()
	if len(got) != 1 {
		t.Errorf("a change after stop: %+v", got)
	}
	mu.Unlock()
}

func TestNFSShares(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.NFSPort = 2049; c.SMB = true })
	x.admin()
	x.pool(2)
	x.s.CreateVolume(ctx, "v", "mirror", 0)
	ch := x.s.Changed()
	sh, err := x.s.CreateShare(ctx, ShareRequest{Name: "media", Volume: "v", Path: "/media", NFSClients: []NFSAccess{
		{Network: "192.168.1.0/24"},
		{Network: "192.168.1.20", Writable: true},
		{Network: "fd00::17/8"},
		{Network: "::ffff:10.0.0.0/104", Writable: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !changed(ch) {
		t.Fatal("creating a share did not signal a change")
	}
	want := []NFSAccess{{Network: "10.0.0.0/8", Writable: true}, {Network: "192.168.1.0/24"}, {Network: "192.168.1.20/32", Writable: true}, {Network: "fd00::/8"}}
	if len(sh.NFSClients) != len(want) {
		t.Fatalf("NFS clients = %+v", sh.NFSClients)
	}
	for i := range want {
		if sh.NFSClients[i] != want[i] {
			t.Fatalf("NFS clients = %+v, want %+v", sh.NFSClients, want)
		}
	}
	if sh.NFS != "nfs://nas.example.com:2049/media" || sh.SMB != "smb://nas.example.com/media" {
		t.Fatalf("addresses = %q, %q", sh.NFS, sh.SMB)
	}
	for _, bad := range [][]NFSAccess{
		{{Network: "0.0.0.0/0"}},
		{{Network: "::/0"}},
		{{Network: "nas.local"}},
		{{Network: "fe80::1%eth0"}},
		{{Network: "10.0.0.1"}, {Network: "10.0.0.1/32"}},
	} {
		if _, err := x.s.UpdateShare(ctx, "media", ShareRequest{Volume: "v", Path: "/media", NFSClients: bad}); !errors.Is(err, ErrInvalid) {
			t.Errorf("NFS clients %+v: %v", bad, err)
		}
	}

	grants := func(addr string) []adapter.Grant {
		t.Helper()
		g, err := x.s.HostGrants(ctx, netip.MustParseAddr(addr))
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	// The most specific network decides.
	if g := grants("192.168.1.5"); len(g) != 1 || g[0].Share != "media" || g[0].Writable || g[0].Root != "/media" || g[0].ID == 0 || g[0].Volume.Name() != "v" {
		t.Fatalf("a computer in the network = %+v", g)
	}
	if g := grants("192.168.1.20"); len(g) != 1 || !g[0].Writable {
		t.Fatalf("a computer listed on its own = %+v", g)
	}
	if g := grants("::ffff:10.1.2.3"); len(g) != 1 || !g[0].Writable {
		t.Fatalf("an IPv4-mapped address = %+v", g)
	}
	if g := grants("192.168.2.5"); len(g) != 0 {
		t.Fatalf("a computer outside every network = %+v", g)
	}
	// Samba resolves share paths as root: any share by name, read-only.
	if g, err := x.s.ShareGrant(ctx, "media"); err != nil || g.Writable || g.Root != "/media" || g.ID == 0 || g.Volume.Name() != "v" {
		t.Fatalf("ShareGrant = %+v, %v", g, err)
	}
	if _, err := x.s.ShareGrant(ctx, "ghost"); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("ShareGrant of an unknown share: %v", err)
	}
	// Taking the network away takes the access away at once.
	if _, err := x.s.UpdateShare(ctx, "media", ShareRequest{Volume: "v", Path: "/media"}); err != nil {
		t.Fatal(err)
	}
	if g := grants("192.168.1.20"); len(g) != 0 {
		t.Fatalf("after removing the networks = %+v", g)
	}
	// A share user sees the share's addresses, but not who else may use it.
	x.s.CreateUser(ctx, "bob", "bob password", false)
	x.s.UpdateShare(ctx, "media", ShareRequest{Volume: "v", Path: "/media", Access: []Access{{User: "bob"}}, NFSClients: []NFSAccess{{Network: "10.0.0.0/8"}}})
	if own, _ := x.s.SharesFor(ctx, "bob"); len(own) != 1 || len(own[0].NFSClients) != 0 || own[0].SMB == "" {
		t.Fatalf("bob's view = %+v", own)
	}
}

func TestSMBPasswords(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.SMB = true })
	x.admin()
	x.s.CreateUser(ctx, "bob", "bob password", false)
	x.s.CreateUser(ctx, "amy", "amy password", false)
	ch := x.s.Changed()
	pw, err := x.s.SetSMBPassword(ctx, "bob")
	if err != nil || len(pw) < 20 {
		t.Fatalf("SetSMBPassword = %q, %v", pw, err)
	}
	if !changed(ch) {
		t.Fatal("a new SMB password did not signal a change")
	}
	users, err := x.s.SMBUsers(ctx)
	if err != nil || len(users) != 1 || users[0].Name != "bob" || users[0].UID != UIDBase+2 || hex.EncodeToString(users[0].NT) != hex.EncodeToString(ntHash(pw)) {
		t.Fatalf("SMBUsers = %+v, %v", users, err)
	}
	if name, err := x.s.SMBUser(ctx, UIDBase+2); err != nil || name != "bob" {
		t.Fatalf("SMBUser = %q, %v", name, err)
	}
	if all, _ := x.s.Users(ctx); len(all) != 3 || all[2].Name != "bob" || !all[2].SMBPassword || all[1].SMBPassword {
		t.Fatalf("users = %+v", all)
	}
	// The hash is sealed at rest.
	var stored []byte
	x.s.view(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName("bob")
		stored = u.SMB
		return err
	})
	if len(stored) == 0 || bytes.Contains(stored, ntHash(pw)) {
		t.Fatalf("stored SMB hash %x is not sealed", stored)
	}

	// A new password keeps the user id; the old password stops working.
	pw2, _ := x.s.SetSMBPassword(ctx, "bob")
	x.reopen()
	users, _ = x.s.SMBUsers(ctx)
	if len(users) != 1 || users[0].UID != UIDBase+2 || hex.EncodeToString(users[0].NT) != hex.EncodeToString(ntHash(pw2)) {
		t.Fatalf("after a new password and a restart = %+v", users)
	}
	// Ids are never given out twice, even after the user is deleted.
	x.s.SetSMBPassword(ctx, "amy")
	if err := x.s.DeleteUser(ctx, "amy"); err != nil {
		t.Fatal(err)
	}
	x.s.CreateUser(ctx, "cat", "cat password", false)
	x.s.SetSMBPassword(ctx, "cat")
	users, _ = x.s.SMBUsers(ctx)
	if len(users) != 2 || users[1].Name != "cat" || users[1].UID != UIDBase+4 {
		t.Fatalf("after deleting amy = %+v", users)
	}
	if _, err := x.s.SMBUser(ctx, UIDBase+3); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("a deleted user's id: %v", err)
	}
	// Clearing the password ends access.
	ch = x.s.Changed()
	if err := x.s.ClearSMBPassword(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if !changed(ch) {
		t.Fatal("clearing an SMB password did not signal a change")
	}
	if _, err := x.s.SMBUser(ctx, UIDBase+1); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("a cleared password's id: %v", err)
	}
	if _, err := x.s.SetSMBPassword(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
	if _, err := x.s.SMBUser(ctx, 12345); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("unknown id: %v", err)
	}

	// A node without SMB makes no SMB passwords.
	off := newFixture(t)
	off.admin()
	if _, err := off.s.SetSMBPassword(ctx, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("SMB password with SMB off: %v", err)
	}
}

func TestNASAddress(t *testing.T) {
	// Network drives and disks are shown at the NAS address when it is
	// set, in place of the public URL's host; the web app and WebDAV stay
	// on the public URL. A disk address of its own wins for disks.
	base := Config{PublicURL: "https://nas.example.com", SFTPPort: 22, NFSPort: 2049, SMB: true, NVMePort: 4420}
	for name, tc := range map[string]struct {
		nas, nvme, public       string
		sftp, nfs, smb, connect string
	}{
		"public URL": {
			sftp: "sftp://nas.example.com:22/docs", nfs: "nfs://nas.example.com:2049/docs", smb: "smb://nas.example.com/docs", connect: "nas.example.com"},
		"NAS address": {nas: "192.168.200.215",
			sftp: "sftp://192.168.200.215:22/docs", nfs: "nfs://192.168.200.215:2049/docs", smb: "smb://192.168.200.215/docs", connect: "192.168.200.215"},
		"disks elsewhere": {nas: "192.168.200.215", nvme: "10.50.0.5",
			sftp: "sftp://192.168.200.215:22/docs", nfs: "nfs://192.168.200.215:2049/docs", smb: "smb://192.168.200.215/docs", connect: "10.50.0.5"},
		"host name": {nas: "files.lan",
			sftp: "sftp://files.lan:22/docs", nfs: "nfs://files.lan:2049/docs", smb: "smb://files.lan/docs", connect: "files.lan"},
		"IPv6 NAS address": {nas: "fd00::215",
			sftp: "sftp://[fd00::215]:22/docs", nfs: "nfs://[fd00::215]:2049/docs", smb: "smb://[fd00::215]/docs", connect: "fd00::215"},
		"IPv6 public URL": {public: "https://[fd00::1]:8443",
			sftp: "sftp://[fd00::1]:22/docs", nfs: "nfs://[fd00::1]:2049/docs", smb: "smb://[fd00::1]/docs", connect: "fd00::1"},
	} {
		cfg := base
		cfg.NASAddress, cfg.NVMeAddress = tc.nas, tc.nvme
		if tc.public != "" {
			cfg.PublicURL = tc.public
		}
		s := &Server{cfg: cfg}
		sh := Share{Name: "docs"}
		s.addresses(&sh)
		if sh.SFTP != tc.sftp || sh.NFS != tc.nfs || sh.SMB != tc.smb || sh.WebDAV != cfg.PublicURL+"/dav/docs/" {
			t.Errorf("%s: addresses = %q, %q, %q, %q", name, sh.SFTP, sh.NFS, sh.SMB, sh.WebDAV)
		}
		if got, want := s.connectCommand("nqn.x"), "nvme connect -t tcp -a "+tc.connect+" -s 4420 -n nqn.x"; got != want {
			t.Errorf("%s: connect command = %q, want %q", name, got, want)
		}
	}
}
