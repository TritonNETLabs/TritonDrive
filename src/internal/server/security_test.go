package server

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys/tangtest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

func init() { lockedEvery = 20 * time.Millisecond }

// level is the security level in force, and what is waiting.
func (x *fixture) level() Security {
	x.t.Helper()
	sec, err := x.s.SecurityStatus(ctx)
	if err != nil {
		x.t.Fatal(err)
	}
	return sec
}

// slotKinds lists the kinds of the node's key slots, sorted.
func (x *fixture) slotKinds() []string {
	x.t.Helper()
	st, err := x.s.Keys(ctx)
	if err != nil {
		x.t.Fatal(err)
	}
	var out []string
	for _, s := range st.Slots {
		out = append(out, s.Kind)
	}
	slices.Sort(out)
	return out
}

// waitUnlocked waits for the node to unlock by itself.
func (x *fixture) waitUnlocked() {
	x.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if !x.s.Locked() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.t.Fatal("TritonDrive did not unlock")
}

// mustBeLocked checks the node is locked, and serves nothing.
func (x *fixture) mustBeLocked() {
	x.t.Helper()
	if !x.s.Locked() {
		x.t.Fatal("TritonDrive is not locked")
	}
	if _, err := x.s.FS(); !errors.Is(err, ErrNoPool) {
		x.t.Fatalf("the files while locked: %v", err)
	}
}

// TestSecurityAdmin (ADR-0049): at the Administrator level the key file
// goes; after a restart the node is locked, and only an administrator's
// password -- or a recovery key -- unlocks it. With the option, a user's
// password does too. A way in that goes is followed by a rotation. Back at
// Automatic it unlocks by itself again.
func TestSecurityAdmin(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreateVolume(ctx, "plain", "", 0); err != nil {
		t.Fatal(err)
	}
	x.write("plain", "a.txt", []byte("hello"))
	if _, err := x.s.CreateUser(ctx, "pat", "pat's password", false); err != nil {
		t.Fatal(err)
	}
	if sec := x.level(); sec.Level != keys.LevelAutomatic || sec.Wanted != nil || sec.Env || x.s.Locked() {
		t.Fatalf("a fresh node: %+v", sec)
	}

	// Refused without a recovery key; the password is asked for.
	admin := SecurityChoice{Level: keys.LevelAdmin}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", admin); !errors.Is(err, ErrConflict) ||
		err.Error() != "Can't switch to Administrator: save a recovery key first." {
		t.Fatalf("without a recovery key: %v", err)
	}
	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "safe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "wrong", admin); !errors.Is(err, ErrDenied) {
		t.Fatalf("a wrong password: %v", err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: "high"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no such level: %v", err)
	}
	before, _ := x.s.Keys(ctx)
	sec, err := x.s.SetSecurity(ctx, tok, "correct horse", admin)
	if err != nil || sec.Level != keys.LevelAdmin || len(sec.Also) != 0 || sec.Wanted != nil {
		t.Fatalf("to Administrator: %+v, %v", sec, err)
	}
	if got := x.slotKinds(); !slices.Equal(got, []string{keys.SlotAdmin, keys.SlotRecovery}) {
		t.Fatalf("slots: %v", got)
	}
	if _, err := os.Stat(filepath.Join(x.cfg.DataDir, keys.NodeKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the key file stayed: %v", err)
	}
	// The key file went: a copy of it opens nothing new.
	if r := waitRotation(t, x.s); r.Error != "" || r.Stage != RotateDone {
		t.Fatalf("the rotation: %+v", r)
	}
	if after, _ := x.s.Keys(ctx); after.Current == before.Current {
		t.Fatal("the master key was not rotated")
	}

	// A restart: locked. A user's password does not unlock it; an
	// administrator's does, and signs them in.
	x.restart()
	x.mustBeLocked()
	if _, _, err := x.s.UnlockWithPassword(ctx, "pat", "pat's password"); !errors.Is(err, ErrDenied) {
		t.Fatalf("a user, without the option: %v", err)
	}
	if _, _, err := x.s.UnlockWithPassword(ctx, "admin", "wrong"); !errors.Is(err, ErrDenied) {
		t.Fatalf("a wrong password: %v", err)
	}
	x.mustBeLocked()
	token, u, err := x.s.UnlockWithPassword(ctx, "admin", "correct horse")
	if err != nil || token == "" || u == nil || !u.Admin || x.s.Locked() {
		t.Fatalf("an administrator: %q %+v, %v", token, u, err)
	}
	if got, err := x.read("plain", "a.txt"); err != nil || string(got) != "hello" {
		t.Fatalf("the file: %q, %v", got, err)
	}

	// A sign-in to the web unlocks it too, and so does a recovery key.
	x.restart()
	if _, _, err := x.s.Login(ctx, "admin", "correct horse"); err != nil || x.s.Locked() {
		t.Fatalf("signing in: %v", err)
	}
	x.restart()
	if err := x.s.UnlockWithSecret(ctx, mistype(rk.Key)); !errors.Is(err, ErrDenied) {
		t.Fatalf("a mistyped recovery key: %v", err)
	}
	if err := x.s.UnlockWithSecret(ctx, rk.Key); err != nil || x.s.Locked() {
		t.Fatalf("the recovery key: %v", err)
	}

	// With the option, a user's password unlocks it -- over WebDAV too --
	// and signs them in to the web (ADR-0051).
	tok, _, _ = x.s.Login(ctx, "admin", "correct horse")
	sec, err = x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelAdmin, Also: []string{keys.AlsoUsers}})
	if err != nil || !slices.Equal(sec.Also, []string{keys.AlsoUsers}) {
		t.Fatalf("users too: %+v, %v", sec, err)
	}
	if got := x.slotKinds(); !slices.Equal(got, []string{keys.SlotAdmin, keys.SlotRecovery, keys.SlotUser}) {
		t.Fatalf("slots with users: %v", got)
	}
	x.restart()
	if token, u, err := x.s.UnlockWithPassword(ctx, "pat", "pat's password"); err != nil || token == "" || u == nil || u.Name != "pat" || u.Admin || x.s.Locked() {
		t.Fatalf("a user, with the option: %q %+v, %v", token, u, err)
	}
	x.restart()
	if err := x.s.Authenticate(ctx, "pat", "pat's password"); err != nil || x.s.Locked() {
		t.Fatalf("a user over WebDAV: %v", err)
	}

	// Taking the option away removes their slot, and rotates.
	tok, _, _ = x.s.Login(ctx, "admin", "correct horse")
	before, _ = x.s.Keys(ctx)
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", admin); err != nil {
		t.Fatal(err)
	}
	if r := waitRotation(t, x.s); r.Error != "" {
		t.Fatalf("the rotation: %+v", r)
	}
	if after, _ := x.s.Keys(ctx); after.Current == before.Current {
		t.Fatal("the master key was not rotated after a user's slot went")
	}
	x.restart()
	if _, _, err := x.s.UnlockWithPassword(ctx, "pat", "pat's password"); !errors.Is(err, ErrDenied) {
		t.Fatalf("a user, the option off again: %v", err)
	}

	// Back to Automatic: a restart unlocks by itself.
	tok, _, _ = x.s.Login(ctx, "admin", "correct horse")
	if sec, err := x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelAutomatic, Also: []string{keys.AlsoUsers}}); err != nil || sec.Level != keys.LevelAutomatic || len(sec.Also) != 0 {
		t.Fatalf("to Automatic: %+v, %v", sec, err)
	}
	x.restart()
	if x.s.Locked() {
		t.Fatal("locked at Automatic")
	}
	if got, err := x.read("plain", "a.txt"); err != nil || string(got) != "hello" {
		t.Fatalf("the file: %q, %v", got, err)
	}
}

// TestSecurityRecovery: at Recovery key only, two recovery keys are needed,
// and no password unlocks the node.
func TestSecurityRecovery(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	recovery := SecurityChoice{Level: keys.LevelRecovery, Also: []string{keys.AlsoServices}}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", recovery); err == nil || err.Error() != "Can't switch to Recovery key only: save two recovery keys first." {
		t.Fatalf("one recovery key: %v", err)
	}
	if _, err := x.s.AddPassphrase(ctx, tok, "correct horse", "", "a long enough passphrase"); err != nil {
		t.Fatal(err)
	}
	if sec, err := x.s.SetSecurity(ctx, tok, "correct horse", recovery); err != nil || sec.Level != keys.LevelRecovery || len(sec.Also) != 0 {
		t.Fatalf("to Recovery key only: %+v, %v", sec, err)
	}
	if got := x.slotKinds(); !slices.Equal(got, []string{keys.SlotPassphrase, keys.SlotRecovery}) {
		t.Fatalf("slots: %v", got)
	}
	waitRotation(t, x.s)
	x.restart()
	x.mustBeLocked()
	if _, _, err := x.s.UnlockWithPassword(ctx, "admin", "correct horse"); !errors.Is(err, ErrDenied) {
		t.Fatalf("an administrator at Recovery key only: %v", err)
	}
	// Signing in still works, and leaves it locked.
	if _, _, err := x.s.Login(ctx, "admin", "correct horse"); err != nil {
		t.Fatal(err)
	}
	x.mustBeLocked()
	if err := x.s.UnlockWithSecret(ctx, "a long enough passphrase"); err != nil || x.s.Locked() {
		t.Fatalf("the passphrase: %v", err)
	}
	x.restart()
	if err := x.s.UnlockWithSecret(ctx, rk.Key); err != nil || x.s.Locked() {
		t.Fatalf("the recovery key: %v", err)
	}
}

// TestSecurityNetwork: at Your network the node unlocks by itself while
// its Tang server answers; while it does not, it stays locked until an
// administrator signs in, or until the server answers again. The only Tang
// server stays while the level needs it.
func TestSecurityNetwork(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	srv := tangtest.New(t)
	network := SecurityChoice{Level: keys.LevelNetwork}
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", network); err == nil || err.Error() != "Can't switch to Your network: add a Tang server first." {
		t.Fatalf("without a Tang server: %v", err)
	}
	ts, err := x.s.AddTang(ctx, tok, "correct horse", srv.URL, srv.Signing().Thumbprint())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", network); err != nil {
		t.Fatal(err)
	}
	if got := x.slotKinds(); !slices.Equal(got, []string{keys.SlotAdmin, keys.SlotRecovery, keys.SlotTang}) {
		t.Fatalf("slots: %v", got)
	}
	if err := x.s.RemoveTang(ctx, tok, "correct horse", ts.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("removing the only Tang server: %v", err)
	}
	waitRotation(t, x.s)

	// The server answers: unlocked with nobody there.
	x.restart()
	x.waitUnlocked()

	// It does not: locked, until an administrator signs in.
	srv.SetDown(true)
	x.restart()
	time.Sleep(10 * lockedEvery)
	x.mustBeLocked()
	if _, _, err := x.s.Login(ctx, "admin", "correct horse"); err != nil || x.s.Locked() {
		t.Fatalf("an administrator: %v", err)
	}

	// Or until it answers again.
	x.restart()
	time.Sleep(5 * lockedEvery)
	x.mustBeLocked()
	srv.SetDown(false)
	x.waitUnlocked()
}

// TestSecurityEnv: a level the Docker settings choose wins: the web app
// cannot change it. It waits until it leaves enough ways in -- here a
// recovery key -- then comes into force by itself.
func TestSecurityEnv(t *testing.T) {
	srv := tangtest.New(t)
	x := newFixture(t, withKeeper(t), func(c *Config) {
		c.Security = &SecurityConfig{Level: keys.LevelNetwork, Also: []string{keys.AlsoServices},
			Tang: []TangPin{{URL: srv.URL, Thumbprint: srv.Signing().Thumbprint()}}}
	})
	tok := x.admin()
	x.pool(1)
	// The Tang server TD_TANG names was added at start.
	if ts, err := x.s.TangServers(ctx); err != nil || len(ts) != 1 || ts[0].URL != srv.URL {
		t.Fatalf("TD_TANG's server: %+v, %v", ts, err)
	}
	x.s.syncWays(ctx)
	sec := x.level()
	if sec.Level != keys.LevelAutomatic || !sec.Env || sec.Wanted == nil || sec.Wanted.Level != keys.LevelNetwork || sec.Pending != "save a recovery key first" {
		t.Fatalf("waiting for a recovery key: %+v", sec)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelAutomatic}); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed in the web app: %v", err)
	}
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	if sec := x.level(); sec.Level != keys.LevelNetwork || !slices.Equal(sec.Also, []string{keys.AlsoServices}) || sec.Wanted != nil {
		t.Fatalf("in force: %+v", sec)
	}
	// A service account may unlock it: it gets a way in.
	sa, err := x.s.CreateServiceAccount(ctx, "k8s")
	if err != nil {
		t.Fatal(err)
	}
	if got := x.slotKinds(); !slices.Equal(got, []string{keys.SlotAdmin, keys.SlotRecovery, keys.SlotService, keys.SlotTang}) {
		t.Fatalf("slots: %v", got)
	}
	waitRotation(t, x.s)
	srv.SetDown(true)
	x.restart()
	x.mustBeLocked()
	if _, err := x.s.ServiceShares(ctx, sa.Token, true, ""); err != nil || x.s.Locked() {
		t.Fatalf("the service account's token: %v", err)
	}
}

// TestSecurityPeople: at Administrator every administrator with a password
// is a way in. One who goes takes theirs, and the master key is rotated.
// The last administrator who can unlock the node stays.
func TestSecurityPeople(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelAdmin}); err != nil {
		t.Fatal(err)
	}
	waitRotation(t, x.s)
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", true); err != nil {
		t.Fatal(err)
	}
	if got := x.slotKinds(); !slices.Equal(got, []string{keys.SlotAdmin, keys.SlotAdmin, keys.SlotRecovery}) {
		t.Fatalf("slots with bob: %v", got)
	}
	if x.s.Rotation().Stage != RotateDone {
		t.Fatal("a new way in rotated the master key")
	}
	before, _ := x.s.Keys(ctx)
	if err := x.s.DeleteUser(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if got := x.slotKinds(); !slices.Equal(got, []string{keys.SlotAdmin, keys.SlotRecovery}) {
		t.Fatalf("slots without bob: %v", got)
	}
	waitRotation(t, x.s)
	if after, _ := x.s.Keys(ctx); after.Current == before.Current {
		t.Fatal("the master key was not rotated after bob went")
	}

	// Bob again, without a key pair (as an identity provider's
	// administrator without a password): the admin is the last who can
	// unlock it.
	if _, err := x.s.CreateUser(ctx, "bob", "bob's password", true); err != nil {
		t.Fatal(err)
	}
	if err := x.s.sys.Update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName("bob")
		if err != nil {
			return err
		}
		return tx.SetUserKey(u.ID, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.DeleteUser(ctx, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleting the last administrator who can unlock it: %v", err)
	}
	no := false
	if err := x.s.UpdateUser(ctx, "admin", UserUpdate{Admin: &no}); !errors.Is(err, ErrConflict) {
		t.Fatalf("demoting the last administrator who can unlock it: %v", err)
	}
	waitRotation(t, x.s)
}

// TestSecurityLockedProtocols: while locked, NFS clients are told to try
// again later, and nobody signs in to SMB.
func TestSecurityLockedProtocols(t *testing.T) {
	x := newFixture(t, withKeeper(t), func(c *Config) { c.SMB = true })
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreateVolume(ctx, "plain", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "plain", Path: "/",
		NFSClients: []NFSAccess{{Network: "10.0.0.0/8", Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSMBPassword(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelAdmin}); err != nil {
		t.Fatal(err)
	}
	waitRotation(t, x.s)
	x.restart()
	x.mustBeLocked()
	client := netip.MustParseAddr("10.1.2.3")
	if _, err := x.s.HostGrants(ctx, client); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("an NFS client while locked: %v", err)
	}
	if us, err := x.s.SMBUsers(ctx); err != nil || len(us) != 0 {
		t.Fatalf("SMB users while locked: %+v, %v", us, err)
	}
	changed := x.s.Changed()
	if _, _, err := x.s.Login(ctx, "admin", "correct horse"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("SMB was not told of the unlock")
	}
	if gs, err := x.s.HostGrants(ctx, client); err != nil || len(gs) != 1 {
		t.Fatalf("an NFS client once unlocked: %+v, %v", gs, err)
	}
	if us, err := x.s.SMBUsers(ctx); err != nil || len(us) != 1 {
		t.Fatalf("SMB users once unlocked: %+v, %v", us, err)
	}
}

// TestParseSecurity: the Docker settings' variables.
func TestParseSecurity(t *testing.T) {
	if c, err := ParseSecurity("", "", ""); c != nil || err != nil {
		t.Fatalf("nothing set: %+v, %v", c, err)
	}
	c, err := ParseSecurity(" Network ", "users, services", "http://tang.lan#abc, https://tang2.lan:8443/#def")
	if err != nil || c.Level != keys.LevelNetwork || !slices.Equal(c.Also, []string{"services", "users"}) ||
		!slices.Equal(c.Tang, []TangPin{{"http://tang.lan", "abc"}, {"https://tang2.lan:8443", "def"}}) {
		t.Fatalf("ParseSecurity = %+v, %v", c, err)
	}
	for _, bad := range [][3]string{
		{"high", "", ""},
		{"", "users", ""},
		{"", "", "http://tang.lan#abc"},
		{"admin", "admins", ""},
		{"recovery", "users", ""},
		{"network", "", "http://tang.lan"},
		{"network", "", "tang.lan#abc"},
	} {
		if _, err := ParseSecurity(bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("ParseSecurity(%q, %q, %q) took it", bad[0], bad[1], bad[2])
		}
	}
}

// TestLockedHow: the log says what unlocks a locked node.
func TestLockedHow(t *testing.T) {
	for _, c := range []struct {
		level string
		also  []string
		want  string
	}{
		{keys.LevelAdmin, nil, "it unlocks when an administrator signs in"},
		{keys.LevelAdmin, []string{keys.AlsoServices}, "it unlocks when an administrator signs in, or a service account connects"},
		{keys.LevelNetwork, []string{keys.AlsoServices, keys.AlsoUsers}, "it unlocks when a Tang server answers, or when any user signs in, or a service account connects"},
		{keys.LevelRecovery, nil, "a recovery key or passphrase unlocks it"},
		{keys.LevelAutomatic, nil, ""},
	} {
		if got := lockedHow(c.level, c.also); got != c.want {
			t.Errorf("lockedHow(%s, %v) = %q", c.level, c.also, got)
		}
	}
}

// levelPool is a pool whose machine chose c and, as it stopped, wanted a
// new master key: its records in the clouds hold both. It returns the
// pool's folders and a recovery key.
func levelPool(t *testing.T, c SecurityChoice) (dirs []string, recovery string) {
	t.Helper()
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	for _, n := range accounts3 {
		dirs = append(dirs, x.folder(n))
	}
	if err := x.s.CreatePool(ctx, "family", accounts3); err != nil {
		t.Fatal(err)
	}
	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", c); err != nil {
		t.Fatal(err)
	}
	if c.Level != keys.LevelAutomatic {
		waitRotation(t, x.s)
	}
	if err := x.s.setSetting(ctx, rotationWanted, []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Close(); err != nil {
		t.Fatal(err)
	}
	return dirs, rk.Key
}

// importAs imports the pool of dirs into a new machine, and signs its
// administrator in.
func importAs(t *testing.T, dirs []string, recovery string, tweak ...func(*Config)) (*fixture, string) {
	t.Helper()
	x := newMachine(t, dirs, tweak...)
	if _, err := x.s.ImportPool(ctx, "", accounts3, recovery); err != nil {
		t.Fatal(err)
	}
	tok, _, err := x.s.Login(ctx, "admin", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	return x, tok
}

// TestImportKeepsOwnLevel (ADR-0049): a new machine that imports a pool
// keeps its own security level. The old machine's, when it chose one above
// Automatic that is not this one's, is shown to administrators until one
// of them chooses: to keep this node's, or to switch. The same level with
// other options is not asked about. Nor does the import bring the old
// machine's wish for a new master key.
func TestImportKeepsOwnLevel(t *testing.T) {
	admin := SecurityChoice{Level: keys.LevelAdmin, Also: []string{keys.AlsoServices}}
	dirs, recovery := levelPool(t, admin)

	// At Automatic: it stays there, and is told.
	b, _ := importAs(t, dirs, recovery)
	sec := b.level()
	if sec.Level != keys.LevelAutomatic || sec.Wanted != nil || sec.Imported == nil ||
		sec.Imported.Level != keys.LevelAdmin || !slices.Equal(sec.Imported.Also, admin.Also) || b.s.Locked() {
		t.Fatalf("after the import: %+v", sec)
	}
	if got := b.slotKinds(); !slices.Equal(got, []string{keys.SlotNode, keys.SlotRecovery}) {
		t.Fatalf("slots after the import: %v", got)
	}
	if _, ok, _ := b.s.setting(ctx, rotationWanted); ok {
		t.Fatal("the old machine's wish for a new master key came with the pool")
	}
	b.restart()
	if sec := b.level(); sec.Level != keys.LevelAutomatic || sec.Imported == nil || b.s.Locked() {
		t.Fatalf("after a restart: %+v", sec)
	}
	if err := b.s.KeepSecurity(ctx); err != nil {
		t.Fatal(err)
	}
	if sec := b.level(); sec.Level != keys.LevelAutomatic || sec.Imported != nil {
		t.Fatalf("kept: %+v", sec)
	}
	b.s.Close()

	// An administrator switches to it: no longer asked.
	c, tok := importAs(t, dirs, recovery)
	if sec, err := c.s.SetSecurity(ctx, tok, "correct horse", admin); err != nil || sec.Level != keys.LevelAdmin ||
		!slices.Equal(sec.Also, admin.Also) || sec.Imported != nil {
		t.Fatalf("switched: %+v, %v", sec, err)
	}
	waitRotation(t, c.s)
	c.s.Close()

	// Already at that level, without the option: nothing to ask.
	d := newMachine(t, dirs)
	tok, _, _ = d.s.Login(ctx, "admin", "correct horse")
	if _, err := d.s.AddRecoveryKey(ctx, tok, "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelAdmin}); err != nil {
		t.Fatal(err)
	}
	waitRotation(t, d.s)
	if _, err := d.s.ImportPool(ctx, "", accounts3, recovery); err != nil {
		t.Fatal(err)
	}
	if sec := d.level(); sec.Level != keys.LevelAdmin || len(sec.Also) != 0 || sec.Imported != nil || sec.Wanted != nil {
		t.Fatalf("at the same level: %+v", sec)
	}
	if got := d.slotKinds(); !slices.Equal(got, []string{keys.SlotAdmin, keys.SlotRecovery, keys.SlotRecovery}) {
		t.Fatalf("slots at Administrator after the import: %v", got)
	}
	d.s.Close()

	// The Docker settings choose this node's level: nothing to ask.
	e, _ := importAs(t, dirs, recovery, func(c *Config) { c.Security = &SecurityConfig{Level: keys.LevelAutomatic} })
	if sec := e.level(); sec.Level != keys.LevelAutomatic || !sec.Env || sec.Imported != nil {
		t.Fatalf("with the Docker settings: %+v", sec)
	}
	e.s.Close()

	// The old machine at Automatic: nothing to ask either.
	dirs, recovery = levelPool(t, SecurityChoice{Level: keys.LevelAutomatic})
	f, _ := importAs(t, dirs, recovery)
	if sec := f.level(); sec.Level != keys.LevelAutomatic || sec.Imported != nil {
		t.Fatalf("from Automatic: %+v", sec)
	}
}
