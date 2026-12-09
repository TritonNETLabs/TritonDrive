package scenarios

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// Sign-in protection (ADR-0057). The runner signs in as if from other
// addresses, which TritonDrive learns from X-Forwarded-For: it trusts the
// bench's network as its proxy (TD_TRUSTED_PROXIES). The addresses are
// documentation ones (RFC 5737, RFC 3849), so a block stops no other
// scenario, and each scenario lifts what it caused at its end. Passwords
// are the scenario's own and never in what it logs. WebDAV's answer for a
// share that isn't there tells signed in (404) from refused (401, 429).

// TestSmokeSignInBlocksAnAddress: ten wrong passwords from one address,
// each for another user name, and that address is refused for a while,
// even with the right password: in the web app and over WebDAV, with how
// long to wait. Elsewhere the same password works. An administrator sees
// the address blocked and unblocks it. Over SFTP, from the client's own
// address, the same: ten wrong passwords and the right one is refused
// too, until an administrator unblocks the address.
func TestSmokeSignInBlocksAnAddress(t *testing.T) {
	r := bench.Start(t, "smoke", "signin", "blocks an address")
	ctx := r.Ctx
	const user, guesser, elsewhere = "guessed", "198.51.100.7", "198.51.100.8"
	pw := runner.NewPassword()
	if err := r.B.API(ctx, "POST", "/api/users", map[string]any{"name": user, "password": pw}, nil); err != nil {
		r.Fatalf("making the user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if p, err := r.B.SignInProtection(ctx); err == nil {
			for _, b := range p.Blocked {
				if b.Name == user || strings.HasPrefix(b.Name, "nobody") {
					r.B.Unblock(ctx, b.Address)
				}
			}
		}
		r.B.LiftProtection(ctx, user)
		r.B.API(ctx, "DELETE", "/api/users/"+user, nil, nil)
	})

	p, err := r.B.SignInProtection(ctx)
	if err != nil {
		r.Fatalf("reading sign-in protection: %v", err)
	}
	if len(p.Proxies.Trusted) == 0 || p.Proxies.Untrusted != "" {
		r.Fatalf("proxies: trusted %v, untrusted %q; want the bench's network trusted", p.Proxies.Trusted, p.Proxies.Untrusted)
	}

	// Ten wrong passwords from one address, each for another name.
	from := r.B.Browser(guesser, runner.Firefox)
	for i := range 10 {
		if _, err := from.SignIn(ctx, fmt.Sprintf("nobody%d", i), runner.NewPassword()); !answered(err, http.StatusUnauthorized, "denied") {
			r.Fatalf("wrong password %d: %v, want 401 denied", i+1, err)
		}
	}
	if _, err := from.SignIn(ctx, user, pw); !answered(err, http.StatusTooManyRequests, "too_many") || !strings.Contains(err.Error(), "Too many wrong passwords from here") {
		r.Fatalf("the right password from the blocked address: %v, want 429 too_many", err)
	}
	status, wait, err := from.DAV(ctx, "no-such-share", user, pw)
	if err != nil || status != http.StatusTooManyRequests {
		r.Fatalf("WebDAV from the blocked address: %d (%v), want 429", status, err)
	}
	if s, _ := strconv.Atoi(wait); s < 50*60 || s > 60*60 {
		r.Errorf("WebDAV's Retry-After is %q seconds, want about an hour", wait)
	}

	// Elsewhere the same password works.
	if _, err := r.B.Browser(elsewhere, runner.Firefox).SignIn(ctx, user, pw); err != nil {
		r.Fatalf("signing in elsewhere: %v", err)
	}
	if status, _, err := r.B.Browser(elsewhere, "").DAV(ctx, "no-such-share", user, pw); err != nil || status != http.StatusNotFound {
		r.Fatalf("WebDAV elsewhere: %d (%v), want 404 (signed in, no such share)", status, err)
	}

	// The administrator sees the address blocked, and the wrong passwords,
	// and unblocks it.
	if p, err = r.B.SignInProtection(ctx); err != nil {
		r.Fatalf("reading sign-in protection: %v", err)
	}
	b, ok := p.Blocks(guesser)
	if !ok || b.Tries < 10 {
		r.Fatalf("blocked addresses %+v, want %s after 10 tries", p.Blocked, guesser)
	}
	if p.Protects(user) {
		r.Errorf("%s refuses new places, but nobody tried a wrong password for it", user)
	}
	wrong, refused := 0, 0
	for _, w := range p.Recent {
		if w.Address == guesser && w.Protocol == "web" && strings.HasPrefix(w.Name, "nobody") && !w.Refused {
			wrong++
		}
		if w.Address == guesser && w.Name == user && w.Refused {
			refused++
		}
	}
	if wrong != 10 || refused != 2 {
		r.Errorf("latest wrong passwords from %s: %d wrong, %d refused; want 10 and 2 (web app and WebDAV)", guesser, wrong, refused)
	}
	if err := r.B.Unblock(ctx, guesser); err != nil {
		r.Fatalf("unblocking %s: %v", guesser, err)
	}
	if _, err := from.SignIn(ctx, user, pw); err != nil {
		r.Fatalf("signing in once unblocked: %v", err)
	}

	// SFTP, from the client's own address: signed in there once, so ten
	// wrong passwords block the address but leave the account alone.
	if err := r.B.SFTPSignIn(ctx, t, user, pw); err != nil {
		r.Fatalf("signing in over SFTP: %v", err)
	}
	for i := range 10 {
		if err := r.B.SFTPSignIn(ctx, t, user, runner.NewPassword()); !errors.Is(err, runner.ErrSFTPRefused) {
			r.Fatalf("wrong SFTP password %d: %v, want refused", i+1, err)
		}
	}
	if err := r.B.SFTPSignIn(ctx, t, user, pw); !errors.Is(err, runner.ErrSFTPRefused) {
		r.Fatalf("the right SFTP password from the blocked address: %v, want refused", err)
	}
	if p, err = r.B.SignInProtection(ctx); err != nil {
		r.Fatalf("reading sign-in protection: %v", err)
	}
	client := ""
	for _, b := range p.Blocked {
		if b.Name == user && b.Protocol == "sftp" {
			client = b.Address
		}
	}
	if client == "" || p.Protects(user) {
		r.Fatalf("blocked %+v, protected %+v; want the client's address blocked over SFTP, the account not", p.Blocked, p.Protected)
	}
	if err := r.B.Unblock(ctx, client); err != nil {
		r.Fatalf("unblocking %s: %v", client, err)
	}
	if err := r.B.SFTPSignIn(ctx, t, user, pw); err != nil {
		r.Fatalf("signing in over SFTP once unblocked: %v", err)
	}
}

// TestSmokeSignInProtectsAnAccount: ten wrong passwords for one account,
// each from another address, and the account refuses new places for a
// while: the right password from a new address is refused, in the web
// app and over WebDAV. Where it signed in before still works -- the same
// address in another browser, or the same browser at another address.
// An administrator sees the account and lifts it; then a new place works.
func TestSmokeSignInProtectsAnAccount(t *testing.T) {
	r := bench.Start(t, "smoke", "signin", "protects an account")
	ctx := r.Ctx
	const user, home = "guarded", "198.51.100.20"
	pw := runner.NewPassword()
	if err := r.B.API(ctx, "POST", "/api/users", map[string]any{"name": user, "password": pw}, nil); err != nil {
		r.Fatalf("making the user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		r.B.LiftProtection(ctx, user)
		r.B.API(ctx, "DELETE", "/api/users/"+user, nil, nil)
	})

	// They sign in at home, in Firefox.
	firefox := r.B.Browser(home, runner.Firefox)
	if _, err := firefox.SignIn(ctx, user, pw); err != nil {
		r.Fatalf("signing in at home: %v", err)
	}
	if !firefox.Known() {
		r.Fatalf("no td_browser cookie after signing in")
	}

	// Ten wrong passwords, each from another address.
	for i := range 10 {
		addr := fmt.Sprintf("203.0.113.%d", 10+i)
		if _, err := r.B.Browser(addr, "").SignIn(ctx, user, runner.NewPassword()); !answered(err, http.StatusUnauthorized, "denied") {
			r.Fatalf("wrong password %d from %s: %v, want 401 denied", i+1, addr, err)
		}
	}

	// A new place is refused, even with the right password.
	if _, err := r.B.Browser("203.0.113.40", runner.Safari).SignIn(ctx, user, pw); !answered(err, http.StatusTooManyRequests, "too_many") ||
		!strings.Contains(err.Error(), "Too many wrong passwords for this account from new places") {
		r.Fatalf("the right password from a new place: %v, want 429 too_many", err)
	}
	if status, _, err := r.B.Browser("203.0.113.41", "").DAV(ctx, "no-such-share", user, pw); err != nil || status != http.StatusTooManyRequests {
		r.Fatalf("WebDAV from a new place: %d (%v), want 429", status, err)
	}

	// Where they signed in before still works.
	if _, err := r.B.Browser(home, runner.Safari).SignIn(ctx, user, pw); err != nil {
		r.Fatalf("signing in at home in another browser: %v", err)
	}
	if _, err := firefox.At("203.0.113.42").SignIn(ctx, user, pw); err != nil {
		r.Fatalf("signing in from another address in the same browser: %v", err)
	}
	if status, _, err := r.B.Browser(home, "").DAV(ctx, "no-such-share", user, pw); err != nil || status != http.StatusNotFound {
		r.Fatalf("WebDAV at home: %d (%v), want 404 (signed in, no such share)", status, err)
	}

	// The administrator sees the account, and no address blocked; lifts it.
	p, err := r.B.SignInProtection(ctx)
	if err != nil {
		r.Fatalf("reading sign-in protection: %v", err)
	}
	if !p.Protects(user) {
		r.Fatalf("protected accounts %+v, want %s", p.Protected, user)
	}
	for _, b := range p.Blocked {
		if strings.HasPrefix(b.Address, "203.0.113.") {
			r.Errorf("%s is blocked after one wrong password", b.Address)
		}
	}
	if err := r.B.LiftProtection(ctx, user); err != nil {
		r.Fatalf("lifting it: %v", err)
	}
	if _, err := r.B.Browser("203.0.113.43", runner.Safari).SignIn(ctx, user, pw); err != nil {
		r.Fatalf("signing in from a new place once lifted: %v", err)
	}
}

// TestSmokeSignInSessions: someone signed in on a laptop and a phone sees
// both, with where from and which browser, and signs the phone out from
// the laptop; then every other browser at once. An administrator signs
// them out everywhere.
func TestSmokeSignInSessions(t *testing.T) {
	r := bench.Start(t, "smoke", "signin", "sessions")
	ctx := r.Ctx
	const user, laptopAt, phoneAt = "travels", "198.51.100.30", "2001:db8::30"
	pw := runner.NewPassword()
	if err := r.B.API(ctx, "POST", "/api/users", map[string]any{"name": user, "password": pw}, nil); err != nil {
		r.Fatalf("making the user: %v", err)
	}
	t.Cleanup(func() { r.B.API(context.Background(), "DELETE", "/api/users/"+user, nil, nil) })
	signIn := func(where string, br *runner.Browser) *runner.User {
		r.T.Helper()
		u, err := br.SignIn(ctx, user, pw)
		if err != nil {
			r.Fatalf("signing in on the %s: %v", where, err)
		}
		return u
	}
	signedIn := func(u *runner.User) bool {
		r.T.Helper()
		err := u.API(ctx, "GET", "/api/me", nil, nil)
		if err != nil && !answered(err, http.StatusUnauthorized, "") {
			r.Fatalf("asking who is signed in: %v", err)
		}
		return err == nil
	}
	laptop := signIn("laptop", r.B.Browser(laptopAt, runner.Firefox))
	phoneBrowser := r.B.Browser(phoneAt, runner.Safari)
	phone := signIn("phone", phoneBrowser)

	type session struct {
		ID      string `json:"id"`
		Kind    string `json:"kind"`
		Address string `json:"address"`
		Agent   string `json:"agent"`
		Current bool   `json:"current"`
	}
	var list []session
	if err := laptop.API(ctx, "GET", "/api/me/sessions", nil, &list); err != nil {
		r.Fatalf("listing sessions: %v", err)
	}
	want := []session{{Kind: "password", Address: laptopAt, Agent: runner.Firefox, Current: true}, {Kind: "password", Address: phoneAt, Agent: runner.Safari}}
	if len(list) != 2 {
		r.Fatalf("sessions %+v, want the laptop's and the phone's", list)
	}
	phoneID := ""
	for _, s := range list {
		if s.Address == phoneAt {
			phoneID = s.ID
		}
		match := false
		for _, w := range want {
			match = match || (s.Kind == w.Kind && s.Address == w.Address && s.Agent == w.Agent && s.Current == w.Current)
		}
		if !match || s.ID == "" {
			r.Errorf("session %+v, want one of %+v", s, want)
		}
	}

	// The laptop signs the phone out.
	if err := laptop.API(ctx, "DELETE", "/api/me/sessions/"+phoneID, nil, nil); err != nil {
		r.Fatalf("signing the phone out: %v", err)
	}
	if signedIn(phone) || !signedIn(laptop) {
		r.Fatalf("after signing the phone out: phone signed in %v, laptop %v; want only the laptop", signedIn(phone), signedIn(laptop))
	}

	// Signed in on the phone again; the laptop signs out every other browser.
	phone = signIn("phone", phoneBrowser)
	var out struct {
		SignedOut int `json:"signed_out"`
	}
	if err := laptop.API(ctx, "POST", "/api/me/sessions/sign-out-others", nil, &out); err != nil || out.SignedOut != 1 {
		r.Fatalf("signing out everywhere else: %d (%v), want 1", out.SignedOut, err)
	}
	if signedIn(phone) || !signedIn(laptop) {
		r.Fatalf("after signing out everywhere else: phone signed in %v, laptop %v; want only the laptop", signedIn(phone), signedIn(laptop))
	}

	// An administrator signs them out everywhere.
	if err := r.B.API(ctx, "POST", "/api/users/"+user+"/sign-out", nil, &out); err != nil || out.SignedOut != 1 {
		r.Fatalf("signing %s out everywhere: %d (%v), want 1", user, out.SignedOut, err)
	}
	if signedIn(laptop) {
		r.Fatalf("the laptop is still signed in")
	}
}
