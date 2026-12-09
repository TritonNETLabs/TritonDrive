package server

import (
	"errors"
	"fmt"
	"net/netip"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// TestUserIDs: every user gets a user id when made (ADR-0026), and users
// from before then get one when the node starts; ids are never reused.
func TestUserIDs(t *testing.T) {
	x := newFixture(t)
	x.admin()
	bob, _ := x.s.CreateUser(ctx, "bob", "bob password", false)
	if bob.UID != UIDBase+2 {
		t.Fatalf("bob's id = %d", bob.UID)
	}
	// As a user from before ids were for everyone: none, until a restart.
	x.s.update(ctx, func(tx systemstore.Tx) error {
		u, _ := tx.UserByName("bob")
		return tx.SetUserUID(u.ID, 0)
	})
	x.reopen()
	all, _ := x.s.Users(ctx)
	if len(all) != 2 || all[1].Name != "bob" || all[1].UID != UIDBase+3 || all[0].UID != UIDBase+1 {
		t.Fatalf("after a restart = %+v", all)
	}
	x.s.DeleteUser(ctx, "bob")
	cat, _ := x.s.CreateUser(ctx, "cat", "cat password", false)
	if cat.UID != UIDBase+4 {
		t.Fatalf("an id was given twice: %d", cat.UID)
	}
}

// TestGroups: groups with members and group ids never given twice.
func TestGroups(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.SMB = true })
	x.admin()
	x.s.CreateUser(ctx, "bob", "bob password", false)
	x.s.CreateUser(ctx, "amy", "amy password", false)
	ch := x.s.Changed()
	g, err := x.s.CreateGroup(ctx, "staff", []string{"bob", "amy", "bob"})
	if err != nil || g.GID != GIDBase+1 || fmt.Sprint(g.Members) != "[amy bob]" {
		t.Fatalf("CreateGroup = %+v, %v", g, err)
	}
	if !changed(ch) {
		t.Fatal("a new group did not signal a change")
	}
	for name, try := range map[string]func() error{
		"a taken name":    func() error { _, err := x.s.CreateGroup(ctx, "staff", nil); return err },
		"a bad name":      func() error { _, err := x.s.CreateGroup(ctx, "Staff!", nil); return err },
		"a missing user":  func() error { _, err := x.s.CreateGroup(ctx, "ghosts", []string{"nobody"}); return err },
		"members of none": func() error { _, err := x.s.SetGroupMembers(ctx, "nope", nil); return err },
		"members unknown": func() error { _, err := x.s.SetGroupMembers(ctx, "staff", []string{"nobody"}); return err },
	} {
		if err := try(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if g, err := x.s.SetGroupMembers(ctx, "staff", []string{"amy"}); err != nil || fmt.Sprint(g.Members) != "[amy]" {
		t.Fatalf("SetGroupMembers = %+v, %v", g, err)
	}
	if err := x.s.DeleteGroup(ctx, "staff"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.DeleteGroup(ctx, "staff"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting twice: %v", err)
	}
	g, _ = x.s.CreateGroup(ctx, "staff", nil)
	if g.GID != GIDBase+2 {
		t.Fatalf("a group id was given twice: %d", g.GID)
	}
	if all, err := x.s.Groups(ctx); err != nil || len(all) != 1 || all[0].Members == nil {
		t.Fatalf("Groups = %+v, %v", all, err)
	}
}

// TestIDsAfterAnImport: users and groups that gave up their ids to an
// import get new ones, above every id the import brought.
func TestIDsAfterAnImport(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.s.update(ctx, func(tx systemstore.Tx) error {
		// As Merge leaves them: imported ids up to 100050 and 200040, a
		// user and a group here that gave theirs up.
		if _, err := tx.CreateUser(systemstore.User{Name: "imported", Created: x.s.now(), UID: 100050}); err != nil {
			return err
		}
		if _, err := tx.CreateUser(systemstore.User{Name: "local", Created: x.s.now()}); err != nil {
			return err
		}
		if _, err := tx.CreateGroup(systemstore.Group{Name: "imported", GID: 200040, Created: x.s.now()}); err != nil {
			return err
		}
		_, err := tx.CreateGroup(systemstore.Group{Name: "local", GID: -200040, Members: []string{"local"}, Created: x.s.now()})
		return err
	})
	if err := x.s.ensureIDs(ctx); err != nil {
		t.Fatal(err)
	}
	x.s.view(ctx, func(tx systemstore.Tx) error {
		if u, _ := tx.UserByName("local"); u.UID != 100051 {
			t.Errorf("local user's new id = %d", u.UID)
		}
		if g, _ := tx.Group("local"); g.GID != 200041 || fmt.Sprint(g.Members) != "[local]" {
			t.Errorf("local group's new id = %+v", g)
		}
		return nil
	})
	if u, _ := x.s.CreateUser(ctx, "next", "next password", false); u.UID != 100052 {
		t.Fatalf("next user's id = %d", u.UID)
	}
}

// TestGrantsActAsTheirUsers: a user's grants carry their id and their
// groups' ids; NFS clients act as the user their network names, or nobody;
// Samba is told every group with its members (ADR-0026).
func TestGrantsActAsTheirUsers(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.NFSPort = 2049; c.SMB = true })
	x.admin()
	x.pool(2)
	x.s.CreateVolume(ctx, "v", "mirror", 0)
	bob, _ := x.s.CreateUser(ctx, "bob", "bob password", false)
	staff, _ := x.s.CreateGroup(ctx, "staff", []string{"bob"})
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "media", Volume: "v", Path: "/media", Access: []Access{{User: "bob", Writable: true}},
		NFSClients: []NFSAccess{{Network: "10.0.0.0/8", User: "bob"}, {Network: "192.168.1.0/24"}}}); err != nil {
		t.Fatal(err)
	}
	gs, err := x.s.Grants(ctx, "bob")
	if err != nil || len(gs) != 1 || gs[0].Actor.User != bob.UID || fmt.Sprint(gs[0].Actor.Groups) != fmt.Sprint([]int64{staff.GID}) || gs[0].Actor.System {
		t.Fatalf("bob's grants = %+v, %v", gs, err)
	}
	if sh, _ := x.s.Share(ctx, "media"); len(sh.NFSClients) != 2 || sh.NFSClients[0].User != "bob" || sh.NFSClients[1].User != "" {
		t.Fatalf("NFS clients = %+v", sh.NFSClients)
	}
	if hg, _ := x.s.HostGrants(ctx, netip.MustParseAddr("10.1.2.3")); len(hg) != 1 || hg[0].Actor.User != bob.UID || len(hg[0].Actor.Groups) != 1 {
		t.Fatalf("a network acting as bob = %+v", hg)
	}
	if hg, _ := x.s.HostGrants(ctx, netip.MustParseAddr("192.168.1.9")); len(hg) != 1 || hg[0].Actor.User != 0 || hg[0].Actor.System {
		t.Fatalf("a network acting as nobody = %+v", hg)
	}
	if _, err := x.s.UpdateShare(ctx, "media", ShareRequest{Volume: "v", Path: "/media", NFSClients: []NFSAccess{{Network: "10.0.0.0/8", User: "ghost"}}}); err == nil {
		t.Fatal("NFS clients acting as a user who does not exist")
	}
	if sg, err := x.s.ShareGrant(ctx, "media"); err != nil || !sg.Actor.System || sg.Writable {
		t.Fatalf("Samba's root lookups = %+v, %v", sg, err)
	}
	groups, err := x.s.SMBGroups(ctx)
	if err != nil || len(groups) != 1 || groups[0].GID != staff.GID || fmt.Sprint(groups[0].Members) != "[bob]" {
		t.Fatalf("SMBGroups = %+v, %v", groups, err)
	}
}
