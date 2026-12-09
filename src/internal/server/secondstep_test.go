package server

import (
	"bytes"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/guard"
	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/totp"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// code is the code an app with secret shows now.
func (x *fixture) code(secret []byte) string { return totp.Code(secret, totp.Step(x.clock.now())) }

// wrongCode is a code that isn't secret's, now or either side.
func (x *fixture) wrongCode(secret []byte) string {
	now := totp.Step(x.clock.now())
	for i := 0; ; i++ {
		c := fmt.Sprintf("%06d", i)
		if c != totp.Code(secret, now-1) && c != totp.Code(secret, now) && c != totp.Code(secret, now+1) {
			return c
		}
	}
}

// turnOnSecond turns on a second step through a session, as the web app
// does, and returns the app's secret and the recovery codes.
func turnOnSecond(t *testing.T, x *fixture, tok, password string) ([]byte, []string) {
	t.Helper()
	st, err := x.s.StartSecondStep(ctx, tok, password)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(st.Secret)
	if err != nil || len(secret) != totp.SecretSize {
		t.Fatalf("the secret %q: %v", st.Secret, err)
	}
	codes, err := x.s.ConfirmSecondStep(ctx, tok, x.code(secret))
	if err != nil || len(codes) != recoveryCount {
		t.Fatalf("turning it on: %d recovery codes, %v", len(codes), err)
	}
	return secret, codes
}

// needCode checks err asks for a second step -- to set one up, if setup --
// and returns the sign-in waiting for it.
func needCode(t *testing.T, what string, err error, setup bool) string {
	t.Helper()
	var n *NeedSecondStep
	if !errors.As(err, &n) || n.Pending == "" || n.Setup != setup {
		t.Fatalf("%s: %v; want a second step (to set up: %v)", what, err, setup)
	}
	return n.Pending
}

// TestSecondStep (ADR-0058): bob adds an authenticator app. His other
// browsers are signed out; signing in then takes his password and a code,
// each code once, or a recovery code once; wrong codes end the sign-in
// after a few. His password alone no longer opens his locked private
// volume, nor works over WebDAV. After a restart it still unlocks the
// node, and the code signs him in.
func TestSecondStep(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	atok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "secret", Path: "/docs", Access: []Access{{User: "bob", Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	data := []byte("the plans")
	x.write("secret", "docs/plans.txt", data)
	if _, err := x.s.AddRecoveryKey(ctx, atok, "correct horse", "safe"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, atok, "correct horse", SecurityChoice{Level: keys.LevelAdmin, Also: []string{keys.AlsoUsers}}); err != nil {
		t.Fatal(err)
	}
	if r := waitRotation(t, x.s); r.Error != "" || r.Stage != RotateDone {
		t.Fatalf("the rotation: %+v", r)
	}
	tok, _, err := x.s.Login(ctx, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := x.s.Login(ctx, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}

	// Turning it on takes his password, then the app's first code.
	if _, err := x.s.StartSecondStep(ctx, tok, "not bob's password"); !errors.Is(err, ErrDenied) || err.Error() != "Your password is wrong." {
		t.Fatalf("started with a wrong password: %v", err)
	}
	st, err := x.s.StartSecondStep(ctx, tok, "bob's password")
	if err != nil || !strings.HasPrefix(st.QR, "data:image/png;base64,") || !strings.HasPrefix(st.URI, "otpauth://totp/TritonDrive:bob?") {
		t.Fatalf("StartSecondStep = %+v, %v", st, err)
	}
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(st.Secret)
	if _, err := x.s.ConfirmSecondStep(ctx, tok, x.wrongCode(secret)); !errors.Is(err, ErrDenied) {
		t.Fatalf("confirmed with a wrong code: %v", err)
	}
	if s, _ := x.s.SecondStep(ctx, tok); s.On {
		t.Fatal("on before a right code")
	}
	codes, err := x.s.ConfirmSecondStep(ctx, tok, x.code(secret))
	if err != nil || len(codes) != 10 || len(codes[0]) != len("abcd-efgh-jkmn") {
		t.Fatalf("ConfirmSecondStep = %q, %v", codes, err)
	}
	if s, err := x.s.SecondStep(ctx, tok); err != nil || !s.On || s.RecoveryLeft != 10 || s.Required {
		t.Fatalf("SecondStep = %+v, %v", s, err)
	}
	if _, err := x.s.Session(ctx, other); !errors.Is(err, ErrDenied) {
		t.Error("a browser signed in without the second step lives on")
	}
	if _, err := x.s.Session(ctx, tok); err != nil {
		t.Fatal("the browser that turned it on was signed out:", err)
	}
	users, _ := x.s.Users(ctx)
	for _, u := range users {
		if u.SecondStep != (u.Name == "bob") {
			t.Errorf("%s: second step %v", u.Name, u.SecondStep)
		}
	}

	// His password alone: no session, no private volume, no WebDAV.
	if _, err := x.s.LockVolume(ctx, atok, "secret"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Authenticate(from("192.0.2.7", "webdav"), "bob", "bob's password"); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("WebDAV took bob's password: %v", err)
	}
	_, _, err = x.s.Login(ctx, "bob", "bob's password")
	pending := needCode(t, "his password", err, false)
	if _, err := x.read("secret", "docs/plans.txt"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("the password alone opened the volume: %v", err)
	}
	if _, err := x.s.SignInSetup(ctx, pending); !errors.Is(err, ErrInvalid) {
		t.Errorf("a new app for a sign-in that needs a code: %v", err)
	}
	// The code he turned it on with doesn't work again; the next does.
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, x.code(secret)); !errors.Is(err, ErrDenied) {
		t.Fatalf("the same code again: %v", err)
	}
	x.clock.advance(totp.Period)
	tok2, u, more, err := x.s.FinishSignIn(ctx, pending, x.code(secret))
	if err != nil || u.Name != "bob" || !u.SecondStep || more != nil {
		t.Fatalf("FinishSignIn = %+v %q, %v", u, more, err)
	}
	if _, err := x.s.Session(ctx, tok2); err != nil {
		t.Fatal(err)
	}
	if got, err := x.read("secret", "docs/plans.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the volume once signed in: %q, %v", got, err)
	}
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, x.code(secret)); !errors.Is(err, ErrStartAgain) {
		t.Errorf("a finished sign-in used again: %v", err)
	}

	// A recovery code, typed any way, works once.
	_, _, err = x.s.Login(ctx, "bob", "bob's password")
	pending = needCode(t, "again", err, false)
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, strings.ToUpper(strings.ReplaceAll(codes[0], "-", " "))); err != nil {
		t.Fatalf("a recovery code: %v", err)
	}
	if s, _ := x.s.SecondStep(ctx, tok); s.RecoveryLeft != 9 {
		t.Errorf("%d recovery codes left after one", s.RecoveryLeft)
	}
	_, _, err = x.s.Login(ctx, "bob", "bob's password")
	pending = needCode(t, "again", err, false)
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, codes[0]); !errors.Is(err, ErrDenied) {
		t.Errorf("a recovery code used again: %v", err)
	}

	// A sign-in left too long ends; the password is asked again.
	x.clock.advance(pendingTTL + time.Second)
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, x.code(secret)); !errors.Is(err, ErrStartAgain) {
		t.Fatalf("a sign-in left too long: %v", err)
	}

	// New recovery codes replace the old.
	if _, err := x.s.NewRecoveryCodes(ctx, tok, "not bob's password"); !errors.Is(err, ErrDenied) {
		t.Errorf("new codes with a wrong password: %v", err)
	}
	fresh, err := x.s.NewRecoveryCodes(ctx, tok, "bob's password")
	if err != nil || len(fresh) != 10 {
		t.Fatalf("NewRecoveryCodes = %q, %v", fresh, err)
	}
	_, _, err = x.s.Login(ctx, "bob", "bob's password")
	pending = needCode(t, "again", err, false)
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, codes[1]); !errors.Is(err, ErrDenied) {
		t.Errorf("an old recovery code after new ones: %v", err)
	}
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, fresh[1]); err != nil {
		t.Errorf("a new recovery code: %v", err)
	}

	// After a restart his password unlocks the node; the code signs him
	// in, and opens his volume.
	x.restart()
	x.mustBeLocked()
	_, _, err = x.s.UnlockWithPassword(ctx, "bob", "bob's password")
	pending = needCode(t, "unlocking", err, false)
	if x.s.Locked() {
		t.Fatal("his password did not unlock the node")
	}
	if _, err := x.read("secret", "docs/plans.txt"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("unlocking opened his volume before his code: %v", err)
	}
	x.clock.advance(totp.Period)
	tok3, u, _, err := x.s.FinishSignIn(ctx, pending, x.code(secret))
	if err != nil || tok3 == "" || u.Name != "bob" {
		t.Fatalf("the code after unlocking: %+v, %v", u, err)
	}
	if got, err := x.read("secret", "docs/plans.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the volume after the code: %q, %v", got, err)
	}

	// Turned off with his password, his password alone signs him in again.
	if err := x.s.TurnOffSecondStep(ctx, tok3, "not bob's password"); !errors.Is(err, ErrDenied) {
		t.Errorf("turned off with a wrong password: %v", err)
	}
	if err := x.s.TurnOffSecondStep(ctx, tok3, "bob's password"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.Login(ctx, "bob", "bob's password"); err != nil {
		t.Fatalf("signing in once it is off: %v", err)
	}
	if err := x.s.Authenticate(from("192.0.2.7", "webdav"), "bob", "bob's password"); err != nil {
		t.Fatalf("WebDAV once it is off: %v", err)
	}
}

// TestWrongCodesCount (ADR-0058): five wrong codes end a sign-in, and the
// password is asked again. Wrong codes count as wrong passwords (ADR-0057):
// someone with bob's password, guessing codes from one address, is refused
// there after guard.Tries of them. bob still signs in at home.
func TestWrongCodesCount(t *testing.T) {
	x := newFixture(t)
	x.admin()
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	home := from("192.0.2.7", "web")
	tok, _, err := x.s.Login(home, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}
	secret, _ := turnOnSecond(t, x, tok, "bob's password")
	var guesses []string
	for i := 0; len(guesses) < guard.Tries; i++ {
		c := fmt.Sprintf("%06d", i)
		if _, ok := totp.Check(secret, c, x.clock.now(), 0); !ok {
			guesses = append(guesses, c)
		}
	}
	attacker := from("198.51.100.1", "web")
	_, _, err = x.s.Login(attacker, "bob", "bob's password")
	pending := needCode(t, "the password", err, false)
	for i := range codeTries - 1 {
		if _, _, _, err := x.s.FinishSignIn(attacker, pending, guesses[i]); !errors.Is(err, ErrDenied) {
			t.Fatalf("wrong code %d: %v", i+1, err)
		}
	}
	if _, _, _, err := x.s.FinishSignIn(attacker, pending, guesses[codeTries-1]); !errors.Is(err, ErrStartAgain) {
		t.Fatalf("wrong code %d: %v; want the password asked again", codeTries, err)
	}
	x.clock.advance(totp.Period)
	if _, _, _, err := x.s.FinishSignIn(attacker, pending, x.code(secret)); !errors.Is(err, ErrStartAgain) {
		t.Fatalf("the right code after %d wrong ones: %v", codeTries, err)
	}
	_, _, err = x.s.Login(attacker, "bob", "bob's password")
	pending = needCode(t, "the password again", err, false)
	for _, g := range guesses[codeTries:] {
		x.s.FinishSignIn(attacker, pending, g)
	}
	_, _, err = x.s.Login(attacker, "bob", "bob's password")
	tooMany(t, "the password from an address that guessed codes", err, false)
	_, _, err = x.s.Login(home, "bob", "bob's password")
	needCode(t, "at home", err, false)
}

// TestAppPasswords (ADR-0058): bob makes an app password for each device.
// WebDAV and SFTP take them, typed any way, and record their use; the web
// app doesn't. With a second step, they are the only passwords shares
// take. One deleted stops at once. They open no private volume.
func TestAppPasswords(t *testing.T) {
	x := newFixture(t)
	atok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bob", "carol"} {
		if _, err := x.s.CreateUser(ctx, name, name+"'s password", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "secret", Path: "/docs", Access: []Access{{User: "bob", Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	x.write("secret", "docs/plans.txt", []byte("the plans"))
	tok, _, err := x.s.Login(ctx, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}
	ctok, _, err := x.s.Login(ctx, "carol", "carol's password")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "  ", strings.Repeat("x", 65)} {
		if _, _, err := x.s.CreateAppPassword(ctx, tok, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("an app password named %q: %v", bad, err)
		}
	}
	info, pw, err := x.s.CreateAppPassword(ctx, tok, " laptop ")
	if err != nil || info.Name != "laptop" || info.Used != nil || len(pw) != len("abcde-fghjk-mnpqr-stuvw") {
		t.Fatalf("CreateAppPassword = %+v %q, %v", info, pw, err)
	}
	_, carolPw, err := x.s.CreateAppPassword(ctx, ctok, "phone")
	if err != nil {
		t.Fatal(err)
	}

	webdav := from("192.0.2.7", "webdav")
	for _, typed := range []string{pw, strings.ToUpper(pw), strings.ReplaceAll(pw, "-", "")} {
		if err := x.s.Authenticate(webdav, "bob", typed); err != nil {
			t.Errorf("WebDAV with the app password as %q: %v", typed, err)
		}
	}
	if err := x.s.Authenticate(from("192.0.2.8", "sftp"), "bob", pw); err != nil {
		t.Errorf("SFTP with the app password: %v", err)
	}
	if err := x.s.Authenticate(webdav, "bob", carolPw); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("WebDAV took carol's app password for bob: %v", err)
	}
	if _, _, err := x.s.Login(ctx, "bob", pw); !errors.Is(err, ErrDenied) {
		t.Errorf("the web app took an app password: %v", err)
	}
	list, err := x.s.AppPasswords(ctx, tok)
	if err != nil || len(list) != 1 || list[0].Used == nil || list[0].Address == "" {
		t.Fatalf("after its use: %+v, %v", list, err)
	}
	// Without a second step, his own password works too.
	if err := x.s.Authenticate(webdav, "bob", "bob's password"); err != nil {
		t.Fatalf("WebDAV with his own password: %v", err)
	}

	// An app password opens no locked private volume.
	if _, err := x.s.LockVolume(ctx, atok, "secret"); err != nil {
		t.Fatal(err)
	}
	x.s.forget("bob")
	if err := x.s.Authenticate(webdav, "bob", pw); err != nil {
		t.Fatal(err)
	}
	if _, err := x.read("secret", "docs/plans.txt"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("an app password opened the volume: %v", err)
	}

	// With a second step, shares take app passwords only.
	turnOnSecond(t, x, tok, "bob's password")
	if err := x.s.Authenticate(webdav, "bob", "bob's password"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("WebDAV took his own password with a second step: %v", err)
	}
	if err := x.s.Authenticate(webdav, "bob", pw); err != nil {
		t.Errorf("WebDAV with the app password and a second step: %v", err)
	}

	// Deleted, it stops at once, though WebDAV just used it.
	if err := x.s.DeleteAppPassword(ctx, ctok, info.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("carol deleted bob's app password: %v", err)
	}
	if err := x.s.DeleteAppPassword(ctx, tok, info.ID); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Authenticate(webdav, "bob", pw); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("a deleted app password still works: %v", err)
	}
	if list, _ := x.s.AppPasswords(ctx, tok); len(list) != 0 {
		t.Errorf("after deleting it: %+v", list)
	}
}

// TestSecondStepRequired (ADR-0058): an administrator requires a second
// step of administrators, then of everyone. Someone without one sets it up
// as they sign in, and can't turn it off. An administrator turns off the
// step of someone who lost their phone, who then sets it up again. A
// sign-in link skips it.
func TestSecondStepRequired(t *testing.T) {
	x := newFixture(t)
	atok := x.admin()
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	btok, _, err := x.s.Login(ctx, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}
	if who, err := x.s.SecondStepRequired(ctx); err != nil || who != RequireNobody {
		t.Fatalf("at first: %q, %v", who, err)
	}
	if err := x.s.SetSecondStepRequired(ctx, atok, "correct horse", "some"); !errors.Is(err, ErrInvalid) {
		t.Errorf("an unknown choice: %v", err)
	}
	if err := x.s.SetSecondStepRequired(ctx, atok, "wrong horse", RequireAdmins); !errors.Is(err, ErrDenied) {
		t.Errorf("with a wrong password: %v", err)
	}
	if err := x.s.SetSecondStepRequired(ctx, btok, "bob's password", RequireAdmins); !errors.Is(err, ErrDenied) {
		t.Errorf("by a share user: %v", err)
	}
	if err := x.s.SetSecondStepRequired(ctx, atok, "correct horse", RequireAdmins); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.Session(ctx, atok); err != nil {
		t.Fatal("requiring it signed the administrator out:", err)
	}

	// The administrator sets it up as they sign in.
	_, _, err = x.s.Login(ctx, "admin", "correct horse")
	pending := needCode(t, "the administrator", err, true)
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, "123456"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a code before the app was added: %v", err)
	}
	st, err := x.s.SignInSetup(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := x.s.SignInSetup(ctx, pending); again.Secret != st.Secret {
		t.Error("asked again, setup gave a new secret")
	}
	secret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(st.Secret)
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, x.wrongCode(secret)); !errors.Is(err, ErrDenied) {
		t.Errorf("a wrong first code: %v", err)
	}
	atok2, u, codes, err := x.s.FinishSignIn(ctx, pending, x.code(secret))
	if err != nil || !u.Admin || !u.SecondStep || len(codes) != recoveryCount {
		t.Fatalf("setting it up while signing in: %+v %d codes, %v", u, len(codes), err)
	}
	if s, _ := x.s.SecondStep(ctx, atok2); !s.On || !s.Required {
		t.Errorf("the administrator's second step: %+v", s)
	}
	if err := x.s.TurnOffSecondStep(ctx, atok2, "correct horse"); !errors.Is(err, ErrConflict) {
		t.Errorf("turned off while required: %v", err)
	}

	// Share users only once everyone must.
	if _, _, err := x.s.Login(ctx, "bob", "bob's password"); err != nil {
		t.Fatalf("bob, when only administrators must: %v", err)
	}
	if err := x.s.SetSecondStepRequired(ctx, atok2, "correct horse", RequireEveryone); err != nil {
		t.Fatal(err)
	}
	_, _, err = x.s.Login(ctx, "bob", "bob's password")
	pending = needCode(t, "bob, when everyone must", err, true)
	st, _ = x.s.SignInSetup(ctx, pending)
	bsecret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(st.Secret)
	if _, _, _, err := x.s.FinishSignIn(ctx, pending, x.code(bsecret)); err != nil {
		t.Fatal(err)
	}

	// bob lost his phone: an administrator turns his step off, and he sets
	// it up again as he signs in.
	if err := x.s.TurnOffSecondStepFor(ctx, atok2, "wrong horse", "bob"); !errors.Is(err, ErrDenied) {
		t.Errorf("turned off with a wrong password: %v", err)
	}
	if err := x.s.TurnOffSecondStepFor(ctx, atok2, "correct horse", "ghost"); !errors.Is(err, ErrNotFound) {
		t.Errorf("turned off for nobody: %v", err)
	}
	if err := x.s.TurnOffSecondStepFor(ctx, atok2, "correct horse", "bob"); err != nil {
		t.Fatal(err)
	}
	_, _, err = x.s.Login(ctx, "bob", "bob's password")
	needCode(t, "bob after it was turned off", err, true)

	// A sign-in link skips it.
	link, err := CreateLoginLink(ctx, LinkTarget{DataDir: x.cfg.DataDir}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, u, err := x.s.UseLoginLink(ctx, link); err != nil || u.Name != "admin" {
		t.Fatalf("a sign-in link: %+v, %v", u, err)
	}

	// Required of nobody again, bob signs in with his password.
	if err := x.s.SetSecondStepRequired(ctx, atok2, "correct horse", RequireNobody); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.Login(ctx, "bob", "bob's password"); err != nil {
		t.Fatalf("bob, once nobody must: %v", err)
	}
}
