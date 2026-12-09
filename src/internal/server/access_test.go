package server

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

func TestAccessCache(t *testing.T) {
	var c accessCache
	reads := 0
	read := func(name string, err error) func() (string, error) {
		return func() (string, error) { reads++; return name, err }
	}
	ask := func(uid int64, fn func() (string, error)) (string, error) {
		return remember(&c, &c.users, uid, fn)
	}
	if name, err := ask(1, read("bob", nil)); name != "bob" || err != nil || reads != 1 {
		t.Fatalf("first ask = %q, %v after %d reads", name, err, reads)
	}
	if name, _ := ask(1, read("amy", nil)); name != "bob" || reads != 1 {
		t.Fatalf("an answer was not kept: %q after %d reads", name, reads)
	}
	// A refusal is kept; a failure to read is not.
	for range 2 {
		ask(2, read("", adapter.ErrDenied))
		ask(3, read("", errors.New("disk on fire")))
	}
	if reads != 4 {
		t.Fatalf("%d reads for a refusal and a failure asked twice each, want 4", reads)
	}
	if _, err := ask(2, read("cat", nil)); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("a kept refusal = %v", err)
	}
	// A change forgets every answer.
	c.changed()
	if name, _ := ask(1, read("amy", nil)); name != "amy" {
		t.Fatalf("after a change: %q", name)
	}
	// An answer read while a change was made is not kept.
	ask(4, func() (string, error) { c.changed(); return "old", nil })
	if name, _ := ask(4, read("new", nil)); name != "new" {
		t.Fatalf("an answer a change overtook was kept: %q", name)
	}
}

// TestShareAccessChangesAtOnce: what share requests ask is kept, and the
// next request after any change is answered as things are now (ADR-0020).
func TestShareAccessChangesAtOnce(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.NFSPort = 2049; c.SMB = true })
	s := x.s
	x.admin()
	x.pool(1)
	if _, err := s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	bob, _ := s.CreateUser(ctx, "bob", "bob password", false)
	staff, _ := s.CreateGroup(ctx, "staff", []string{"bob"})
	media := ShareRequest{Name: "media", Volume: "v", Path: "/media", Access: []Access{{User: "bob", Writable: true}},
		NFSClients: []NFSAccess{{Network: "10.0.0.0/8", User: "bob"}}}
	if _, err := s.CreateShare(ctx, media); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetSMBPassword(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	host := netip.MustParseAddr("10.1.2.3")
	grants := func() []adapter.Grant {
		t.Helper()
		gs, err := s.Grants(ctx, "bob")
		if err != nil {
			t.Fatal(err)
		}
		return gs
	}

	gs := grants()
	if len(gs) != 1 || !gs[0].Writable || len(gs[0].Actor.Groups) != 1 || gs[0].Actor.Groups[0] != staff.GID {
		t.Fatalf("bob's grants = %+v", gs)
	}
	if _, ok := s.access.grants["bob"]; !ok {
		t.Fatal("bob's grants were not kept")
	}
	gs[0].Writable = false
	if gs := grants(); !gs[0].Writable {
		t.Fatal("a caller's change to its grants reached the kept ones")
	}

	// A grant made read-only.
	media.Access[0].Writable = false
	if _, err := s.UpdateShare(ctx, "media", media); err != nil {
		t.Fatal(err)
	}
	if gs := grants(); len(gs) != 1 || gs[0].Writable {
		t.Fatalf("after the grant became read-only = %+v", gs)
	}
	// A member leaving a group.
	if _, err := s.SetGroupMembers(ctx, "staff", nil); err != nil {
		t.Fatal(err)
	}
	if gs := grants(); len(gs[0].Actor.Groups) != 0 {
		t.Fatalf("bob still acts in the group he left: %+v", gs[0].Actor)
	}
	// An SMB password cleared.
	if name, err := s.SMBUser(ctx, bob.UID); name != "bob" || err != nil {
		t.Fatalf("SMBUser = %q, %v", name, err)
	}
	if err := s.ClearSMBPassword(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SMBUser(ctx, bob.UID); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("a cleared SMB password still acts: %v", err)
	}
	// NFS clients removed.
	if hg, _ := s.HostGrants(ctx, host); len(hg) != 1 {
		t.Fatalf("HostGrants = %+v", hg)
	}
	media.NFSClients = nil
	if _, err := s.UpdateShare(ctx, "media", media); err != nil {
		t.Fatal(err)
	}
	if hg, _ := s.HostGrants(ctx, host); len(hg) != 0 {
		t.Fatalf("NFS clients the share no longer lists = %+v", hg)
	}
	// Volumes made, changed or deleted.
	for _, c := range []struct {
		what   string
		change func() error
	}{
		{"made", func() error { _, err := s.CreateVolume(ctx, "w", "single", 0); return err }},
		{"given a quota", func() error { return s.SetVolumeQuota(ctx, "w", 1<<30) }},
		{"given a snapshot schedule", func() error { return s.SetSnapshotPolicy(ctx, "w", vfs.Policy{Hourly: 2}) }},
		{"deleted", func() error { return s.DeleteVolume(ctx, "w") }},
	} {
		grants()
		if err := c.change(); err != nil {
			t.Fatalf("a volume %s: %v", c.what, err)
		}
		if len(s.access.grants) != 0 {
			t.Fatalf("a volume %s: the grants were kept", c.what)
		}
	}
	// A share deleted.
	if _, err := s.ShareGrant(ctx, "media"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteShare(ctx, "media"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ShareGrant(ctx, "media"); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("Samba's lookups in a deleted share: %v", err)
	}
	if gs := grants(); len(gs) != 0 {
		t.Fatalf("grants to a deleted share = %+v", gs)
	}
}
