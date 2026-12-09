package scenarios

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// A second sign-in step (ADR-0058). The runner is the person's
// authenticator app: it makes the codes from the secret TritonDrive gives.
// Browsers sign in from documentation addresses, as for sign-in
// protection (signins_test.go); SFTP signs in from the client's own. Each
// scenario's user, passwords, codes and secrets are its own, and never in
// what it logs; a code is taken once, so an app's codes are each new.

// TestSmokeSecondStepSignIn: a user adds an authenticator app in Settings
// and gets ten recovery codes. In a new browser the password alone doesn't
// sign in: a wrong code is refused, the app's code signs in. A recovery
// code works once. Five wrong codes end a sign-in: the password is asked
// again. An administrator sees who has a step, and turns it off for
// someone who lost their phone: then the password alone signs in.
func TestSmokeSecondStepSignIn(t *testing.T) {
	r := bench.Start(t, "smoke", "second step", "sign in")
	ctx := r.Ctx
	const user = "twostep"
	pw := runner.NewPassword()
	if err := r.B.API(ctx, "POST", "/api/users", map[string]any{"name": user, "password": pw}, nil); err != nil {
		r.Fatalf("making the user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		r.B.LiftProtection(ctx, user)
		r.B.API(ctx, "DELETE", "/api/users/"+user, nil, nil)
	})
	signedIn := func(u *runner.User) bool {
		r.T.Helper()
		err := u.API(ctx, "GET", "/api/me", nil, nil)
		if err != nil && !answered(err, http.StatusUnauthorized, "") {
			r.Fatalf("asking who is signed in: %v", err)
		}
		return err == nil
	}

	laptop, err := r.B.Browser("198.51.100.40", runner.Firefox).SignIn(ctx, user, pw)
	if err != nil {
		r.Fatalf("signing in on the laptop: %v", err)
	}
	app, setup, codes, err := laptop.TurnOnSecondStep(ctx, pw)
	if err != nil {
		r.Fatalf("turning on the second step: %v", err)
	}
	if !strings.HasPrefix(setup.QR, "data:image/png;base64,") || !strings.HasPrefix(setup.URI, "otpauth://totp/TritonDrive:"+user+"?") || len(codes) != 10 {
		r.Fatalf("turned on: a QR code %v, an otpauth link %v, %d recovery codes; want both and 10",
			strings.HasPrefix(setup.QR, "data:image/png"), strings.HasPrefix(setup.URI, "otpauth://"), len(codes))
	}
	var users []struct {
		Name       string `json:"name"`
		SecondStep bool   `json:"second_step"`
	}
	if err := r.B.API(ctx, "GET", "/api/users", nil, &users); err != nil {
		r.Fatalf("listing users: %v", err)
	}
	for _, u := range users {
		if u.Name == user && !u.SecondStep {
			r.Errorf("the Users page doesn't show %s's second step", user)
		}
	}

	// A new browser: the password, then the code.
	phoneBrowser := r.B.Browser("198.51.100.41", runner.Safari)
	phone, step, err := phoneBrowser.StartSignIn(ctx, user, pw)
	if err != nil || step.Next != "code" || step.Pending == "" {
		r.Fatalf("the password on the phone: next %q (%v), want a code asked for", step.Next, err)
	}
	if signedIn(phone) {
		r.Fatalf("the password alone signed the phone in")
	}
	if _, err := phone.FinishSignIn(ctx, step.Pending, app.Wrong()); !answered(err, http.StatusForbidden, "denied") {
		r.Fatalf("a wrong code: %v, want 403 denied", err)
	}
	code, err := app.Next(ctx)
	if err != nil {
		r.Fatalf("waiting for a new code: %v", err)
	}
	if _, err := phone.FinishSignIn(ctx, step.Pending, code); err != nil || !signedIn(phone) {
		r.Fatalf("the app's code: %v, want signed in", err)
	}

	// A recovery code, once.
	tablet := r.B.Browser("198.51.100.42", runner.Firefox)
	u, step, err := tablet.StartSignIn(ctx, user, pw)
	if err != nil || step.Next != "code" {
		r.Fatalf("the password on the tablet: next %q (%v)", step.Next, err)
	}
	if _, err := u.FinishSignIn(ctx, step.Pending, strings.ToUpper(codes[0])); err != nil || !signedIn(u) {
		r.Fatalf("a recovery code: %v, want signed in", err)
	}
	u, step, err = tablet.StartSignIn(ctx, user, pw)
	if err != nil || step.Next != "code" {
		r.Fatalf("the password on the tablet again: next %q (%v)", step.Next, err)
	}
	if _, err := u.FinishSignIn(ctx, step.Pending, codes[0]); !answered(err, http.StatusForbidden, "denied") {
		r.Fatalf("the recovery code again: %v, want 403 denied", err)
	}
	var status struct {
		On           bool `json:"on"`
		RecoveryLeft int  `json:"recovery_left"`
	}
	if err := phone.API(ctx, "GET", "/api/me/second-step", nil, &status); err != nil || !status.On || status.RecoveryLeft != 9 {
		r.Fatalf("the step after a recovery code: %+v (%v), want on with 9 left", status, err)
	}

	// Five wrong codes, and the password is asked again.
	u, step, err = r.B.Browser("198.51.100.43", runner.Safari).StartSignIn(ctx, user, pw)
	if err != nil || step.Next != "code" {
		r.Fatalf("the password for the wrong codes: next %q (%v)", step.Next, err)
	}
	for i := range 4 {
		if _, err := u.FinishSignIn(ctx, step.Pending, app.Wrong()); !answered(err, http.StatusForbidden, "denied") {
			r.Fatalf("wrong code %d: %v, want 403 denied", i+1, err)
		}
	}
	if _, err := u.FinishSignIn(ctx, step.Pending, app.Wrong()); !answered(err, http.StatusUnauthorized, "start_again") {
		r.Fatalf("the fifth wrong code: %v, want 401 start_again", err)
	}

	// An administrator turns it off: the password alone signs in.
	if err := r.B.TurnOffSecondStepFor(ctx, user); err != nil {
		r.Fatalf("turning off %s's second step: %v", user, err)
	}
	u, step, err = phoneBrowser.StartSignIn(ctx, user, pw)
	if err != nil || step.Next != "" || !signedIn(u) {
		r.Fatalf("the password once the step is off: next %q (%v), want signed in", step.Next, err)
	}
}

// TestSmokeSecondStepAppPasswords: WebDAV and SFTP can't ask for a code,
// so they take app passwords. Before the step, the user's own password
// and an app password both sign in over WebDAV and SFTP. With the step
// on, only the app password does; the list shows when and where it was
// used; it doesn't sign in to the web app. Deleted, it stops at once.
// WebDAV's answer for a share that isn't there tells signed in (404) from
// refused (401).
func TestSmokeSecondStepAppPasswords(t *testing.T) {
	r := bench.Start(t, "smoke", "second step", "app passwords")
	ctx := r.Ctx
	const user, davAt = "apps", "198.51.100.44"
	pw := runner.NewPassword()
	if err := r.B.API(ctx, "POST", "/api/users", map[string]any{"name": user, "password": pw}, nil); err != nil {
		r.Fatalf("making the user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		r.B.Unblock(ctx, davAt)
		r.B.LiftProtection(ctx, user)
		r.B.API(ctx, "DELETE", "/api/users/"+user, nil, nil)
	})
	dav := r.B.Browser(davAt, "")
	davStatus := func(what, password string, want int) {
		r.T.Helper()
		if status, _, err := dav.DAV(ctx, "no-such-share", user, password); err != nil || status != want {
			r.Fatalf("WebDAV with %s: %d (%v), want %d", what, status, err, want)
		}
	}
	sftp := func(what, password string, want error) {
		r.T.Helper()
		if err := r.B.SFTPSignIn(ctx, t, user, password); !errors.Is(err, want) {
			r.Fatalf("SFTP with %s: %v, want %v", what, err, want)
		}
	}

	web, err := r.B.Browser("198.51.100.45", runner.Firefox).SignIn(ctx, user, pw)
	if err != nil {
		r.Fatalf("signing in: %v", err)
	}
	var made runner.AppPassword
	if err := web.API(ctx, "POST", "/api/me/app-passwords", map[string]string{"name": "bench drive"}, &made); err != nil || made.Password == "" {
		r.Fatalf("making an app password: %v", err)
	}
	davStatus("the password, before the step", pw, http.StatusNotFound)
	davStatus("the app password", made.Password, http.StatusNotFound)
	sftp("the password, before the step", pw, nil)
	sftp("the app password", made.Password, nil)

	// With the step on, only the app password.
	if _, _, _, err := web.TurnOnSecondStep(ctx, pw); err != nil {
		r.Fatalf("turning on the second step: %v", err)
	}
	davStatus("the password, with the step", pw, http.StatusUnauthorized)
	sftp("the password, with the step", pw, runner.ErrSFTPRefused)
	davStatus("the app password, with the step", made.Password, http.StatusNotFound)
	sftp("the app password, with the step", made.Password, nil)
	if _, err := r.B.Browser("198.51.100.46", runner.Firefox).SignIn(ctx, user, made.Password); !answered(err, http.StatusUnauthorized, "denied") {
		r.Fatalf("the web app with the app password: %v, want 401 denied", err)
	}
	var list []runner.AppPassword
	if err := web.API(ctx, "GET", "/api/me/app-passwords", nil, &list); err != nil || len(list) != 1 {
		r.Fatalf("listing app passwords: %d (%v), want 1", len(list), err)
	}
	if p := list[0]; p.Name != "bench drive" || p.Used == nil || p.Address == "" || p.Password != "" {
		r.Errorf("the app password listed: name %q, used %v, address %q, password shown %v; want when and where it was used, and no password",
			p.Name, p.Used != nil, p.Address, p.Password != "")
	}

	// Deleted, it stops at once.
	if err := web.API(ctx, "DELETE", "/api/me/app-passwords/"+strconv.FormatInt(made.ID, 10), nil, nil); err != nil {
		r.Fatalf("deleting the app password: %v", err)
	}
	davStatus("the deleted app password", made.Password, http.StatusUnauthorized)
	sftp("the deleted app password", made.Password, runner.ErrSFTPRefused)
}

// TestSmokeSecondStepRequired: an administrator requires a second step of
// everyone, with their password. A user without one adds it as they sign
// in: the password, then the app's QR code and its first code, which
// gives their recovery codes. They can't turn it off while it is
// required. With the requirement off they keep it.
func TestSmokeSecondStepRequired(t *testing.T) {
	r := bench.Start(t, "smoke", "second step", "required")
	ctx := r.Ctx
	const user = "required"
	pw := runner.NewPassword()
	if err := r.B.API(ctx, "POST", "/api/users", map[string]any{"name": user, "password": pw}, nil); err != nil {
		r.Fatalf("making the user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		r.B.SetSecondStepRequired(ctx, "off")
		r.B.LiftProtection(ctx, user)
		r.B.API(ctx, "DELETE", "/api/users/"+user, nil, nil)
	})
	if err := r.B.SetSecondStepRequired(ctx, "everyone"); err != nil {
		r.Fatalf("requiring a second step of everyone: %v", err)
	}

	br := r.B.Browser("198.51.100.47", runner.Firefox)
	u, step, err := br.StartSignIn(ctx, user, pw)
	if err != nil || step.Next != "setup" {
		r.Fatalf("the password: next %q (%v), want the step set up", step.Next, err)
	}
	var setup runner.SecondStepSetup
	if err := u.API(ctx, "POST", "/api/login/setup", map[string]string{"pending": step.Pending}, &setup); err != nil || !strings.HasPrefix(setup.QR, "data:image/png;base64,") {
		r.Fatalf("the app's QR code: %v", err)
	}
	app, err := runner.NewApp(setup.Secret)
	if err != nil {
		r.Fatalf("adding the secret to the app: %v", err)
	}
	code, err := app.Next(ctx)
	if err != nil {
		r.Fatalf("waiting for a new code: %v", err)
	}
	codes, err := u.FinishSignIn(ctx, step.Pending, code)
	if err != nil || len(codes) != 10 {
		r.Fatalf("the app's first code: %d recovery codes (%v), want 10", len(codes), err)
	}
	var status struct {
		On       bool `json:"on"`
		Required bool `json:"required"`
	}
	if err := u.API(ctx, "GET", "/api/me/second-step", nil, &status); err != nil || !status.On || !status.Required {
		r.Fatalf("the step once set up: %+v (%v), want on and required", status, err)
	}
	if err := u.API(ctx, "POST", "/api/me/second-step/off", map[string]string{"password": pw}, nil); !answered(err, http.StatusConflict, "conflict") {
		r.Fatalf("turning it off while required: %v, want 409 conflict", err)
	}

	// The requirement off: they keep the step.
	if err := r.B.SetSecondStepRequired(ctx, "off"); err != nil {
		r.Fatalf("requiring a second step of nobody: %v", err)
	}
	if _, step, err := r.B.Browser("198.51.100.48", runner.Safari).StartSignIn(ctx, user, pw); err != nil || step.Next != "code" {
		r.Fatalf("the password with the requirement off: next %q (%v), want a code asked for", step.Next, err)
	}
}
