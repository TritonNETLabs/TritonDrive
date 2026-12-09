package scenarios

import (
	"context"
	"errors"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// TestSmokeWebAppUserRules: someone who is not an administrator, in the web
// app with their own password (ADR-0051). The administrators' routes
// refuse them, and a share they may only read refuses every change. They
// change their password while their private volume is locked: the old
// password no longer signs in, to the web app or over WebDAV, and the
// volume opens with the new one, their files whole. The scenario makes
// its own user, shares and volume, and removes them at its end; their
// passwords are never in what it logs.
func TestSmokeWebAppUserRules(t *testing.T) {
	r := bench.Start(t, "smoke", "webapp", "user rules")
	ctx := r.Ctx
	const user, readOnly, private = "rules", "rules-read", "rules-private"
	old, next := runner.NewPassword(), runner.NewPassword()
	admin := func(what, method, route string, body any) {
		r.T.Helper()
		if err := r.B.API(ctx, method, route, body, nil); err != nil {
			r.Fatalf("%s: %v", what, err)
		}
	}
	undo := func(route string) {
		t.Cleanup(func() { r.B.API(context.Background(), "DELETE", route, nil, nil) })
	}

	// The administrator's part: the user; a folder of the bench's share
	// with a file in it, shared with them to read; and a private volume
	// whose share they may write.
	admin("make the user", "POST", "/api/users", map[string]any{"name": user, "password": old})
	undo("/api/users/" + user)
	notes, err := runner.MakeSet(r.Dir("notes"), map[string]int64{"notes.bin": 64 << 10})
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	if _, err := r.B.WebApp().Put(ctx, runner.Job{Local: notes.Dir, Remote: readOnly, Names: notes.Names()}); err != nil {
		r.Fatalf("writing the read-only share's file: %v", err)
	}
	admin("share it to read", "POST", "/api/shares", map[string]any{"name": readOnly, "volume": r.B.Creds.Volume,
		"path": path.Join(r.B.Creds.Folder, readOnly), "access": []map[string]any{{"user": user, "writable": false}}})
	undo("/api/shares/" + readOnly)
	admin("make the private volume", "POST", "/api/volumes", map[string]any{"name": private, "profile": profile, "private": true})
	undo("/api/volumes/" + private)
	admin("share it to write", "POST", "/api/shares", map[string]any{"name": private, "volume": private, "path": "/files",
		"access": []map[string]any{{"user": user, "writable": true}}})
	undo("/api/shares/" + private)

	u, err := r.B.SignIn(ctx, user, old)
	if err != nil {
		r.Fatalf("signing in: %v", err)
	}
	var me struct {
		Name  string `json:"name"`
		Admin bool   `json:"admin"`
	}
	if err := u.API(ctx, "GET", "/api/me", nil, &me); err != nil || me.Name != user || me.Admin {
		r.Fatalf("signed in as %+v (%v), want %s, not an administrator", me, err, user)
	}

	// The administrators' routes refuse them.
	for _, route := range []string{"/api/accounts", "/api/users", "/api/shares", "/api/files/" + r.B.Creds.Volume + "?path=/"} {
		if err := u.API(ctx, "GET", route, nil, nil); !answered(err, http.StatusForbidden, "admin_only") {
			r.Errorf("GET %s: %v, want 403 admin_only", route, err)
		}
	}

	// The share they may only read: they list it and read its file whole;
	// every change is refused.
	ro := u.Files(readOnly)
	if names, err := ro.List(ctx, ""); err != nil || !slices.Equal(names, notes.Names()) {
		r.Errorf("listing %s: %v %v, want %v", readOnly, names, err, notes.Names())
	}
	back := r.Dir("notes-back")
	if _, err := ro.Get(ctx, runner.Job{Local: back, Names: notes.Names()}); err != nil {
		r.Fatalf("reading %s: %v", readOnly, err)
	}
	if err := notes.Verify(back); err != nil {
		r.Errorf("%s read back: %v", readOnly, err)
	}
	files := "/api/me/files/" + readOnly
	for _, c := range []struct {
		method, route string
		body          any
	}{
		{"POST", files + "/mkdir", map[string]string{"path": "/new"}},
		{"POST", files + "/move", map[string]string{"from": "/notes.bin", "to": "/moved.bin"}},
		{"DELETE", files + "?path=/notes.bin", nil},
	} {
		if err := u.API(ctx, c.method, c.route, c.body, nil); !answered(err, http.StatusForbidden, "denied") {
			r.Errorf("%s %s: %v, want 403 denied", c.method, c.route, err)
		}
	}
	if _, err := ro.Put(ctx, runner.Job{Local: notes.Dir, Names: notes.Names()}); !answered(err, http.StatusForbidden, "denied") {
		r.Errorf("uploading to %s: %v, want 403 denied", readOnly, err)
	}

	// Their private volume: they write a file, and the administrator locks
	// it.
	kept, err := runner.MakeSet(r.Dir("kept"), map[string]int64{"kept.bin": 256 << 10})
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	mine := u.Files(private)
	if _, err := mine.Put(ctx, runner.Job{Local: kept.Dir, Remote: "kept", Names: kept.Names()}); err != nil {
		r.Fatalf("writing %s: %v", private, err)
	}
	if err := r.B.LockVolume(ctx, private); err != nil {
		r.Fatalf("locking %s: %v", private, err)
	}
	if _, err := mine.List(ctx, "kept"); !answered(err, http.StatusForbidden, "volume_locked") {
		r.Fatalf("listing %s while it is locked: %v, want 403 volume_locked", private, err)
	}

	// A new password: this browser stays signed in, the volume stays
	// locked, and the old password signs in nowhere.
	change := func(current string) error {
		return u.API(ctx, "POST", "/api/me/password", map[string]string{"current": current, "password": next}, nil)
	}
	if err := change(runner.NewPassword()); !answered(err, http.StatusForbidden, "denied") {
		r.Errorf("a change with a wrong current password: %v, want 403 denied", err)
	}
	r.Measure("change the password, with the private volume's key sealed again", 0, 0, func() (runner.Ops, error) {
		return nil, change(old)
	})
	if err := u.API(ctx, "GET", "/api/me", nil, nil); err != nil {
		r.Errorf("this browser, after the change: %v", err)
	}
	if _, err := r.B.SignIn(ctx, user, old); !answered(err, http.StatusUnauthorized, "") {
		r.Errorf("signing in with the old password: %v, want 401", err)
	}
	if got, err := r.B.DAVStatus(ctx, readOnly, user, old); err != nil || got != http.StatusUnauthorized {
		r.Errorf("WebDAV with the old password: %d %v, want 401", got, err)
	}
	// They open it by the share's name, as the file browser's Open does:
	// they needn't know the volume's.
	open := func(password string) error {
		return u.API(ctx, "POST", "/api/me/files/"+private+"/open", map[string]string{"password": password}, nil)
	}
	if err := open(old); !answered(err, http.StatusForbidden, "denied") {
		r.Errorf("opening %s with the old password: %v, want 403 denied", private, err)
	}
	if locked, err := r.B.VolumeLocked(ctx, private); err != nil || !locked {
		r.Fatalf("%s locked after the old password's tries: %v %v, want locked", private, locked, err)
	}

	// The new password opens it, and signs in to the web app and over
	// WebDAV.
	r.Measure("open the private volume with the new password", 0, 0, func() (runner.Ops, error) {
		return nil, open(next)
	})
	got := r.Dir("kept-back")
	if _, err := mine.Get(ctx, runner.Job{Local: got, Remote: "kept", Names: kept.Names()}); err != nil {
		r.Fatalf("reading %s once open: %v", private, err)
	}
	if err := kept.Verify(got); err != nil {
		r.Errorf("%s read back: %v", private, err)
	}
	if _, err := r.B.SignIn(ctx, user, next); err != nil {
		r.Errorf("signing in with the new password: %v", err)
	}
	if got, err := r.B.DAVStatus(ctx, readOnly, user, next); err != nil || got != http.StatusMultiStatus {
		r.Errorf("WebDAV with the new password: %d %v, want 207", got, err)
	}
	r.Res.Files = len(notes.Files) + len(kept.Files)
	r.Res.Bytes = notes.Bytes() + kept.Bytes()
}

// answered says whether an API call was refused with a status and, unless
// code is "", the error code TritonDrive gave.
func answered(err error, status int, code string) bool {
	var e *runner.APIError
	if !errors.As(err, &e) || e.Status != status {
		return false
	}
	return code == "" || strings.Contains(e.Body, `"code":"`+code+`"`)
}
