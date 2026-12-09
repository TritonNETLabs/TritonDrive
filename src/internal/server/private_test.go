package server

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// copies lists who holds a copy of a volume's keys: "key holder" pairs,
// with the key ids replaced by k1, k2... in order of first appearance.
func (x *fixture) copies(volume string) []string {
	x.t.Helper()
	var ks []systemstore.VolumeKey
	if err := x.s.view(ctx, func(tx systemstore.Tx) (err error) { ks, err = tx.VolumeKeys(volume); return err }); err != nil {
		x.t.Fatal(err)
	}
	var out []string
	for _, k := range ks {
		out = append(out, k.Key+" "+k.Holder)
	}
	slices.Sort(out)
	return out
}

// holders lists who holds a copy of a volume's current key.
func (x *fixture) holders(volume string) string {
	x.t.Helper()
	f, _ := x.s.FS()
	cur, _, err := f.VolumeKey(ctx, volume)
	if err != nil {
		x.t.Fatal(err)
	}
	var out []string
	for _, c := range x.copies(volume) {
		if id, h, _ := strings.Cut(c, " "); id == cur {
			out = append(out, h)
		}
	}
	return fmt.Sprint(out)
}

// keyOf names a volume's current key, and says whether it is open.
func (x *fixture) keyOf(volume string) (string, bool) {
	x.t.Helper()
	f, _ := x.s.FS()
	k, open, err := f.VolumeKey(ctx, volume)
	if err != nil {
		x.t.Fatal(err)
	}
	return k, open
}

// waitKeyChange waits for a volume's key change to finish.
func (x *fixture) waitKeyChange(volume string) {
	x.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		_, due, err := x.s.setting(ctx, volumeKeyChange+volume)
		x.s.priv.mu.Lock()
		busy := x.s.priv.changing[volume]
		x.s.priv.mu.Unlock()
		if err != nil {
			x.t.Fatal(err)
		}
		if !due && !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.t.Fatalf("volume %s's key change did not finish", volume)
}

// read reads a file of a volume.
func (x *fixture) read(volume, p string) ([]byte, error) {
	v, err := x.s.Volume(ctx, volume)
	if err != nil {
		return nil, err
	}
	return v.ReadFile(ctx, p)
}

func (x *fixture) write(volume, p string, data []byte) {
	x.t.Helper()
	v, err := x.s.Volume(ctx, volume)
	if err == nil {
		err = v.WriteFile(ctx, p, data, 0o644)
	}
	if err != nil {
		x.t.Fatal(err)
	}
}

// TestPrivateVolumes: a private volume's key is sealed for every
// administrator, each member -- as shares give access -- and the node's
// recovery keys. A restart finds it locked; a member's share sign-in, an
// administrator's, or a recovery key opens it; a member's or
// administrator's lock locks it. Someone who stops being a member loses
// their copy, and the volume gets a new key.
func TestPrivateVolumes(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	info, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0)
	if err != nil || !info.Private || info.Locked {
		t.Fatalf("CreatePrivateVolume = %+v, %v", info, err)
	}
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second volume of the same name: %v", err)
	}
	if _, err := x.s.CreateVolume(ctx, "plain", "", 0); err != nil {
		t.Fatal(err)
	}
	if got := x.holders("secret"); got != "[user:admin]" {
		t.Fatalf("holders of a new volume = %s", got)
	}
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateUser(ctx, "carol", "carol's password", false); err != nil {
		t.Fatal(err)
	}
	if got := x.holders("secret"); got != "[user:admin]" {
		t.Fatalf("holders before a share = %s", got)
	}
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "secret", Path: "/docs", Access: []Access{{User: "bob", Writable: true}},
		NFSClients: []NFSAccess{{Network: "10.0.0.0/8", User: "carol"}}}); err != nil {
		t.Fatal(err)
	}
	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "safe")
	if err != nil {
		t.Fatal(err)
	}
	slot := slotHolder(rk.Slot.ID)
	if got, want := x.holders("secret"), fmt.Sprint([]string{slot, "user:admin", "user:bob", "user:carol"}); got != want {
		t.Fatalf("holders = %s, want %s", got, want)
	}
	if got := x.copies("plain"); len(got) != 0 {
		t.Fatalf("a plain volume has copies: %v", got)
	}
	data := []byte("the plans")
	x.write("secret", "docs/plans.txt", data)
	x.write("plain", "p.txt", []byte("not private"))

	// A restart: locked, the plain volume not.
	x.reopen()
	if _, open := x.keyOf("secret"); open {
		t.Fatal("open after a restart")
	}
	if _, err := x.read("secret", "docs/plans.txt"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("read after a restart: %v", err)
	}
	if _, err := x.read("plain", "p.txt"); err != nil {
		t.Fatalf("the plain volume: %v", err)
	}
	if !x.s.priv.anyLocked.Load() {
		t.Fatal("the server does not know a volume is locked")
	}

	// A member's share sign-in opens it; a wrong password does not.
	if err := x.s.Authenticate(ctx, "bob", "not bob's password"); err == nil {
		t.Fatal("a wrong password signed in")
	}
	if _, open := x.keyOf("secret"); open {
		t.Fatal("a wrong password opened it")
	}
	if err := x.s.Authenticate(ctx, "bob", "bob's password"); err != nil {
		t.Fatal(err)
	}
	if got, err := x.read("secret", "docs/plans.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read once bob signed in: %q, %v", got, err)
	}
	if x.s.priv.anyLocked.Load() {
		t.Fatal("the server thinks a volume is still locked")
	}

	// Locked by hand; opened with the recovery key, then by an
	// administrator's sign-in.
	if _, err := x.s.LockVolume(ctx, tok, "plain"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("locked a plain volume: %v", err)
	}
	if info, err := x.s.LockVolume(ctx, tok, "secret"); err != nil || !info.Locked {
		t.Fatalf("LockVolume = %+v, %v", info, err)
	}
	if _, err := x.read("secret", "docs/plans.txt"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("read after LockVolume: %v", err)
	}
	if _, err := x.s.OpenVolume(ctx, tok, "secret", "wrong one!"); !errors.Is(err, ErrDenied) {
		t.Fatalf("opened with a wrong secret: %v", err)
	}
	if info, err := x.s.OpenVolume(ctx, tok, "secret", strings.ToLower(rk.Key)); err != nil || info.Locked {
		t.Fatalf("OpenVolume with the recovery key = %+v, %v", info, err)
	}
	if _, err := x.s.LockVolume(ctx, tok, "secret"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.Login(ctx, "admin", "correct horse"); err != nil {
		t.Fatal(err)
	}
	if _, open := x.keyOf("secret"); !open {
		t.Fatal("an administrator's sign-in did not open it")
	}

	// A new administrator gets a copy at once; a new password gets a new
	// key pair, and a copy sealed for it.
	if _, err := x.s.CreateUser(ctx, "dave", "dave's password", true); err != nil {
		t.Fatal(err)
	}
	if got := x.holders("secret"); !strings.Contains(got, "user:dave") {
		t.Fatalf("a new administrator holds no copy: %s", got)
	}
	newPw := "bob's new password"
	if err := x.s.UpdateUser(ctx, "bob", UserUpdate{Password: &newPw}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.LockVolume(ctx, tok, "secret"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Authenticate(ctx, "bob", newPw); err != nil {
		t.Fatal(err)
	}
	if _, open := x.keyOf("secret"); !open {
		t.Fatal("bob's new password did not open it")
	}

	// Bob leaves: his copy goes, and the volume gets a new key that every
	// other holder has, and nothing is wrapped by the old one.
	old, _ := x.keyOf("secret")
	if _, err := x.s.UpdateShare(ctx, "docs", ShareRequest{Volume: "secret", Path: "/docs", NFSClients: []NFSAccess{{Network: "10.0.0.0/8", User: "carol"}}}); err != nil {
		t.Fatal(err)
	}
	x.waitKeyChange("secret")
	next, open := x.keyOf("secret")
	if next == old || !open {
		t.Fatalf("the key after bob left: %s (was %s), open %v", next, old, open)
	}
	for _, c := range x.copies("secret") {
		if !strings.HasPrefix(c, next+" ") {
			t.Fatalf("a copy of another key is left: %s", c)
		}
	}
	if got, want := x.holders("secret"), fmt.Sprint([]string{slot, "user:admin", "user:carol", "user:dave"}); got != want {
		t.Fatalf("holders after bob left = %s, want %s", got, want)
	}
	f, _ := x.s.FS()
	if n, err := f.StaleVolumeKeys(ctx, "secret"); err != nil || n != 0 {
		t.Fatalf("%d file versions not wrapped by the new key, %v", n, err)
	}
	x.reopen()
	if err := x.s.Authenticate(ctx, "bob", newPw); err != nil {
		t.Fatal(err)
	}
	if _, open := x.keyOf("secret"); open {
		t.Fatal("bob opened it after leaving")
	}
	if _, err := x.s.OpenVolume(ctx, tok, "secret", rk.Key); err != nil {
		t.Fatalf("the recovery key after the change: %v", err)
	}
	if got, err := x.read("secret", "docs/plans.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read after the change: %v", err)
	}

	// Deleted, its copies go.
	if err := x.s.DeleteShare(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.DeleteVolume(ctx, "secret"); err != nil {
		t.Fatal(err)
	}
	if got := x.copies("secret"); len(got) != 0 {
		t.Fatalf("copies of a deleted volume: %v", got)
	}
}

// TestPrivateVolumeChangesWhileLocked: someone who stops being a holder
// while the volume is locked loses their copy at once; the new key comes
// when the volume is next open, after a restart too.
func TestPrivateVolumeChangesWhileLocked(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	x.s.CreateUser(ctx, "bob", "bob's password", false)
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "secret", Path: "/", Access: []Access{{User: "bob"}}}); err != nil {
		t.Fatal(err)
	}
	x.write("secret", "f", []byte("data"))
	old, _ := x.keyOf("secret")
	if _, err := x.s.LockVolume(ctx, tok, "secret"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.DeleteUser(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if got := x.holders("secret"); got != "[user:admin]" {
		t.Fatalf("holders once bob is gone = %s", got)
	}
	if _, due, _ := x.s.setting(ctx, volumeKeyChange+"secret"); !due {
		t.Fatal("no key change due")
	}
	if k, _ := x.keyOf("secret"); k != old {
		t.Fatal("the key changed while locked")
	}
	x.reopen()
	if _, _, err := x.s.Login(ctx, "admin", "correct horse"); err != nil {
		t.Fatal(err)
	}
	x.waitKeyChange("secret")
	if k, open := x.keyOf("secret"); k == old || !open {
		t.Fatalf("after opening: key %s (was %s), open %v", k, old, open)
	}
	if got, err := x.read("secret", "f"); err != nil || string(got) != "data" {
		t.Fatalf("read: %q, %v", got, err)
	}
}

// TestPrivateVolumeNeedsAHolder: a private volume nobody could open is
// refused.
func TestPrivateVolumeNeedsAHolder(t *testing.T) {
	x := newFixture(t)
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("a private volume without holders: %v", err)
	}
	if _, err := x.s.Volume(ctx, "secret"); err == nil {
		t.Fatal("it was made")
	}
}

// TestImportPrivateVolume: a new machine imports a pool with a private
// volume. It is locked. The new machine's own administrator, whose key
// pair is not the one the copies were sealed for, opens it with the
// recovery key, and from then on with their password; a member who came
// with the pool opens it with theirs at a share sign-in.
func TestImportPrivateVolume(t *testing.T) {
	c := &clock{t: time.Now().UTC()}
	cfg := testConfig(t, nil, t.TempDir(), c)
	withKeeper(t)(&cfg)
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, _ := s.Setup(ctx, "admin", "correct horse")
	var dirs []string
	for _, n := range accounts3 {
		dir := t.TempDir()
		dirs = append(dirs, dir)
		if _, err := s.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dir}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreatePool(ctx, "family", accounts3); err != nil {
		t.Fatal(err)
	}
	rk, err := s.AddRecoveryKey(ctx, tok, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePrivateVolume(ctx, "secret", "parity", 0); err != nil {
		t.Fatal(err)
	}
	s.CreateUser(ctx, "bob", "bob's password", false)
	if _, err := s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "secret", Path: "/", Access: []Access{{User: "bob"}}}); err != nil {
		t.Fatal(err)
	}
	v, _ := s.Volume(ctx, "secret")
	if err := v.WriteFile(ctx, "plans.txt", []byte("the plans"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	b := newMachine(t, dirs)
	if _, err := b.s.ImportPool(ctx, "", accounts3, rk.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := b.read("secret", "plans.txt"); !errors.Is(err, vfs.ErrVolumeLocked) {
		t.Fatalf("read after the import: %v", err)
	}
	btok, _, err := b.s.Login(ctx, "admin", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if _, open := b.keyOf("secret"); open {
		t.Fatal("the new machine's administrator opened it with copies sealed for another key pair")
	}
	if _, err := b.s.OpenVolume(ctx, btok, "secret", "correct horse"); !errors.Is(err, ErrDenied) {
		t.Fatalf("opened with the new administrator's password before a copy was sealed for it: %v", err)
	}
	if _, err := b.s.OpenVolume(ctx, btok, "secret", rk.Key); err != nil {
		t.Fatal(err)
	}
	if got, err := b.read("secret", "plans.txt"); err != nil || string(got) != "the plans" {
		t.Fatalf("read once opened with the recovery key: %q, %v", got, err)
	}
	if _, err := b.s.LockVolume(ctx, btok, "secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.OpenVolume(ctx, btok, "secret", "correct horse"); err != nil {
		t.Fatalf("the new administrator's password, once the volume was open: %v", err)
	}
	if _, err := b.s.LockVolume(ctx, btok, "secret"); err != nil {
		t.Fatal(err)
	}
	if err := b.s.Authenticate(ctx, "bob", "bob's password"); err != nil {
		t.Fatal(err)
	}
	if got, err := b.read("secret", "plans.txt"); err != nil || string(got) != "the plans" {
		t.Fatalf("read once bob, who came with the pool, signed in: %q, %v", got, err)
	}
}
