package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// actingFrom is a request by name from addr, in a browser.
func actingFrom(name, addr string) context.Context {
	p := adapter.Peer{Addr: netip.MustParseAddr(addr), Protocol: "web", Agent: "Mozilla/5.0 Firefox/140.0"}
	return Acting(adapter.WithPeer(ctx, p), name)
}

// audit lists every entry, the newest first.
func (x *fixture) audit(q AuditQuery) []AuditEntry {
	x.t.Helper()
	es, _, err := x.s.Audit(ctx, q)
	if err != nil {
		x.t.Fatal(err)
	}
	return es
}

// latest is the newest entry.
func (x *fixture) latest() AuditEntry {
	x.t.Helper()
	es := x.audit(AuditQuery{Limit: 1})
	if len(es) == 0 {
		x.t.Fatal("the audit log is empty")
	}
	return es[0]
}

// texts lists entries' sentences, the newest first.
func texts(es []AuditEntry) []string {
	out := []string{}
	for _, e := range es {
		out = append(out, e.Text)
	}
	return out
}

// TestAuditLog (ADR-0059): an administrator's changes are recorded with who,
// where from and what changed, a password's value never; a change that
// changes nothing is noted, not recorded. Entries are picked by who, area
// and text, a page at a time, and kept a year.
func TestAuditLog(t *testing.T) {
	x := newFixture(t)
	x.admin()
	if got := texts(x.audit(AuditQuery{})); fmt.Sprint(got) != "[Signed in with a password. Set up TritonDrive, with administrator admin.]" {
		t.Fatalf("after setup: %q", got)
	}
	if e := x.latest(); e.By != "admin" || e.Area != AreaSignIns || e.Action != "sign-in" {
		t.Errorf("the setup's sign-in: %+v", e)
	}

	a := actingFrom("admin", "192.0.2.1")
	if _, err := x.s.CreateUser(a, "alice", "hunter2-alice", false); err != nil {
		t.Fatal(err)
	}
	if n, unchanged := Recorded(a); n != 1 || unchanged {
		t.Errorf("recorded %d, unchanged %v; want 1 entry", n, unchanged)
	}
	e := x.latest()
	if e.By != "admin" || e.Address != "192.0.2.1" || e.Protocol != "web" || e.Agent != "Mozilla/5.0 Firefox/140.0" ||
		e.Area != AreaUsers || e.Action != "user.add" || e.Text != "Added user alice." || e.About != "alice" || len(e.Changes) != 0 {
		t.Errorf("adding alice: %+v", e)
	}
	yes, pw := true, "s3cret-new-one"
	if err := x.s.UpdateUser(a, "alice", UserUpdate{Admin: &yes, Password: &pw}); err != nil {
		t.Fatal(err)
	}
	e = x.latest()
	if e.Text != "Changed alice's password, and made alice an administrator." ||
		fmt.Sprint(e.Changes) != "[{Password  } {Administrator no yes}]" {
		t.Errorf("changing alice: %q %v", e.Text, e.Changes)
	}
	// Nothing to change: noted, not recorded.
	same := actingFrom("admin", "192.0.2.1")
	if err := x.s.UpdateUser(same, "alice", UserUpdate{Admin: &yes}); err != nil {
		t.Fatal(err)
	}
	if n, unchanged := Recorded(same); n != 0 || !unchanged {
		t.Errorf("making an administrator an administrator: recorded %d, unchanged %v", n, unchanged)
	}

	// A share's changes, from what to what.
	x.pool(1)
	if _, err := x.s.CreateVolume(a, "family", "single", 0); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Text != "Added volume family." || fmt.Sprint(e.Changes) != "[{Protection  Single copy} {Quota  none}]" {
		t.Errorf("adding a volume: %q %v", e.Text, e.Changes)
	}
	photos := ShareRequest{Name: "photos", Volume: "family", Path: "/photos", Access: []Access{{User: "alice", Writable: true}}}
	if _, err := x.s.CreateShare(a, photos); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Text != "Added share photos on volume family." || e.Area != AreaShares || e.Changes[1] != (Change{What: "Folder", To: "/photos"}) {
		t.Errorf("adding a share: %q %v", e.Text, e.Changes)
	}
	photos.Access = []Access{{User: "alice"}, {User: "admin", Writable: true}}
	if _, err := x.s.UpdateShare(a, "photos", photos); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Text != "Changed share photos." ||
		fmt.Sprint(e.Changes) != "[{Users alice (read and write) admin (read and write), alice (read only)}]" {
		t.Errorf("changing a share: %q %v", e.Text, e.Changes)
	}
	if err := x.s.SetVolumeQuota(a, "family", 1<<30); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); fmt.Sprint(e.Changes) != "[{Quota none 1.00 GB}]" {
		t.Errorf("a new quota: %v", e.Changes)
	}

	// No secret is written down.
	raw, _ := json.Marshal(x.audit(AuditQuery{}))
	for _, secret := range []string{"hunter2-alice", pw, "correct horse"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the audit log holds a password: %s", raw)
		}
	}

	// Picking entries.
	if got := texts(x.audit(AuditQuery{Area: AreaShares})); fmt.Sprint(got) != "[Changed share photos. Added share photos on volume family.]" {
		t.Errorf("shares: %q", got)
	}
	if got := x.audit(AuditQuery{By: "Admin", Search: "ALICE"}); len(got) != 4 {
		t.Errorf("by admin, about alice: %q", texts(got))
	}
	if got := x.audit(AuditQuery{Search: "192.0.2.1"}); len(got) != 6 {
		t.Errorf("from 192.0.2.1: %q", texts(got))
	}
	page, more, err := x.s.Audit(ctx, AuditQuery{Limit: 2})
	if err != nil || len(page) != 2 || !more {
		t.Fatalf("a page: %d, more %v, %v", len(page), more, err)
	}
	next, _, err := x.s.Audit(ctx, AuditQuery{Before: page[1].ID, Limit: 2})
	if err != nil || len(next) != 2 || next[0].ID >= page[1].ID {
		t.Errorf("the next page: %+v, %v", next, err)
	}
	if _, _, err := x.s.Audit(ctx, AuditQuery{Area: "files"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an area that isn't: %v", err)
	}

	// Kept a year.
	all := len(x.audit(AuditQuery{}))
	x.clock.advance(366 * 24 * time.Hour)
	if _, err := x.s.CreateGroup(a, "staff", []string{"alice"}); err != nil {
		t.Fatal(err)
	}
	x.s.trimAudit(ctx)
	if got := texts(x.audit(AuditQuery{})); fmt.Sprint(got) != "[Added group staff.]" {
		t.Errorf("after a year, of %d entries: %q", all+1, got)
	}
}

// TestMyActivity (ADR-0059): people see what they did and what was done to
// their account, in the last 30 days, since their account was made.
func TestMyActivity(t *testing.T) {
	x := newFixture(t)
	x.admin()
	a := actingFrom("admin", "192.0.2.1")
	if _, err := x.s.CreateUser(a, "alice", "alice's password", false); err != nil {
		t.Fatal(err)
	}
	if err := x.s.DeleteUser(a, "alice"); err != nil {
		t.Fatal(err)
	}
	x.clock.advance(time.Minute)
	alice, err := x.s.CreateUser(a, "alice", "alice's password", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateUser(a, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	x.clock.advance(time.Minute)
	if _, _, err := x.s.Login(from("192.0.2.7", "web"), "alice", "alice's password"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SignOutEverywhere(a, "alice"); err != nil {
		t.Fatal(err)
	}
	mine, err := x.s.MyActivity(ctx, alice)
	if err != nil {
		t.Fatal(err)
	}
	if got := texts(mine); fmt.Sprint(got) != "[Signed alice out everywhere: 1 session. Signed in with a password. Added user alice.]" {
		t.Errorf("alice's activity: %q", got)
	}
	if mine[1].By != "alice" || mine[1].Address != "192.0.2.7" {
		t.Errorf("her sign-in: %+v", mine[1])
	}
	x.clock.advance(31 * 24 * time.Hour)
	if mine, _ := x.s.MyActivity(ctx, alice); len(mine) != 0 {
		t.Errorf("after 31 days: %q", texts(mine))
	}
}

// TestAuditByNodeAndCommandLine (ADR-0059): what sign-in protection
// refuses is recorded by TritonDrive; a sign-in link made on the command
// line, and its use, are recorded.
func TestAuditByNodeAndCommandLine(t *testing.T) {
	x := newFixture(t)
	x.admin()
	for i := range 10 {
		x.s.Login(from("198.51.100.9", "web"), "admin", fmt.Sprintf("guess %d", i))
	}
	es := x.audit(AuditQuery{Search: "198.51.100.9"})
	if len(es) != 1 || es[0].By != "" || es[0].Address != "" || es[0].Action != "sign-in-protection.block" ||
		!strings.HasPrefix(es[0].Text, "Blocked 198.51.100.9 after many wrong passwords, until ") {
		t.Errorf("a block: %+v", es)
	}

	link, err := CreateLoginLink(ctx, LinkTarget{DataDir: x.cfg.DataDir}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	e := x.latest()
	if e.By != "" || e.Protocol != "cli" || e.Action != "login-link.add" || e.Text != "Made a sign-in link for admin on the command line." || e.About != "admin" {
		t.Errorf("a sign-in link: %+v", e)
	}
	if _, _, err := x.s.UseLoginLink(Acting(from("192.0.2.1", "web"), ""), link); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.By != "admin" || e.Address != "192.0.2.1" || e.Text != "Signed in with a sign-in link from the command line." {
		t.Errorf("its use: %+v", e)
	}
}
