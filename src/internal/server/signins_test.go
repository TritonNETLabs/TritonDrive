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
	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/guard"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// from is a request from an address over a protocol; browser, if set, is
// the web app's browser cookie.
func from(addr, protocol string, browser ...string) context.Context {
	p := adapter.Peer{Addr: netip.MustParseAddr(addr), Protocol: protocol, Agent: "Mozilla/5.0 Firefox/140.0"}
	if len(browser) > 0 {
		p.Browser = browser[0]
	}
	return adapter.WithPeer(ctx, p)
}

// tooMany checks err refuses a sign-in after many wrong passwords: for the
// account if account is set, else for the address.
func tooMany(t *testing.T, what string, err error, account bool) {
	t.Helper()
	var tm *adapter.TooManyError
	if !errors.As(err, &tm) || tm.Account != account {
		t.Fatalf("%s: %v; want refused after many wrong passwords (for the account: %v)", what, err, account)
	}
}

// TestSignInProtection (ADR-0057): someone guesses alice's password from
// one address. Once they've tried ten, the address is refused even with
// the right password, over every protocol, and alice's account refuses
// places it doesn't know; where she signed in before -- her address, her
// browser elsewhere -- still gets in. An old password retried doesn't
// count. Administrators see it all, are alerted, and lift it.
func TestSignInProtection(t *testing.T) {
	x := newFixture(t)
	x.admin()
	// Before anything goes wrong, the lists are empty, not null: the web
	// app reads their lengths.
	if b, err := json.Marshal(x.s.SignInProtection()); err != nil ||
		!strings.Contains(string(b), `"blocked":[],"protected":[],"recent":[]`) {
		t.Fatalf("a fresh node's sign-in protection: %s %v", b, err)
	}
	if _, err := x.s.CreateUser(ctx, "alice", "alice's password", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.Login(from("192.0.2.7", "web", "alice's laptop"), "alice", "alice's password"); err != nil {
		t.Fatal(err)
	}

	attacker := from("198.51.100.1", "web")
	for i := range guard.Tries {
		if _, _, err := x.s.Login(attacker, "alice", fmt.Sprint("guess ", i)); !errors.Is(err, ErrDenied) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	_, _, err := x.s.Login(attacker, "alice", "alice's password")
	tooMany(t, "the right password from the address that guessed", err, false)
	if err.Error() != "Too many wrong passwords from here. Try again in 60 minutes." {
		t.Errorf("said %q", err)
	}
	tooMany(t, "WebDAV from there", x.s.Authenticate(from("198.51.100.1", "webdav"), "alice", "alice's password"), false)
	tooMany(t, "SFTP from there, as someone else", x.s.Authenticate(from("198.51.100.1", "sftp"), "admin", "correct horse"), false)

	// alice's account refuses new places: the guesses came from one.
	_, _, err = x.s.Login(from("203.0.113.5", "web"), "alice", "alice's password")
	tooMany(t, "alice from a new place", err, true)
	if !strings.HasPrefix(err.Error(), "Too many wrong passwords for this account from new places.") {
		t.Errorf("said %q", err)
	}
	if _, _, err := x.s.Login(from("192.0.2.7", "web"), "alice", "alice's password"); err != nil {
		t.Fatalf("alice at her address: %v", err)
	}
	if _, _, err := x.s.Login(from("203.0.113.6", "web", "alice's laptop"), "alice", "alice's password"); err != nil {
		t.Fatalf("alice's browser somewhere new: %v", err)
	}
	if err := x.s.Authenticate(from("203.0.113.5", "sftp"), "admin", "correct horse"); err != nil {
		t.Fatalf("someone else from a new place: %v", err)
	}

	// What administrators see, and are told.
	p := x.s.SignInProtection()
	if len(p.Blocked) != 1 || p.Blocked[0].Address != "198.51.100.1" || p.Blocked[0].Name != "admin" || p.Blocked[0].Protocol != "sftp" ||
		len(p.Protected) != 1 || p.Protected[0].Name != "alice" || p.Limits.Tries != guard.Tries || p.Limits.BlockMinutes != 60 {
		t.Fatalf("SignInProtection = %+v", p)
	}
	if len(p.Recent) == 0 || !p.Recent[0].Refused || p.Recent[0].Protocol != "web" || p.Recent[0].Address != "203.0.113.5" {
		t.Errorf("the latest try = %+v", p.Recent[0])
	}
	c, ok := x.s.signInAlert()
	if !ok || c.title != "Someone is guessing passwords" || c.page != "settings" || c.urgent ||
		c.text != "Blocked after many wrong passwords: 198.51.100.1. Refusing sign-ins from new places, while someone guesses their password: alice. "+
			"Settings lists them under Sign-in protection, where you can lift each." {
		t.Errorf("the alert: %+v, %v", c, ok)
	}

	// Lifting both.
	if err := x.s.Unblock(ctx, "a.b.c.d", "admin"); !errors.Is(err, ErrInvalid) {
		t.Errorf("unblocking nonsense: %v", err)
	}
	if err := x.s.Unblock(ctx, "198.51.100.1", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Unblock(ctx, "198.51.100.1", "admin"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unblocking twice: %v", err)
	}
	if err := x.s.LiftProtection(ctx, "Alice", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, ok := x.s.signInAlert(); ok {
		t.Error("still alerting once lifted")
	}
	if _, _, err := x.s.Login(attacker, "alice", "alice's password"); err != nil {
		t.Fatalf("after lifting: %v", err)
	}

	// An app retrying an old password doesn't block its address.
	dav := from("198.51.100.9", "webdav")
	for range 3 * guard.Tries {
		if err := x.s.Authenticate(dav, "alice", "alice's old password"); !errors.Is(err, adapter.ErrDenied) {
			t.Fatalf("the old password: %v", err)
		}
	}
	if err := x.s.Authenticate(dav, "alice", "alice's password"); err != nil {
		t.Fatalf("after an old password many times: %v", err)
	}

	// Counted for Prometheus.
	fams, err := x.s.Metrics().Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range fams {
		for _, m := range f.GetMetric() {
			key := f.GetName()
			for _, l := range m.GetLabel() {
				key += "/" + l.GetValue()
			}
			got[key] = m.GetCounter().GetValue() + m.GetGauge().GetValue()
		}
	}
	if got["tritondrive_signin_wrong_passwords_total/web"] != guard.Tries || got["tritondrive_signin_refused_total/web"] != 2 ||
		got["tritondrive_signin_wrong_passwords_total/webdav"] != 3*guard.Tries || got["tritondrive_signin_refused_total/sftp"] != 1 ||
		got["tritondrive_signin_blocked_addresses"] != 0 {
		t.Errorf("metrics: %v", got)
	}
}

// TestSignInProtectionCountsEveryPassword: wrong passwords count wherever
// TritonDrive asks for one -- asked for again, a current one changed, a
// private volume opened -- and wrong recovery keys or passphrases when
// unlocking after a restart, for the address alone.
func TestSignInProtectionCountsEveryPassword(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	// The administrator signs in where they work.
	if _, _, err := x.s.Login(from("192.0.2.1", "web"), "admin", "correct horse"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.LockVolume(ctx, tok, "secret"); err != nil {
		t.Fatal(err)
	}
	at := from("198.51.100.2", "web")
	if _, err := x.s.AddRecoveryKey(at, tok, "not it", "safe"); !errors.Is(err, ErrDenied) {
		t.Fatalf("asked again, wrong: %v", err)
	}
	if _, _, err := x.s.ChangePassword(at, tok, "not it either", "a new password"); !errors.Is(err, ErrDenied) {
		t.Fatalf("changing, wrong: %v", err)
	}
	if _, err := x.s.OpenVolume(at, tok, "secret", "nor this"); !errors.Is(err, ErrDenied) {
		t.Fatalf("opening, wrong: %v", err)
	}
	if n := len(x.s.SignInProtection().Recent); n != 3 {
		t.Fatalf("%d wrong passwords counted; want 3", n)
	}
	for i := range guard.Tries - 3 {
		x.s.VerifyPassword(at, "admin", fmt.Sprint("guess ", i))
	}
	_, err := x.s.OpenVolume(at, tok, "secret", "correct horse")
	tooMany(t, "opening with the right password from there", err, false)
	// Ten wrong from a place they don't know: their account refuses new
	// places, not theirs.
	_, err = x.s.OpenVolume(from("203.0.113.1", "web"), tok, "secret", "correct horse")
	tooMany(t, "opening from a new place", err, true)
	if _, err := x.s.OpenVolume(from("192.0.2.1", "web"), tok, "secret", "correct horse"); err != nil {
		t.Fatalf("opening where they work: %v", err)
	}

	// Unlocking after a restart.
	work := from("192.0.2.1", "web")
	rk, err := x.s.AddRecoveryKey(work, tok, "correct horse", "safe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(work, tok, "correct horse", SecurityChoice{Level: keys.LevelAdmin}); err != nil {
		t.Fatal(err)
	}
	if r := waitRotation(t, x.s); r.Error != "" || r.Stage != RotateDone {
		t.Fatalf("the rotation: %+v", r)
	}
	x.restart()
	x.mustBeLocked()
	guesser := from("198.51.100.3", "web")
	for i := range guard.Tries {
		if err := x.s.UnlockWithSecret(guesser, fmt.Sprint("passphrase guess ", i)); !errors.Is(err, ErrDenied) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	tooMany(t, "the right recovery key from there", x.s.UnlockWithSecret(guesser, rk.Key), false)
	x.mustBeLocked()
	if p := x.s.SignInProtection(); len(p.Protected) != 0 {
		t.Fatalf("an account refuses, for recovery keys: %+v", p.Protected)
	}
	if err := x.s.UnlockWithSecret(work, rk.Key); err != nil || x.s.Locked() {
		t.Fatalf("from elsewhere: %v", err)
	}
}

// TestSignInProtectionKnowsCachedPlaces (ADR-0057): WebDAV and SFTP keep
// a right password a while, and a sign-in they take from that memory
// still makes the address one the account knows. Found on the bench: an
// SFTP client that only ever signed in that way was refused as new.
func TestSignInProtectionKnowsCachedPlaces(t *testing.T) {
	x := newFixture(t)
	x.admin()
	if _, err := x.s.CreateUser(ctx, "alice", "alice's password", false); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Authenticate(from("192.0.2.1", "webdav"), "alice", "alice's password"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Authenticate(from("192.0.2.2", "sftp"), "alice", "alice's password"); err != nil { // remembered
		t.Fatal(err)
	}
	for i := range guard.Tries {
		addr := fmt.Sprintf("203.0.113.%d", i+1)
		if err := x.s.Authenticate(from(addr, "sftp"), "alice", fmt.Sprintf("guess %d", i)); !errors.Is(err, adapter.ErrDenied) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	tooMany(t, "a new place", x.s.Authenticate(from("203.0.113.99", "sftp"), "alice", "alice's password"), true)
	if err := x.s.Authenticate(from("192.0.2.2", "sftp"), "alice", "alice's password"); err != nil {
		t.Fatalf("where she signed in from memory: %v", err)
	}
}

// TestSessions (ADR-0057): someone sees where they're signed in -- when,
// from where, in what browser -- and signs one session out, or all but
// this one. An administrator signs a user out everywhere.
func TestSessions(t *testing.T) {
	x := newFixture(t)
	x.admin()
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	laptop := adapter.WithPeer(ctx, adapter.Peer{Addr: netip.MustParseAddr("192.0.2.7"), Protocol: "web", Agent: "Firefox on the laptop"})
	phone := adapter.WithPeer(ctx, adapter.Peer{Addr: netip.MustParseAddr("2001:db8::7"), Protocol: "web", Agent: "Safari on the phone"})
	t1, _, err := x.s.Login(laptop, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}
	start := x.clock.now()
	x.clock.advance(time.Minute)
	t2, _, err := x.s.Login(phone, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}
	list, err := x.s.Sessions(ctx, t1)
	if err != nil || len(list) != 2 {
		t.Fatalf("Sessions = %+v, %v", list, err)
	}
	if p := list[0]; p.Current || p.Address != "2001:db8::7" || p.Agent != "Safari on the phone" || p.Kind != "password" || !p.Used.Equal(start.Add(time.Minute)) {
		t.Errorf("the phone's = %+v", p)
	}
	if l := list[1]; !l.Current || l.Address != "192.0.2.7" || !l.Created.Equal(start) || l.ID == list[0].ID || len(l.ID) != 16 {
		t.Errorf("the laptop's = %+v", l)
	}

	// Used again a while later, from elsewhere: when and where are kept.
	x.clock.advance(touchEvery)
	if _, err := x.s.Session(adapter.WithPeer(ctx, adapter.Peer{Addr: netip.MustParseAddr("203.0.113.9"), Protocol: "web"}), t1); err != nil {
		t.Fatal(err)
	}
	list, _ = x.s.Sessions(ctx, t1)
	if l := list[0]; !l.Current || l.Address != "203.0.113.9" || !l.Used.Equal(x.clock.now()) {
		t.Errorf("after use = %+v", l)
	}

	// The phone signed out from the laptop.
	phoneID := list[1].ID
	if current, err := x.s.SignOut(ctx, t1, phoneID); err != nil || current {
		t.Fatalf("SignOut = %v, %v", current, err)
	}
	if _, err := x.s.Session(ctx, t2); !errors.Is(err, ErrDenied) {
		t.Fatalf("the phone's session: %v", err)
	}
	if _, err := x.s.SignOut(ctx, t1, phoneID); !errors.Is(err, ErrNotFound) {
		t.Errorf("signing out twice: %v", err)
	}

	// All but this one.
	t3, _, _ := x.s.Login(phone, "bob", "bob's password")
	t4, _, _ := x.s.Login(phone, "bob", "bob's password")
	if n, err := x.s.SignOutElsewhere(ctx, t1); err != nil || n != 2 {
		t.Fatalf("SignOutElsewhere = %d, %v", n, err)
	}
	for _, tok := range []string{t3, t4} {
		if _, err := x.s.Session(ctx, tok); !errors.Is(err, ErrDenied) {
			t.Fatalf("another session: %v", err)
		}
	}
	if _, err := x.s.Session(ctx, t1); err != nil {
		t.Fatalf("this one: %v", err)
	}

	// This one too.
	list, _ = x.s.Sessions(ctx, t1)
	if current, err := x.s.SignOut(ctx, t1, list[0].ID); err != nil || !current {
		t.Fatalf("signing this one out: %v, %v", current, err)
	}
	if _, err := x.s.Sessions(ctx, t1); !errors.Is(err, ErrDenied) {
		t.Fatalf("after: %v", err)
	}

	// An administrator signs bob out everywhere.
	t5, _, _ := x.s.Login(laptop, "bob", "bob's password")
	x.s.Login(phone, "bob", "bob's password")
	if n, err := x.s.SignOutEverywhere(ctx, "bob"); err != nil || n != 2 {
		t.Fatalf("SignOutEverywhere = %d, %v", n, err)
	}
	if _, err := x.s.Session(ctx, t5); !errors.Is(err, ErrDenied) {
		t.Fatal("bob is still signed in")
	}
	if _, err := x.s.SignOutEverywhere(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Errorf("signing nobody out: %v", err)
	}
	// Shares still take his password.
	if err := x.s.Authenticate(laptop, "bob", "bob's password"); err != nil {
		t.Fatal(err)
	}
}
