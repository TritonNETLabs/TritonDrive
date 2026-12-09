package httpapi

import (
	"encoding/base32"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/totp"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// secretOf reads the secret an app is given, checking the QR code and the
// link it holds.
func secretOf(t *testing.T, s server.SecondStepSetup, name string) []byte {
	t.Helper()
	if !strings.HasPrefix(s.QR, "data:image/png;base64,") || !strings.HasPrefix(s.URI, "otpauth://totp/TritonDrive:"+name+"?") {
		t.Fatalf("setup = %+v", s)
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s.Secret)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

// codeOf is the app's code, ahead steps from now. The node takes one step
// either side, and each step once: a sign-in after the first code uses
// the next step's.
func codeOf(secret []byte, ahead int64) string {
	return totp.Code(secret, totp.Step(time.Now())+ahead)
}

// wrongOf is a code the app does not show near now.
func wrongOf(secret []byte) string {
	near := []string{codeOf(secret, -2), codeOf(secret, -1), codeOf(secret, 0), codeOf(secret, 1), codeOf(secret, 2)}
	for i := 0; ; i++ {
		if c := fmt.Sprintf("%06d", i); !slices.Contains(near, c) {
			return c
		}
	}
}

// TestSecondStepRoutes (ADR-0058): alice adds an authenticator app; a new
// browser signs in with her password, then a code, or a recovery code;
// five wrong codes ask for the password again. She makes, lists and
// deletes app passwords, gets new recovery codes and turns the step off.
// An administrator requires a step: theirs is set up as they sign in, and
// alice's is turned off for her.
func TestSecondStepRoutes(t *testing.T) {
	e := newProxiedEnv(t)
	admin := e.from("192.0.2.10")
	admin.call("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusCreated, nil)
	admin.call("POST", "/api/users", map[string]any{"name": "alice", "password": "alice's password"}, http.StatusCreated, nil)
	alice := map[string]string{"username": "alice", "password": "alice's password"}

	laptop := e.from("192.0.2.20")
	laptop.signIn("alice", "alice's password", http.StatusOK)
	var st server.SecondStepStatus
	laptop.call("GET", "/api/me/second-step", nil, http.StatusOK, &st)
	if st.On || st.Required {
		t.Fatalf("before = %+v", st)
	}
	laptop.call("POST", "/api/me/second-step/start", map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	var setup server.SecondStepSetup
	laptop.call("POST", "/api/me/second-step/start", map[string]string{"password": "alice's password"}, http.StatusOK, &setup)
	secret := secretOf(t, setup, "alice")
	var p problem
	laptop.call("POST", "/api/me/second-step/confirm", map[string]string{"code": wrongOf(secret)}, http.StatusForbidden, &p)
	if p.Error != "That code is wrong. Type the newest one from your app." {
		t.Errorf("a wrong first code: %+v", p)
	}
	var codes codesReply
	laptop.call("POST", "/api/me/second-step/confirm", map[string]string{"code": codeOf(secret, 0)}, http.StatusOK, &codes)
	if len(codes.RecoveryCodes) != 10 {
		t.Fatalf("recovery codes = %q", codes.RecoveryCodes)
	}
	laptop.call("GET", "/api/me/second-step", nil, http.StatusOK, &st)
	if !st.On || st.RecoveryLeft != 10 {
		t.Fatalf("after = %+v", st)
	}
	var users []server.User
	admin.call("GET", "/api/users", nil, http.StatusOK, &users)
	if i := slices.IndexFunc(users, func(u server.User) bool { return u.Name == "alice" }); i < 0 || !users[i].SecondStep {
		t.Fatalf("users = %+v", users)
	}

	// A new browser: the password, then the code. No cookies until then.
	phone := e.from("192.0.2.21")
	var next nextStep
	resp := phone.call("POST", "/api/login", alice, http.StatusOK, &next)
	if next.Next != "code" || next.Pending == "" || len(resp.Cookies()) != 0 {
		t.Fatalf("the password's answer = %+v, cookies %v", next, resp.Cookies())
	}
	phone.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	phone.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": wrongOf(secret)}, http.StatusForbidden, &p)
	if p.Code != "denied" || p.Error != "That code is wrong. Type the newest one from your app, or a recovery code." {
		t.Errorf("a wrong code: %+v", p)
	}
	phone.call("POST", "/api/login/setup", map[string]string{"pending": next.Pending}, http.StatusBadRequest, nil)
	var in signedInReply
	resp = phone.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": codeOf(secret, 1)}, http.StatusOK, &in)
	if in.User.Name != "alice" || in.RecoveryCodes != nil || len(resp.Cookies()) != 2 {
		t.Fatalf("signed in = %+v, cookies %v", in, resp.Cookies())
	}
	phone.call("GET", "/api/me", nil, http.StatusOK, nil)
	phone.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": codeOf(secret, 1)}, http.StatusUnauthorized, &p)
	if p.Code != "start_again" {
		t.Errorf("a finished sign-in again: %+v", p)
	}

	// Five wrong codes, and the password is asked again.
	tablet := e.from("192.0.2.22")
	tablet.call("POST", "/api/login", alice, http.StatusOK, &next)
	for range 4 {
		tablet.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": wrongOf(secret)}, http.StatusForbidden, nil)
	}
	tablet.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": wrongOf(secret)}, http.StatusUnauthorized, &p)
	if p.Code != "start_again" || p.Error != "Too many wrong codes. Sign in again." {
		t.Errorf("the fifth wrong code: %+v", p)
	}
	// A recovery code, typed any way.
	tablet.call("POST", "/api/login", alice, http.StatusOK, &next)
	tablet.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": " " + strings.ToUpper(codes.RecoveryCodes[0])}, http.StatusOK, &in)
	tablet.call("GET", "/api/me/second-step", nil, http.StatusOK, &st)
	if st.RecoveryLeft != 9 {
		t.Errorf("after a recovery code = %+v", st)
	}

	// App passwords, for WebDAV and SFTP: shown once.
	tablet.call("POST", "/api/me/app-passwords", map[string]string{"name": " "}, http.StatusBadRequest, nil)
	var made newAppPassword
	tablet.call("POST", "/api/me/app-passwords", map[string]string{"name": "Files on my phone"}, http.StatusCreated, &made)
	if made.ID == 0 || made.Name != "Files on my phone" || made.Password == "" || made.Used != nil {
		t.Fatalf("made = %+v", made)
	}
	var listed []map[string]any
	laptop.call("GET", "/api/me/app-passwords", nil, http.StatusOK, &listed)
	if len(listed) != 1 || listed[0]["name"] != "Files on my phone" || listed[0]["password"] != nil {
		t.Fatalf("listed = %v", listed)
	}
	if err := e.s.Authenticate(ctx, "alice", made.Password); err != nil {
		t.Fatalf("WebDAV with the app password: %v", err)
	}
	if err := e.s.Authenticate(ctx, "alice", "alice's password"); err != adapter.ErrDenied {
		t.Fatalf("WebDAV with her own password: %v", err)
	}
	admin.call("DELETE", fmt.Sprintf("/api/me/app-passwords/%d", made.ID), nil, http.StatusNotFound, nil)
	laptop.call("DELETE", "/api/me/app-passwords/phone", nil, http.StatusNotFound, nil)
	laptop.call("DELETE", fmt.Sprintf("/api/me/app-passwords/%d", made.ID), nil, http.StatusNoContent, nil)
	laptop.call("DELETE", fmt.Sprintf("/api/me/app-passwords/%d", made.ID), nil, http.StatusNotFound, nil)

	// New recovery codes; then the step off.
	laptop.call("POST", "/api/me/second-step/recovery-codes", map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	var fresh codesReply
	laptop.call("POST", "/api/me/second-step/recovery-codes", map[string]string{"password": "alice's password"}, http.StatusOK, &fresh)
	if len(fresh.RecoveryCodes) != 10 || slices.Contains(fresh.RecoveryCodes, codes.RecoveryCodes[1]) {
		t.Fatalf("new recovery codes = %q", fresh.RecoveryCodes)
	}
	laptop.call("POST", "/api/me/second-step/off", map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	laptop.call("POST", "/api/me/second-step/off", map[string]string{"password": "alice's password"}, http.StatusNoContent, nil)
	e.from("192.0.2.23").call("POST", "/api/login", alice, http.StatusOK, &in.User)

	// An administrator requires a step of administrators: theirs is set
	// up as they sign in, and they can't turn it off.
	var set secondStepSetting
	admin.call("GET", "/api/settings/second-step", nil, http.StatusOK, &set)
	if set.Required != "off" {
		t.Fatalf("setting = %+v", set)
	}
	laptop.call("GET", "/api/settings/second-step", nil, http.StatusForbidden, nil)
	admin.call("PUT", "/api/settings/second-step", map[string]string{"required": "sometimes", "password": "correct horse"}, http.StatusBadRequest, nil)
	admin.call("PUT", "/api/settings/second-step", map[string]string{"required": "admins", "password": "nope"}, http.StatusForbidden, nil)
	admin.call("PUT", "/api/settings/second-step", map[string]string{"required": "admins", "password": "correct horse"}, http.StatusOK, &set)
	desk := e.from("192.0.2.11")
	desk.call("POST", "/api/login", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusOK, &next)
	if next.Next != "setup" {
		t.Fatalf("an administrator's sign-in = %+v", next)
	}
	desk.call("POST", "/api/login/setup", map[string]string{"pending": next.Pending}, http.StatusOK, &setup)
	adminSecret := secretOf(t, setup, "admin")
	desk.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": codeOf(adminSecret, 0)}, http.StatusOK, &in)
	if !in.User.Admin || len(in.RecoveryCodes) != 10 {
		t.Fatalf("set up as they signed in = %+v", in)
	}
	desk.call("GET", "/api/me/second-step", nil, http.StatusOK, &st)
	if !st.On || !st.Required {
		t.Fatalf("theirs = %+v", st)
	}
	desk.call("POST", "/api/me/second-step/off", map[string]string{"password": "correct horse"}, http.StatusConflict, nil)

	// Of everyone: alice sets hers up as she signs in. An administrator
	// turns it off for her, with their password; she sets it up again.
	desk.call("PUT", "/api/settings/second-step", map[string]string{"required": "everyone", "password": "correct horse"}, http.StatusOK, &set)
	phone.call("POST", "/api/login", alice, http.StatusOK, &next)
	if next.Next != "setup" {
		t.Fatalf("alice's sign-in = %+v", next)
	}
	phone.call("POST", "/api/login/setup", map[string]string{"pending": next.Pending}, http.StatusOK, &setup)
	phone.call("POST", "/api/login/code", map[string]string{"pending": next.Pending, "code": codeOf(secretOf(t, setup, "alice"), 0)}, http.StatusOK, &in)
	desk.call("POST", "/api/users/alice/second-step/off", map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	desk.call("POST", "/api/users/ghost/second-step/off", map[string]string{"password": "correct horse"}, http.StatusNotFound, nil)
	phone.call("POST", "/api/users/alice/second-step/off", map[string]string{"password": "alice's password"}, http.StatusForbidden, nil)
	desk.call("POST", "/api/users/alice/second-step/off", map[string]string{"password": "correct horse"}, http.StatusNoContent, nil)
	phone.call("POST", "/api/login", alice, http.StatusOK, &next)
	if next.Next != "setup" {
		t.Fatalf("alice's sign-in once hers is off = %+v", next)
	}
	desk.call("PUT", "/api/settings/second-step", map[string]string{"required": "off", "password": "correct horse"}, http.StatusOK, &set)
	phone.call("POST", "/api/login", alice, http.StatusOK, &in.User)
	if in.User.Name != "alice" {
		t.Fatalf("with the requirement off = %+v", in.User)
	}
}

// TestSecondStepUnlock (ADR-0058): after a restart an administrator's
// password unlocks the node, as before; their code signs them in.
func TestSecondStepUnlock(t *testing.T) {
	var dir string
	e := newEnv(t, func(c *server.Config) { dir = c.DataDir })
	e.signIn()
	e.call("POST", "/api/keys/recovery", map[string]string{"password": "correct horse"}, http.StatusCreated, nil)
	e.call("PUT", "/api/security", map[string]any{"level": "admin", "password": "correct horse"}, http.StatusOK, nil)
	var setup server.SecondStepSetup
	e.call("POST", "/api/me/second-step/start", map[string]string{"password": "correct horse"}, http.StatusOK, &setup)
	secret := secretOf(t, setup, "admin")
	e.call("POST", "/api/me/second-step/confirm", map[string]string{"code": codeOf(secret, 0)}, http.StatusOK, nil)

	e.s.Close()
	e = newEnv(t, func(c *server.Config) { c.DataDir = dir })
	var ur unlockReply
	e.call("POST", "/api/unlock", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusOK, &ur)
	if ur.Locked || ur.User != nil || ur.Next != "code" || ur.Pending == "" {
		t.Fatalf("the unlock = %+v", ur)
	}
	e.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	var in signedInReply
	e.call("POST", "/api/login/code", map[string]string{"pending": ur.Pending, "code": codeOf(secret, 1)}, http.StatusOK, &in)
	if !in.User.Admin {
		t.Fatalf("signed in = %+v", in)
	}
	var sec server.Security
	e.call("GET", "/api/security", nil, http.StatusOK, &sec)
	if sec.Level != keys.LevelAdmin {
		t.Fatalf("security = %+v", sec)
	}
}

func TestStartAgainStatus(t *testing.T) {
	if st, code := status(fmt.Errorf("wrapped: %w", server.ErrStartAgain)); st != http.StatusUnauthorized || code != "start_again" {
		t.Fatalf("status(ErrStartAgain) = %d %s", st, code)
	}
}
