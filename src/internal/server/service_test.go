package server

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestServiceAccounts: a service account has no password and signs in
// nowhere. When a share's NFS clients act as it, it holds the share's
// private volume's key, and its token opens the volume after a restart. A
// new token stops the old one, and the volume gets a new key; made while
// the volume is locked, the account holds no key until someone opens it.
func TestServiceAccounts(t *testing.T) {
	x := newFixture(t)
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	sa, err := x.s.CreateServiceAccount(ctx, "k8s")
	if err != nil || !sa.User.Service || sa.User.Admin || sa.User.SharePassword || sa.User.UID == 0 || !strings.HasPrefix(sa.Token, "TDSA1-") {
		t.Fatalf("CreateServiceAccount = %+v, %v", sa.User, err)
	}
	if _, err := x.s.CreateServiceAccount(ctx, "k8s"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second account of the same name: %v", err)
	}
	if _, err := x.s.CreateServiceAccount(ctx, "K 8s"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a bad name: %v", err)
	}
	if us, _ := x.s.Users(ctx); !slices.ContainsFunc(us, func(u User) bool { return u.Name == "k8s" && u.Service }) {
		t.Fatalf("users = %+v", us)
	}

	// It signs in nowhere, and gets no password nor the administrators' role.
	if err := x.s.Authenticate(ctx, "k8s", sa.Token); err == nil {
		t.Fatalf("signed in with the token as a password: %v", err)
	}
	if _, _, err := x.s.Login(ctx, "k8s", ""); err == nil {
		t.Fatal("signed in without a password")
	}
	pw, yes := "a password", true
	if err := x.s.UpdateUser(ctx, "k8s", UserUpdate{Password: &pw}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a service account's password: %v", err)
	}
	if err := x.s.UpdateUser(ctx, "k8s", UserUpdate{Admin: &yes}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a service account as administrator: %v", err)
	}
	if _, err := x.s.SetSharePassword(ctx, "k8s"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a service account's share password: %v", err)
	}
	if _, err := x.s.NewServiceToken(ctx, "admin"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a token for a person: %v", err)
	}

	// A member of no share: nothing to open.
	if got, err := x.s.ServiceShares(ctx, sa.Token, true, ""); err != nil || len(got) != 0 {
		t.Fatalf("no shares: %+v, %v", got, err)
	}
	if _, err := x.s.ServiceShares(ctx, sa.Token, true, "data"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a share it is not a member of: %v", err)
	}
	for _, bad := range []string{"", "TDSA1-nonsense", strings.Replace(sa.Token, "TDSA1", "TDRK1", 1)} {
		if _, err := x.s.ServiceShares(ctx, bad, false, ""); !errors.Is(err, ErrDenied) {
			t.Fatalf("token %q: %v", bad, err)
		}
	}

	// The share's NFS clients act as it: it holds the volume's key.
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "data", Volume: "secret", Path: "/data",
		NFSClients: []NFSAccess{{Network: "10.0.0.0/8", Writable: true, User: "k8s"}}}); err != nil {
		t.Fatal(err)
	}
	if got := x.holders("secret"); got != "[user:admin user:k8s]" {
		t.Fatalf("holders = %s", got)
	}
	x.write("secret", "data/a.txt", []byte("hello"))

	// After a restart, listing leaves it locked; its token opens it.
	x.reopen()
	want := []ServiceShare{{Share: "data", Volume: "secret", Private: true, Locked: true}}
	if got, err := x.s.ServiceShares(ctx, sa.Token, false, ""); err != nil || !slices.Equal(got, want) {
		t.Fatalf("ServiceShares = %+v, %v", got, err)
	}
	if _, open := x.keyOf("secret"); open {
		t.Fatal("listing opened it")
	}
	want[0].Locked = false
	if got, err := x.s.ServiceShares(ctx, " "+strings.ToLower(sa.Token)+"\n", true, "data"); err != nil || !slices.Equal(got, want) {
		t.Fatalf("ServiceShares, opening = %+v, %v", got, err)
	}
	if b, err := x.read("secret", "data/a.txt"); err != nil || string(b) != "hello" {
		t.Fatalf("read once open: %q, %v", b, err)
	}

	// A new token, the volume open: the old token stops, the volume
	// changes key, and the account holds the new one for its new token.
	k1, _ := x.keyOf("secret")
	tok2, err := x.s.NewServiceToken(ctx, "k8s")
	if err != nil || tok2 == sa.Token {
		t.Fatalf("NewServiceToken = %v", err)
	}
	x.waitKeyChange("secret")
	if k2, _ := x.keyOf("secret"); k2 == k1 {
		t.Fatal("the volume's key did not change")
	}
	if got := x.holders("secret"); got != "[user:admin user:k8s]" {
		t.Fatalf("holders after a new token = %s", got)
	}
	if _, err := x.s.ServiceShares(ctx, sa.Token, false, ""); !errors.Is(err, ErrDenied) {
		t.Fatalf("the old token: %v", err)
	}
	x.reopen()
	if _, err := x.s.ServiceShares(ctx, tok2, true, "data"); err != nil {
		t.Fatalf("the new token: %v", err)
	}

	// A new token, the volume locked: no key until someone opens it.
	x.reopen()
	tok3, err := x.s.NewServiceToken(ctx, "k8s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.ServiceShares(ctx, tok3, true, "data"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("a token newer than the volume's last opening: %v", err)
	}
	if _, err := x.s.OpenVolume(ctx, tok, "secret", "correct horse"); err != nil {
		t.Fatal(err)
	}
	x.waitKeyChange("secret")
	x.reopen()
	if _, err := x.s.ServiceShares(ctx, tok3, true, "data"); err != nil {
		t.Fatalf("once an administrator opened it: %v", err)
	}

	// Deleted: it holds nothing, and the volume changes key.
	k3, _ := x.keyOf("secret")
	if err := x.s.DeleteUser(ctx, "k8s"); err != nil {
		t.Fatal(err)
	}
	x.waitKeyChange("secret")
	if k4, _ := x.keyOf("secret"); k4 == k3 {
		t.Fatal("the volume's key did not change")
	}
	if got := x.holders("secret"); got != "[user:admin]" {
		t.Fatalf("holders after deleting it = %s", got)
	}
	if _, err := x.s.ServiceShares(ctx, tok3, false, ""); !errors.Is(err, ErrDenied) {
		t.Fatalf("a deleted account's token: %v", err)
	}
}

// TestNFSWait: a share's NFS clients wait while its volume is locked when
// the share says so; a change that leaves the option out keeps it.
func TestNFSWait(t *testing.T) {
	x := newFixture(t)
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	nfs := []NFSAccess{{Network: "10.0.0.0/8"}}
	yes, no := true, false
	sh, err := x.s.CreateShare(ctx, ShareRequest{Name: "data", Volume: "secret", Path: "/data", NFSClients: nfs, NFSWait: &yes})
	if err != nil || !sh.NFSWait {
		t.Fatalf("CreateShare = %+v, %v", sh, err)
	}
	if sh, err = x.s.UpdateShare(ctx, "data", ShareRequest{Volume: "secret", Path: "/data", NFSClients: nfs}); err != nil || !sh.NFSWait {
		t.Fatalf("UpdateShare, left out = %+v, %v", sh, err)
	}
	if _, err := x.s.LockVolume(ctx, tok, "secret"); err != nil {
		t.Fatal(err)
	}
	read := func() error {
		t.Helper()
		gs, err := x.s.HostGrants(ctx, netip.MustParseAddr("10.1.2.3"))
		if err != nil || len(gs) != 1 {
			t.Fatalf("HostGrants = %+v, %v", gs, err)
		}
		_, err = gs[0].Volume.List(ctx, "/data")
		return err
	}
	if err := read(); !errors.Is(err, vfs.ErrVolumeLockedWait) {
		t.Fatalf("waiting: %v", err)
	}
	if sh, err = x.s.UpdateShare(ctx, "data", ShareRequest{Volume: "secret", Path: "/data", NFSClients: nfs, NFSWait: &no}); err != nil || sh.NFSWait {
		t.Fatalf("UpdateShare, off = %+v, %v", sh, err)
	}
	if err := read(); !errors.Is(err, vfs.ErrVolumeLocked) || errors.Is(err, vfs.ErrVolumeLockedWait) {
		t.Fatalf("not waiting: %v", err)
	}
}
