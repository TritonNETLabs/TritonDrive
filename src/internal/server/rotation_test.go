package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// waitRotation waits for the rotation under way to stop, and returns it.
func waitRotation(t *testing.T, s *Server) KeyRotation {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if r := s.Rotation(); r != nil && !r.Running {
			return *r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the rotation did not finish")
	return KeyRotation{}
}

// restart reopens x's server with its key slots read again from disk: the
// ring holds what the slots do, and nothing a rotation retired.
func (x *fixture) restart() {
	x.t.Helper()
	k, err := keys.OpenKeeper(keys.KeeperOptions{Dir: x.cfg.DataDir, Logger: x.cfg.Logger})
	if err != nil {
		x.t.Fatal(err)
	}
	x.cfg.Keeper = k
	x.reopen()
}

// TestRotateKeys: a rotation puts a new master key in the slots, wraps every
// file key and stored secret under it, takes fresh snapshots, and retires
// the old one -- here and in the clouds. After a restart the node holds the
// new master key only, and everything opens; a new machine imports the pool
// with the recovery key made before.
func TestRotateKeys(t *testing.T) {
	x := newFixture(t, withKeeper(t), func(c *Config) { c.SMB, c.S3URL = true, "http://nas.example.com:9000" })
	tok := x.admin()
	accounts := []string{"disk1", "disk2"}
	dirs := []string{x.folder("disk1"), x.folder("disk2")}
	if err := x.s.CreatePool(ctx, "home", accounts); err != nil {
		t.Fatal(err)
	}
	x.s.CreateVolume(ctx, "photos", "single", 0)
	v, _ := x.s.Volume(ctx, "photos")
	photo := bytes.Repeat([]byte("JPEG"), 3000)
	v.WriteFile(ctx, "beach.jpg", photo, 0o644)
	x.s.TakeSnapshot(ctx, "photos", "before")
	v.WriteFile(ctx, "beach.jpg", []byte("cropped"), 0o644) // the snapshot keeps the first
	if err := x.s.SetGoogle(ctx, "client-id", "client-secret"); err != nil {
		t.Fatal(err)
	}
	x.s.CreateUser(ctx, "alice", "password1", false)
	if _, err := x.s.SetSMBPassword(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	s3, err := x.s.CreateS3Key(ctx, "alice", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := x.s.SetLinksOn(ctx, true); err != nil {
		t.Fatal(err)
	}
	link, err := x.s.CreateLink(ctx, "admin", LinkRequest{Volume: "photos", Path: "/beach.jpg"})
	if err != nil || link.URL == "" {
		t.Fatalf("CreateLink = %+v, %v", link, err)
	}
	before, _ := x.s.Keys(ctx)

	if _, err := x.s.RotateKeys(ctx, tok, "wrong one!"); !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong password: %v", err)
	}
	r, err := x.s.RotateKeys(ctx, tok, "correct horse")
	if err != nil || !r.Running {
		t.Fatalf("RotateKeys = %+v, %v", r, err)
	}
	r = waitRotation(t, x.s)
	// The file (live and kept), the accounts, the Google client, the SMB
	// password, the S3 key's secret and the link's code.
	if r.Stage != RotateDone || r.Error != "" || r.Rewrapped != 2 || r.Resealed != len(accounts)+4 || r.Retired != 1 {
		t.Fatalf("rotation = %+v", r)
	}
	st, _ := x.s.Keys(ctx)
	if st.Current == before.Current || len(st.Older) != 0 || !st.Saved || len(st.Slots) != 2 {
		t.Fatalf("keys after = %+v", st)
	}
	if _, raw, _ := x.s.store.current().ReadKeys(ctx); !bytes.Contains(raw, []byte(st.Current)) || bytes.Contains(raw, []byte(before.Current)) {
		t.Fatal("the pool's copy of the slots still names the old master key")
	}
	if _, ok, _ := x.s.setting(ctx, keyRotation); ok {
		t.Fatal("the rotation is still recorded")
	}

	x.restart()
	if x.s.cfg.Keys.Has(before.Current) {
		t.Fatal("the old master key came back")
	}
	v, err = x.s.Volume(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.ReadFile(ctx, "beach.jpg"); err != nil || string(got) != "cropped" {
		t.Fatalf("the file after: %q, %v", got, err)
	}
	// The one taken before; the schedule may take one as the pool opens.
	snaps, _ := x.s.Snapshots(ctx, "photos", false)
	i := slices.IndexFunc(snaps.Snapshots, func(s vfs.Snapshot) bool { return s.Name == "before" })
	if i < 0 {
		t.Fatalf("the snapshot after: %+v", snaps.Snapshots)
	}
	if old, err := v.Snapshot(ctx, snaps.Snapshots[i].ID); err != nil {
		t.Fatal(err)
	} else if got, err := old.ReadFile(ctx, "beach.jpg"); err != nil || !bytes.Equal(got, photo) {
		t.Fatalf("the snapshot's file after: %v", err)
	}
	if g, err := x.s.Google(ctx); err != nil || !g.Configured {
		t.Fatalf("the Google client after: %+v, %v", g, err)
	}
	if users, err := x.s.SMBUsers(ctx); err != nil || len(users) != 1 {
		t.Fatalf("SMB users after: %v, %v", users, err)
	}
	if _, secret, err := x.s.S3Key(ctx, s3.AccessKey); err != nil || secret != s3.Secret {
		t.Fatalf("the S3 key after: %v", err)
	}
	// The link's address is shown as it was, and opens the file.
	if ls, err := x.s.Links(ctx, "admin", false); err != nil || len(ls) != 1 || ls[0].URL != link.URL {
		t.Fatalf("the link after: %+v, %v; want its address %s", ls, err, link.URL)
	}
	if e, err := x.s.OpenLink(ctx, path.Base(link.URL), ""); err != nil || e.Name != "beach.jpg" {
		t.Fatalf("opening the link after: %+v, %v", e, err)
	}

	// A new machine, with the recovery key made before the rotation.
	x.s.Close()
	y := newFixture(t, withKeeper(t))
	y.admin()
	for i, a := range accounts {
		if _, err := y.s.AddAccount(ctx, AccountRequest{Name: a, Provider: "folder", Settings: map[string]string{"path": dirs[i]}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := y.s.ImportPool(ctx, "", accounts, rk.Key); err != nil {
		t.Fatal(err)
	}
	if st, _ := y.s.Keys(ctx); st.Current != x.s.cfg.Keys.Current() {
		t.Fatalf("imported keys = %+v", st)
	}
	v, _ = y.s.Volume(ctx, "photos")
	if got, err := v.ReadFile(ctx, "beach.jpg"); err != nil || string(got) != "cropped" {
		t.Fatalf("the imported file: %q, %v", got, err)
	}
}

// TestRotationGoesOnAfterARestart: a rotation stopped part way -- here
// just after the new master key went into the slots -- goes on when the
// node starts again, and a rotation asked for while one is recorded goes on
// with that one rather than starting another.
func TestRotationGoesOnAfterARestart(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	x.s.CreateVolume(ctx, "v", "single", 0)
	v, _ := x.s.Volume(ctx, "v")
	v.WriteFile(ctx, "f", []byte("data"), 0o644)
	old := x.cfg.Keeper.Status().Current
	id, err := x.cfg.Keeper.AddMaster()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rotationRecord{To: id, Started: x.clock.now()})
	x.s.setSetting(ctx, keyRotation, raw)

	x.restart()
	r := waitRotation(t, x.s)
	if r.Error != "" || r.Rewrapped != 1 || r.Retired != 1 {
		t.Fatalf("rotation after the restart = %+v", r)
	}
	if st := x.cfg.Keeper.Status(); st.Current != id || !slices.Equal(st.Masters, []string{id}) {
		t.Fatalf("keys = %+v (old %s)", st, old)
	}
	x.restart()
	v, _ = x.s.Volume(ctx, "v")
	if got, err := v.ReadFile(ctx, "f"); err != nil || string(got) != "data" {
		t.Fatalf("after: %q, %v", got, err)
	}
	if x.s.Rotation() != nil {
		t.Fatal("a rotation ran again after it was done")
	}

	// One recorded and stopped: asking again goes on with it.
	next, _ := x.cfg.Keeper.AddMaster()
	raw, _ = json.Marshal(rotationRecord{To: next, Started: x.clock.now()})
	x.s.setSetting(ctx, keyRotation, raw)
	tok, _, _ = x.s.Login(ctx, "admin", "correct horse")
	if _, err := x.s.RotateKeys(ctx, tok, "correct horse"); err != nil {
		t.Fatal(err)
	}
	waitRotation(t, x.s)
	if st := x.cfg.Keeper.Status(); st.Current != next || len(st.Masters) != 1 {
		t.Fatalf("keys = %+v; want %s alone", st, next)
	}
	_ = tok
}

// TestRotateWithoutAPool: secrets are sealed again, and the old master key
// retired, with no pool at all.
func TestRotateWithoutAPool(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.folder("d1")
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.RotateKeys(ctx, tok, "correct horse"); err != nil {
		t.Fatal(err)
	}
	if r := waitRotation(t, x.s); r.Error != "" || r.Resealed != 1 || r.Retired != 1 || r.Rewrapped != 0 {
		t.Fatalf("rotation = %+v", r)
	}
	x.restart()
	if _, err := x.s.Account(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
}
