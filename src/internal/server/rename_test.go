package server

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

func (x *fixture) setting(key string) (string, bool) {
	x.t.Helper()
	var v []byte
	var ok bool
	if err := x.s.view(ctx, func(tx systemstore.Tx) (err error) { v, ok, err = tx.Setting(key); return err }); err != nil {
		x.t.Fatal(err)
	}
	return string(v), ok
}

func (x *fixture) volumeNames() []string {
	x.t.Helper()
	vs, err := x.s.Volumes(ctx)
	if err != nil {
		x.t.Fatal(err)
	}
	var out []string
	for _, v := range vs {
		out = append(out, v.Name)
	}
	return out
}

func (x *fixture) info(volume string) vfs.VolumeInfo {
	x.t.Helper()
	f, err := x.s.FS()
	if err != nil {
		x.t.Fatal(err)
	}
	info, err := x.s.volumeInfo(ctx, f, volume)
	if err != nil {
		x.t.Fatal(err)
	}
	return info
}

// keptLock is the volume a kept lock's record names.
func (x *fixture) keptLock(protocol, key string) string {
	x.t.Helper()
	ls, err := x.s.SavedLocks(ctx, protocol)
	if err != nil {
		x.t.Fatal(err)
	}
	var rec struct {
		Volume string `json:"volume"`
	}
	json.Unmarshal(ls[key], &rec)
	return rec.Volume
}

// TestRenameVolume: shares, a protection change under way and the locks
// protocols keep follow a volume to its new name.
func TestRenameVolume(t *testing.T) {
	x := newFixture(t)
	x.admin()
	names := x.pool(3)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "taken", "single", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("v", 3, 3000)
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "v", Path: "/"}); err != nil {
		t.Fatal(err)
	}
	x.s.SaveLock("webdav", "t1", []byte(`{"volume":"v","root":"/f00","owner":3}`))
	x.s.SaveLock("webdav", "t2", []byte(`{"volume":"taken","root":"/x"}`))
	if _, err := x.s.SavedLocks(ctx, "webdav"); err != nil { // written
		t.Fatal(err)
	}
	x.s.SaveLock("nfs4", "k1", []byte(`{"volume":"v","file":7,"owner":"12"}`)) // waiting to be written

	// A protection change waiting for the daily limits.
	up := int64(1000)
	for _, n := range names {
		if err := x.s.UpdateAccount(ctx, n, AccountChange{DailyUpload: &up}); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.s.SetVolumeProfile(ctx, "v", "mirror"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the move to wait for the limits", func() bool { m, _ := x.moving("v"); return m.Paused == MoveLimits })

	for _, bad := range []string{"", "a/b", ".."} {
		if err := x.s.RenameVolume(ctx, "v", bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("renamed to %q: %v", bad, err)
		}
	}
	if err := x.s.RenameVolume(ctx, "v", "taken"); !errors.Is(err, ErrConflict) {
		t.Fatalf("renamed to a taken name: %v", err)
	}
	if err := x.s.RenameVolume(ctx, "ghost", "w"); err == nil {
		t.Fatal("renamed a missing volume")
	}
	if err := x.s.RenameVolume(ctx, "v", "v"); err != nil {
		t.Fatalf("renamed to its own name: %v", err)
	}

	if err := x.s.RenameVolume(ctx, "v", "w"); err != nil {
		t.Fatal(err)
	}
	if got := x.volumeNames(); len(got) != 2 || got[0] != "taken" || got[1] != "w" {
		t.Fatalf("volumes = %v", got)
	}
	if sh, err := x.s.Share(ctx, "docs"); err != nil || sh.Volume != "w" {
		t.Fatalf("share = %+v, %v", sh, err)
	}
	x.readBack("w", files)
	if got := x.keptLock("webdav", "t1"); got != "w" {
		t.Fatalf("a kept WebDAV lock names %q", got)
	}
	if got := x.keptLock("webdav", "t2"); got != "taken" {
		t.Fatalf("another volume's kept lock names %q", got)
	}
	if got := x.keptLock("nfs4", "k1"); got != "w" {
		t.Fatalf("a kept NFS lock waiting to be written names %q", got)
	}
	if _, ok := x.setting(volumeRename); ok {
		t.Fatal("the rename's note is left")
	}
	if _, ok := x.setting(volumeMoving + "v"); ok {
		t.Fatal("the move's record is left under the old name")
	}
	m, ok := x.moving("w")
	if !ok || m.To != "mirror" {
		t.Fatalf("the move under the new name = %+v, %v", m, ok)
	}
	waitFor(t, "the move to wait again", func() bool { m, _ := x.moving("w"); return m.Paused == MoveLimits && m.Total > 0 })

	// It goes on under the new name.
	up = 0
	for _, n := range names {
		if err := x.s.UpdateAccount(ctx, n, AccountChange{DailyUpload: &up}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the move to end", func() bool { _, ok := x.moving("w"); return !ok })
	if blocks, under := x.underProfile("w", "mirror"); blocks == 0 || under != blocks {
		t.Fatalf("%d of %d blocks under mirror", under, blocks)
	}

	// The old name is free again.
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
}

// TestRenameFinishesAfterARestart: a rename the node stopped in the
// middle of is finished when it starts again, whether the volume itself
// was renamed yet or not.
func TestRenameFinishesAfterARestart(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(1)
	for _, v := range []string{"a", "b"} {
		if _, err := x.s.CreateVolume(ctx, v, "", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "share-" + v, Volume: v, Path: "/"}); err != nil {
			t.Fatal(err)
		}
	}
	note := func(from, to string) {
		raw, _ := json.Marshal(renameNote{From: from, To: to})
		if err := x.s.update(ctx, func(tx systemstore.Tx) error { return tx.SetSetting(volumeRename, raw) }); err != nil {
			t.Fatal(err)
		}
	}

	// Stopped before the volume was renamed.
	note("a", "a2")
	x.reopen()
	if sh, _ := x.s.Share(ctx, "share-a"); sh.Volume != "a2" {
		t.Fatalf("share-a is on %q", sh.Volume)
	}
	if _, ok := x.setting(volumeRename); ok {
		t.Fatal("the note is left")
	}

	// Stopped after.
	note("b", "b2")
	f, _ := x.s.FS()
	if err := f.RenameVolume(ctx, "b", "b2"); err != nil {
		t.Fatal(err)
	}
	x.reopen()
	if sh, _ := x.s.Share(ctx, "share-b"); sh.Volume != "b2" {
		t.Fatalf("share-b is on %q", sh.Volume)
	}
	if got := x.volumeNames(); len(got) != 2 || got[0] != "a2" || got[1] != "b2" {
		t.Fatalf("volumes = %v", got)
	}
}

// TestRenamePrivateVolume: a private volume's key copies are sealed to its
// name, so they are sealed again under the new one; it must be open.
func TestRenamePrivateVolume(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("secret", 2, 3000)
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "secret", Path: "/", Access: []Access{{User: "bob"}}}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.RenameVolume(ctx, "secret", "vault"); err != nil {
		t.Fatal(err)
	}
	if got := x.holders("vault"); got != "[user:admin user:bob]" {
		t.Fatalf("holders = %s", got)
	}
	if got := x.copies("secret"); len(got) != 0 {
		t.Fatalf("copies under the old name: %v", got)
	}
	x.readBack("vault", files)

	// After a restart it is locked; the copies under its new name open it.
	x.reopen()
	if info := x.info("vault"); !info.Locked {
		t.Fatalf("after a restart: %+v", info)
	}
	if err := x.s.RenameVolume(ctx, "vault", "other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("renamed while locked: %v", err)
	}
	if _, err := x.s.OpenVolume(ctx, tok, "vault", "correct horse"); err != nil {
		t.Fatal(err)
	}
	x.readBack("vault", files)
	bob, _, err := x.s.Login(ctx, "bob", "bob's password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.LockVolume(ctx, tok, "vault"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.OpenVolume(ctx, bob, "vault", "bob's password"); err != nil {
		t.Fatalf("bob opens it: %v", err)
	}
}

// TestMakeVolumePrivate: a volume made private gets a key of its own,
// sealed for its people, and its files' keys are wrapped by it. After a
// restart it is locked, and opens with a password.
func TestMakeVolumePrivate(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreateVolume(ctx, "v", "", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("v", 3, 3000)
	if _, err := x.s.TakeSnapshot(ctx, "v", "before"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", false); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "v", Path: "/", Access: []Access{{User: "bob"}}}); err != nil {
		t.Fatal(err)
	}
	info, err := x.s.MakeVolumePrivate(ctx, "v")
	if err != nil || !info.Private || info.Locked {
		t.Fatalf("MakeVolumePrivate = %+v, %v", info, err)
	}
	if _, err := x.s.MakeVolumePrivate(ctx, "v"); !errors.Is(err, ErrConflict) {
		t.Fatalf("made private twice: %v", err)
	}
	if got := x.holders("v"); got != "[user:admin user:bob]" {
		t.Fatalf("holders = %s", got)
	}
	waitFor(t, "the file keys to be wrapped again", func() bool {
		x.s.priv.mu.Lock()
		defer x.s.priv.mu.Unlock()
		_, due := x.setting(volumeKeyChange + "v")
		return !due && !x.s.priv.changing["v"]
	})
	x.readBack("v", files)

	x.reopen()
	if info := x.info("v"); !info.Private || !info.Locked {
		t.Fatalf("after a restart: %+v", info)
	}
	v, _ := x.s.Volume(ctx, "v")
	if _, err := v.ReadFile(ctx, "f00"); err == nil {
		t.Fatal("a file of the locked volume reads")
	}
	if _, err := x.s.OpenVolume(ctx, tok, "v", "correct horse"); err != nil {
		t.Fatal(err)
	}
	x.readBack("v", files)
}
