package server

import (
	"bytes"
	"errors"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// publicOf returns the public key of a user's key pair.
func (x *fixture) publicOf(name string) []byte {
	x.t.Helper()
	var u systemstore.User
	if err := x.s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByName(name); return err }); err != nil {
		x.t.Fatal(err)
	}
	k, ok := userKey(u.Key)
	if !ok {
		x.t.Fatalf("%s has no key pair", name)
	}
	return k.Public
}

// TestChangePassword: a user who is not an administrator signs in to the
// web application, and changes their own password with their current one
// (ADR-0051). Their other password sessions end, and this browser gets a
// new one; shares take the new password, not the old. Their copy of a
// private volume's key is sealed again for it, so the volume -- locked at
// the time -- opens with the new password, and so does the node, where
// users may unlock it.
func TestChangePassword(t *testing.T) {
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

	// bob signs in, in two browsers.
	tok, u, err := x.s.Login(ctx, "Bob", "bob's password")
	if err != nil || u.Name != "bob" || u.Admin {
		t.Fatalf("bob's sign-in: %+v, %v", u, err)
	}
	other, _, err := x.s.Login(ctx, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}

	// Refused: a wrong current password, the same password, a short one.
	for _, c := range []struct {
		current, password string
		want              error
		said              string
	}{
		{"not bob's password", "bob's new password", ErrDenied, "Your current password is wrong."},
		{"bob's password", "bob's password", ErrInvalid, "The new password is the one you have now. Choose another."},
		{"bob's password", "short", ErrInvalid, "invalid request: passwords need at least 8 characters"},
	} {
		if _, _, err := x.s.ChangePassword(ctx, tok, c.current, c.password); !errors.Is(err, c.want) || err.Error() != c.said {
			t.Errorf("ChangePassword(%q, %q) = %v; want %q", c.current, c.password, err, c.said)
		}
	}
	if _, err := x.s.Session(ctx, tok); err != nil {
		t.Fatal("a refused change ended the session:", err)
	}

	// Changed while the volume is locked.
	if _, err := x.s.LockVolume(ctx, atok, "secret"); err != nil {
		t.Fatal(err)
	}
	was := x.publicOf("bob")
	ntok, u, err := x.s.ChangePassword(ctx, tok, "bob's password", "bob's new password")
	if err != nil || u.Name != "bob" || ntok == "" || ntok == tok {
		t.Fatalf("ChangePassword = %q %+v, %v", ntok, u, err)
	}
	for name, old := range map[string]string{"this browser's": tok, "the other browser's": other} {
		if _, err := x.s.Session(ctx, old); !errors.Is(err, ErrDenied) {
			t.Errorf("%s old session lives on: %v", name, err)
		}
	}
	if got, err := x.s.Session(ctx, ntok); err != nil || got.Name != "bob" {
		t.Fatalf("the new session = %+v, %v", got, err)
	}
	if _, err := x.s.Session(ctx, atok); err != nil {
		t.Fatalf("the administrator's session ended: %v", err)
	}
	now := x.publicOf("bob")
	if bytes.Equal(now, was) {
		t.Fatal("the key pair did not change")
	}
	var ks []systemstore.VolumeKey
	x.s.view(ctx, func(tx systemstore.Tx) (err error) { ks, err = tx.VolumeKeys("secret"); return err })
	mine := 0
	for _, k := range ks {
		if k.Holder == "user:bob" {
			mine++
			if !bytes.Equal(k.Public, now) {
				t.Errorf("bob's copy of key %s is for his old key pair", k.Key)
			}
		}
	}
	if mine != 1 {
		t.Fatalf("bob has %d copies of the volume's key, want 1", mine)
	}

	// Shares take the new password, and it opens the locked volume.
	if err := x.s.Authenticate(ctx, "bob", "bob's password"); err == nil {
		t.Fatal("shares take the old password")
	}
	if _, err := x.read("secret", "docs/plans.txt"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("the old password opened the volume: %v", err)
	}
	if err := x.s.Authenticate(ctx, "bob", "bob's new password"); err != nil {
		t.Fatal(err)
	}
	if got, err := x.read("secret", "docs/plans.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read once bob signed in with his new password: %q, %v", got, err)
	}

	// After a restart the new password unlocks the node, and signs bob in.
	x.restart()
	x.mustBeLocked()
	if _, _, err := x.s.UnlockWithPassword(ctx, "bob", "bob's password"); !errors.Is(err, ErrDenied) {
		t.Fatalf("the old password: %v", err)
	}
	token, who, err := x.s.UnlockWithPassword(ctx, "bob", "bob's new password")
	if err != nil || token == "" || who == nil || who.Name != "bob" || who.Admin || x.s.Locked() {
		t.Fatalf("the new password: %q %+v, %v", token, who, err)
	}
	if got, err := x.read("secret", "docs/plans.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read after the unlock: %q, %v", got, err)
	}
}
