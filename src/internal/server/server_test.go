package server

import (
	"bytes"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/vfstest"
)

func TestOpenValidation(t *testing.T) {
	if _, err := Open(ctx, Config{}); err == nil {
		t.Fatal("opened without a data directory and keys")
	}
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := Open(ctx, Config{DataDir: file, Keys: vfstest.Keys(t)}); err == nil {
		t.Fatal("opened with a file as the data directory")
	}
	// A data directory holding a database it cannot read.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "system.db"), []byte("not a database, definitely not"), 0o600)
	if _, err := Open(ctx, Config{DataDir: dir, Keys: vfstest.Keys(t)}); err == nil {
		t.Fatal("opened over a corrupt system database")
	}
	_, err := Open(ctx, Config{DataDir: t.TempDir(), Keys: vfstest.Keys(t), Database: "nosuch"})
	if err == nil || !strings.Contains(err.Error(), "available: sqlite") {
		t.Fatalf("an unknown database driver: %v", err)
	}
}

func TestSetupAndSessions(t *testing.T) {
	x := newFixture(t)
	s := x.s
	if need, err := s.SetupNeeded(ctx); err != nil || !need {
		t.Fatalf("SetupNeeded = %v, %v", need, err)
	}
	if _, _, err := s.Setup(ctx, "Bad Name", "correct horse"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad name: %v", err)
	}
	if _, _, err := s.Setup(ctx, "admin", "short"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short password: %v", err)
	}
	if _, _, err := s.Setup(ctx, "admin", strings.Repeat("x", 73)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("long password: %v", err)
	}
	tok, u, err := s.Setup(ctx, "admin", "correct horse")
	if err != nil || !u.Admin || u.Name != "admin" || tok == "" {
		t.Fatalf("Setup = %q %+v %v", tok, u, err)
	}
	if _, _, err := s.Setup(ctx, "other", "correct horse"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second setup: %v", err)
	}
	if need, _ := s.SetupNeeded(ctx); need {
		t.Fatal("setup still needed")
	}
	if got, err := s.Session(ctx, tok); err != nil || got.Name != "admin" {
		t.Fatalf("Session = %+v, %v", got, err)
	}
	for name, pw := range map[string]string{"admin": "wrong password", "nobody": "correct horse"} {
		if _, _, err := s.Login(ctx, name, pw); !errors.Is(err, ErrDenied) {
			t.Errorf("Login(%s): %v", name, err)
		}
	}
	tok2, _, err := s.Login(ctx, "ADMIN", "correct horse") // names are case-insensitive at sign-in
	if err != nil {
		t.Fatal(err)
	}
	s.CreateUser(ctx, "share-only", "password1", false)
	if _, _, err := s.Login(ctx, "share-only", "password1"); !errors.Is(err, ErrDenied) {
		t.Fatalf("share user signed in to the web application: %v", err)
	}
	if err := s.Logout(ctx, tok2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Session(ctx, tok2); !errors.Is(err, ErrDenied) {
		t.Fatalf("session after logout: %v", err)
	}
	if _, err := s.Session(ctx, "made-up"); !errors.Is(err, ErrDenied) {
		t.Fatalf("unknown token: %v", err)
	}
	// Sessions slide: used within their week they stay alive.
	x.clock.advance(4 * 24 * time.Hour)
	if _, err := s.Session(ctx, tok); err != nil {
		t.Fatal("session expired early:", err)
	}
	x.clock.advance(5 * 24 * time.Hour)
	if _, err := s.Session(ctx, tok); err != nil {
		t.Fatal("used session was not extended:", err)
	}
	x.clock.advance(8 * 24 * time.Hour)
	if _, err := s.Session(ctx, tok); !errors.Is(err, ErrDenied) {
		t.Fatalf("idle session still valid: %v", err)
	}
}

func TestUsers(t *testing.T) {
	x := newFixture(t)
	s := x.s
	tok := x.admin()
	if _, err := s.CreateUser(ctx, "alice", "password1", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, "alice", "password1", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := s.CreateUser(ctx, "-x", "password1", false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := s.CreateUser(ctx, "bob", "short", false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short password: %v", err)
	}
	users, err := s.Users(ctx)
	if err != nil || len(users) != 2 || users[0].Name != "admin" || users[1].Admin {
		t.Fatalf("Users = %+v, %v", users, err)
	}

	// Share sign-in, remembered briefly, forgotten when the password changes.
	if err := s.Authenticate(ctx, "alice", "password1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Authenticate(ctx, "alice", "password1"); err != nil {
		t.Fatal("cached sign-in failed:", err)
	}
	if err := s.Authenticate(ctx, "alice", "nope"); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("wrong password: %v", err)
	}
	if err := s.Authenticate(ctx, "nobody", "password1"); !errors.Is(err, adapter.ErrDenied) {
		t.Fatalf("unknown user: %v", err)
	}
	pw := "password2"
	if err := s.UpdateUser(ctx, "alice", UserUpdate{Password: &pw}); err != nil {
		t.Fatal(err)
	}
	if err := s.Authenticate(ctx, "alice", "password1"); !errors.Is(err, adapter.ErrDenied) {
		t.Fatal("old password still accepted after a change")
	}
	if err := s.Authenticate(ctx, "alice", "password2"); err != nil {
		t.Fatal(err)
	}
	short := "x"
	if err := s.UpdateUser(ctx, "alice", UserUpdate{Password: &short}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short password update: %v", err)
	}
	if err := s.UpdateUser(ctx, "ghost", UserUpdate{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing: %v", err)
	}

	// The last administrator keeps the role.
	no, yes := false, true
	if err := s.UpdateUser(ctx, "admin", UserUpdate{Admin: &no}); !errors.Is(err, ErrConflict) {
		t.Fatalf("demote the last admin: %v", err)
	}
	if err := s.DeleteUser(ctx, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete the last admin: %v", err)
	}
	if err := s.UpdateUser(ctx, "alice", UserUpdate{Admin: &yes}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(ctx, "admin", UserUpdate{Admin: &no}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Session(ctx, tok); !errors.Is(err, ErrDenied) {
		t.Fatal("a demoted administrator's session still works")
	}
	// A password change ends the user's sessions.
	atok, _, _ := s.Login(ctx, "alice", "password2")
	pw3 := "password3"
	s.UpdateUser(ctx, "alice", UserUpdate{Password: &pw3})
	if _, err := s.Session(ctx, atok); !errors.Is(err, ErrDenied) {
		t.Fatal("session survived a password change")
	}
	if err := s.DeleteUser(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, "admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
	if err := s.VerifyPassword(ctx, "alice", "password3"); err != nil {
		t.Fatal(err)
	}
}

func TestProvidersAndAccounts(t *testing.T) {
	x := newFixture(t, func(c *Config) {
		c.ExtraProviders = []Provider{{ID: "extra", Label: "Zzz extra", Domain: func(map[string]string) (string, error) { return "extra/x", nil }}}
	})
	s := x.s
	ps := s.Providers()
	if len(ps) != 4 || ps[0].ID != "gdrive" || ps[len(ps)-1].ID != "extra" {
		t.Fatalf("providers = %+v", ps)
	}

	dir := t.TempDir()
	a, err := s.AddAccount(ctx, AccountRequest{Name: "disk", Provider: "folder", Settings: map[string]string{"path": dir}, Quota: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if a.Domain != "folder/"+strings.Trim(filepath.ToSlash(dir), "/") || a.Total <= 0 || a.Free < 0 || a.Quota != 1<<30 || a.Details["path"] != dir {
		t.Fatalf("account = %+v", a)
	}
	for name, req := range map[string]AccountRequest{
		"bad name":       {Name: "a b", Provider: "folder", Settings: map[string]string{"path": dir}},
		"negative quota": {Name: "a", Provider: "folder", Settings: map[string]string{"path": dir}, Quota: -1},
		"no provider":    {Name: "a", Provider: "nope"},
		"oauth":          {Name: "a", Provider: "gdrive"},
		"missing field":  {Name: "a", Provider: "folder", Settings: map[string]string{}},
		"unknown field":  {Name: "a", Provider: "folder", Settings: map[string]string{"path": dir, "colour": "red"}},
		"relative path":  {Name: "a", Provider: "folder", Settings: map[string]string{"path": "rel/dir"}},
		"s3 without a size": {Name: "a", Provider: "s3", Settings: map[string]string{
			"endpoint": "http://127.0.0.1:1", "bucket": "b", "access_key": "k", "secret_key": "s"}},
	} {
		if _, err := s.AddAccount(ctx, req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.AddAccount(ctx, AccountRequest{Name: "disk", Provider: "folder", Settings: map[string]string{"path": t.TempDir()}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.AddAccount(ctx, AccountRequest{Name: "again", Provider: "folder", Settings: map[string]string{"path": dir + "/"}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("same storage twice: %v", err)
	}
	if _, err := s.AddAccount(ctx, AccountRequest{Name: "rooty", Provider: "folder", Settings: map[string]string{"path": "/"}}); err != nil {
		t.Fatal("the filesystem root as a folder account:", err)
	}
	// An S3 endpoint nobody answers: the test reports it, and nothing is saved.
	s3 := AccountRequest{Name: "s3", Provider: "s3", Settings: map[string]string{
		"endpoint": "http://127.0.0.1:1", "bucket": "b", "access_key": "k", "secret_key": "s", "prefix": "/td/", "path_style": "true", "region": ""},
		Quota: 1 << 40}
	if _, err := s.TestAccount(ctx, s3); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable S3: %v", err)
	}
	if _, err := s.AddAccount(ctx, s3); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("add unreachable S3: %v", err)
	}
	if _, err := s.TestAccount(ctx, AccountRequest{Provider: "folder", Settings: map[string]string{"path": "nope"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("test with a bad path: %v", err)
	}
	if _, err := s.TestAccount(ctx, AccountRequest{Provider: "zz"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("test unknown provider: %v", err)
	}
	d, _ := s.providers["s3"].Domain(map[string]string{"endpoint": "https://S3.Example.com:9000", "bucket": "b", "prefix": "/p/"})
	if d != "s3/s3.example.com:9000/b/p" {
		t.Fatalf("s3 domain = %q", d)
	}
	pr, err := s.TestAccount(ctx, AccountRequest{Provider: "folder", Settings: map[string]string{"path": t.TempDir()}})
	if err != nil || pr.Total <= 0 || len(pr.Pools) != 0 {
		t.Fatalf("TestAccount = %+v, %v", pr, err)
	}

	accts, err := s.Accounts(ctx)
	if err != nil || len(accts) != 2 || accts[0].Name != "disk" {
		t.Fatalf("Accounts = %+v, %v", accts, err)
	}
	if got, err := s.RefreshAccount(ctx, "disk"); err != nil || got.Checked == nil || got.Error != "" {
		t.Fatalf("Refresh = %+v, %v", got, err)
	}
	os.RemoveAll(dir) // the folder disappears: the refresh records why
	os.WriteFile(dir, []byte("now a file"), 0o600)
	if got, err := s.RefreshAccount(ctx, "disk"); err != nil || got.Error == "" {
		t.Fatalf("Refresh of a broken account = %+v, %v", got, err)
	}
	if _, err := s.RefreshAccount(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("refresh missing: %v", err)
	}
	if err := s.SetAccountQuota(ctx, "disk", 5); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountQuota(ctx, "disk", -5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative quota: %v", err)
	}
	if err := s.SetAccountQuota(ctx, "ghost", 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("quota on missing: %v", err)
	}
	if _, err := s.Account(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing account: %v", err)
	}
	if err := s.DeleteAccount(ctx, "disk"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(ctx, "disk"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
}

func TestGoogleAccounts(t *testing.T) {
	g := newFakeGoogle(t)
	x := newFixture(t, func(c *Config) { c.Google = g.endpoints() })
	s := x.s
	x.admin()
	s.CreateUser(ctx, "other", "password1", true)
	if _, err := s.StartGoogle(ctx, "admin", "g", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("start before configuring the client: %v", err)
	}
	if err := s.SetGoogle(ctx, "id", " "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty secret: %v", err)
	}
	if err := s.SetGoogle(ctx, "id", "secret"); err != nil {
		t.Fatal(err)
	}
	gs, err := s.Google(ctx)
	if err != nil || !gs.Configured || gs.ClientID != "id" || gs.RedirectURL != "https://nas.example.com/api/oauth/google/callback" {
		t.Fatalf("Google = %+v, %v", gs, err)
	}
	for name, call := range map[string]func() error{
		"bad name": func() error { _, err := s.StartGoogle(ctx, "admin", "a b", 0); return err },
		"negative": func() error { _, err := s.StartGoogle(ctx, "admin", "g", -1); return err },
	} {
		if err := call(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	start := func() string {
		t.Helper()
		u, err := s.StartGoogle(ctx, "admin", "gdrive1", 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		parsed, _ := url.Parse(u)
		q := parsed.Query()
		if !strings.HasPrefix(u, "https://accounts.example/auth?") || q.Get("redirect_uri") != gs.RedirectURL || q.Get("access_type") != "offline" {
			t.Fatalf("auth URL = %s", u)
		}
		return q.Get("state")
	}
	if _, _, err := s.FinishGoogle(ctx, "admin", "unknown-state", "good-code"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown state: %v", err)
	}
	if _, _, err := s.FinishGoogle(ctx, "other", start(), "good-code"); !errors.Is(err, ErrDenied) {
		t.Fatalf("another admin's state: %v", err)
	}
	st := start()
	x.clock.advance(time.Hour)
	if _, _, err := s.FinishGoogle(ctx, "admin", st, "good-code"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired state: %v", err)
	}
	if _, _, err := s.FinishGoogle(ctx, "admin", start(), "bad-code"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("bad code: %v", err)
	}
	st = start()
	a, _, err := s.FinishGoogle(ctx, "admin", st, "good-code")
	if err != nil {
		t.Fatal(err)
	}
	if a.Provider != "gdrive" || a.Domain != "google/person@example.com" || a.Total != 15<<30 || a.Used != 1000 || a.Quota != 1<<30 {
		t.Fatalf("google account = %+v", a)
	}
	if len(a.Details) != 0 {
		t.Fatalf("google credentials shown: %v", a.Details)
	}
	if _, _, err := s.FinishGoogle(ctx, "admin", st, "good-code"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("state reused: %v", err)
	}
	if _, err := s.StartGoogle(ctx, "admin", "gdrive1", 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("name taken: %v", err)
	}
	u2, _ := s.StartGoogle(ctx, "admin", "gdrive2", 0)
	parsed, _ := url.Parse(u2)
	if _, _, err := s.FinishGoogle(ctx, "admin", parsed.Query().Get("state"), "good-code"); !errors.Is(err, ErrConflict) {
		t.Fatalf("the same Google account twice: %v", err)
	}

	// Without a public URL there is no redirect address.
	y := newFixture(t, func(c *Config) { c.PublicURL = ""; c.Google = g.endpoints() })
	y.admin()
	y.s.SetGoogle(ctx, "id", "secret")
	if _, err := y.s.StartGoogle(ctx, "admin", "g", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no public URL: %v", err)
	}
}

func TestNoPoolYet(t *testing.T) {
	x := newFixture(t)
	s := x.s
	if _, err := s.FS(); !errors.Is(err, ErrNoPool) {
		t.Fatalf("FS: %v", err)
	}
	if _, err := s.Volumes(ctx); !errors.Is(err, ErrNoPool) {
		t.Fatalf("Volumes: %v", err)
	}
	if _, err := s.CreateVolume(ctx, "v", "single", 0); !errors.Is(err, ErrNoPool) {
		t.Fatalf("CreateVolume: %v", err)
	}
	for name, err := range map[string]error{
		"quota":    s.SetVolumeQuota(ctx, "v", 1),
		"delete":   s.DeleteVolume(ctx, "v"),
		"snapshot": s.Snapshot(ctx),
		"scrub":    s.Scrub(ctx, false),
		"add":      s.AddToPool(ctx, "x"),
	} {
		if !errors.Is(err, ErrNoPool) && !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.Volume(ctx, "v"); !errors.Is(err, ErrNoPool) {
		t.Fatalf("Volume: %v", err)
	}
	if ps, err := s.PoolStatus(ctx); err != nil || ps.Exists {
		t.Fatalf("PoolStatus = %+v, %v", ps, err)
	}
	if g, err := s.Grants(ctx, "anyone"); err != nil || g != nil {
		t.Fatalf("Grants = %v, %v", g, err)
	}
	profiles, err := s.Profiles(ctx)
	if err != nil || len(profiles) != 5 || profiles[0].Available {
		t.Fatalf("Profiles = %+v, %v", profiles, err)
	}
	if err := s.CreatePool(ctx, "", []string{"a"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("pool without a name: %v", err)
	}
	if err := s.CreatePool(ctx, "p", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("pool without accounts: %v", err)
	}
	x.folder("a")
	if err := s.CreatePool(ctx, "p", []string{"a", "a"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("account listed twice: %v", err)
	}
	if err := s.CreatePool(ctx, "p", []string{"ghost"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown account: %v", err)
	}
}

func TestPoolLifecycle(t *testing.T) {
	x := newFixture(t)
	s := x.s
	x.admin()
	x.pool(3)
	ps, err := s.PoolStatus(ctx)
	if err != nil || !ps.Exists || ps.Name != "home" || ps.Health != "healthy" || len(ps.Accounts) != 3 {
		t.Fatalf("PoolStatus = %+v, %v", ps, err)
	}
	if err := s.CreatePool(ctx, "again", []string{"disk1"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second pool: %v", err)
	}
	profiles, _ := s.Profiles(ctx)
	avail := map[string]bool{}
	for _, p := range profiles {
		avail[p.Name] = p.Available
	}
	if !avail["single"] || !avail["mirror"] || !avail["mirror3"] || !avail["parity"] || avail["parity2"] {
		t.Fatalf("available profiles = %v", avail)
	}
	if _, err := s.CreateVolume(ctx, "v", "parity2", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("profile needing more accounts: %v", err)
	}
	if _, err := s.CreateVolume(ctx, "v", "raid0", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown profile: %v", err)
	}
	info, err := s.CreateVolume(ctx, "media", "parity", 0)
	if err != nil || info.Profile != "parity" || info.Free == 0 {
		t.Fatalf("CreateVolume = %+v, %v", info, err)
	}
	if _, err := s.CreateVolume(ctx, "plain", "", 1000); err != nil {
		t.Fatal("default profile:", err)
	}
	vol, _ := s.Volume(ctx, "media")
	data := bytes.Repeat([]byte("TritonDrive "), 500)
	if err := vol.WriteFile(ctx, "film.mkv", data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.SetVolumeQuota(ctx, "plain", 5); err != nil {
		t.Fatal(err)
	}
	vols, _ := s.Volumes(ctx)
	if len(vols) != 2 || vols[0].Used != int64(len(data)) {
		t.Fatalf("Volumes = %+v", vols)
	}

	// Grow the pool while a file is open: the handle survives the swap.
	f, err := vol.Open(ctx, "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	x.folder("disk4")
	if err := s.AddToPool(ctx, "disk4"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToPool(ctx, "disk4"); !errors.Is(err, ErrConflict) {
		t.Fatalf("add twice: %v", err)
	}
	got := make([]byte, len(data))
	if _, err := f.ReadAt(got, 0); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read across a pool reload: %v", err)
	}
	f.Close()
	if err := s.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if ps, _ := s.PoolStatus(ctx); ps.LastSnapshot == nil || len(ps.Accounts) != 4 || ps.StoredBytes == 0 {
		t.Fatalf("after growing: %+v", ps)
	}

	// Drain disk1 and take it out; the data stays readable.
	if err := s.RemoveFromPool(ctx, "disk1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("remove without draining: %v", err)
	}
	if err := s.DeleteAccount(ctx, "disk1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete a pool member: %v", err)
	}
	if err := s.SetDraining(ctx, "disk1", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDraining(ctx, "disk2", true); !errors.Is(err, ErrConflict) {
		t.Fatalf("draining below what the parity volume needs: %v", err)
	}
	x.waitJobs()
	for _, j := range s.Jobs() {
		if j.Error != "" {
			t.Fatalf("job %s failed: %s", j.Name, j.Error)
		}
	}
	if err := s.RemoveFromPool(ctx, "disk1"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveFromPool(ctx, "disk1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("remove twice: %v", err)
	}
	if err := s.SetDraining(ctx, "disk1", true); !errors.Is(err, ErrConflict) {
		t.Fatalf("drain a non-member: %v", err)
	}
	if got, err := vol.ReadFile(ctx, "film.mkv"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read after removing an account: %v", err)
	}
	if err := s.DeleteAccount(ctx, "disk1"); err != nil {
		t.Fatal(err)
	}

	// Scrub runs in the background and reports.
	if err := s.Scrub(ctx, true); err != nil {
		t.Fatal(err)
	}
	x.waitJobs()
	if ps, _ := s.PoolStatus(ctx); ps.LastDeepScrub == nil || ps.Health != "healthy" {
		t.Fatalf("after scrub: %+v", ps)
	}
	if err := s.DeleteVolume(ctx, "plain"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVolume(ctx, "plain"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("delete missing volume: %v", err)
	}
}

func TestRestartReopensPool(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(2)
	x.s.CreateVolume(ctx, "v", "mirror", 0)
	v, _ := x.s.Volume(ctx, "v")
	v.WriteFile(ctx, "a.txt", []byte("survives restarts"), 0o644)
	x.reopen()
	v, err := x.s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.ReadFile(ctx, "a.txt"); err != nil || string(got) != "survives restarts" {
		t.Fatalf("after restart: %q %v", got, err)
	}
	if _, err := x.s.Session(ctx, "nope"); !errors.Is(err, ErrDenied) {
		t.Fatal("session check after restart")
	}
	// A pool whose placement database vanished cannot reopen.
	x.s.Close()
	os.Remove(filepath.Join(x.cfg.DataDir, "placements.db"))
	if _, err := Open(ctx, x.cfg); err == nil {
		t.Fatal("reopened a pool without its placement database")
	}
}

func TestShares(t *testing.T) {
	x := newFixture(t)
	s := x.s
	x.admin()
	s.CreateUser(ctx, "alice", "password1", false)
	s.CreateUser(ctx, "bob", "password1", false)
	if _, err := s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "v"}); !errors.Is(err, ErrNoPool) {
		t.Fatalf("share without a pool: %v", err)
	}
	x.pool(1)
	s.CreateVolume(ctx, "v", "single", 0)
	for name, req := range map[string]ShareRequest{
		"bad name":    {Name: "a b", Volume: "v"},
		"user twice":  {Name: "a", Volume: "v", Access: []Access{{User: "alice"}, {User: "alice"}}},
		"nul in path": {Name: "a", Volume: "v", Path: "x\x00y"},
	} {
		if _, err := s.CreateShare(ctx, req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.CreateShare(ctx, ShareRequest{Name: "a", Volume: "nope"}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing volume: %v", err)
	}
	if _, err := s.CreateShare(ctx, ShareRequest{Name: "a", Volume: "v", Access: []Access{{User: "ghost"}}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user: %v", err)
	}
	sh, err := s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "v", Path: "team/docs/../docs",
		Access: []Access{{User: "alice", Writable: true}, {User: "bob"}}})
	if err != nil {
		t.Fatal(err)
	}
	if sh.Path != "/team/docs" || len(sh.Access) != 2 || sh.WebDAV != "https://nas.example.com/dav/docs/" || sh.SFTP != "sftp://nas.example.com:2222/docs" {
		t.Fatalf("share = %+v", sh)
	}
	vol, _ := s.Volume(ctx, "v")
	if e, err := vol.Stat(ctx, "/team/docs"); err != nil || !e.IsDir {
		t.Fatal("share folder not created")
	}
	if _, err := s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "v"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate share: %v", err)
	}
	g, err := s.Grants(ctx, "bob")
	if err != nil || len(g) != 1 || g[0].Writable || g[0].Root != "/team/docs" || g[0].Volume.Name() != "v" {
		t.Fatalf("bob's grants = %+v, %v", g, err)
	}
	if g, _ := s.Grants(ctx, "admin"); len(g) != 0 {
		t.Fatal("admin has access without a grant")
	}
	sh, err = s.UpdateShare(ctx, "docs", ShareRequest{Volume: "v", Path: "/other", Access: []Access{{User: "bob", Writable: true}}})
	if err != nil || sh.Path != "/other" || len(sh.Access) != 1 || !sh.Access[0].Writable {
		t.Fatalf("UpdateShare = %+v, %v", sh, err)
	}
	if _, err := s.UpdateShare(ctx, "ghost", ShareRequest{Volume: "v"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing: %v", err)
	}
	if _, err := s.UpdateShare(ctx, "docs", ShareRequest{Volume: "v", Access: []Access{{User: "ghost"}}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update with a missing user: %v", err)
	}
	if err := s.DeleteVolume(ctx, "v"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete a shared volume: %v", err)
	}
	if _, err := s.Share(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing share: %v", err)
	}
	// Deleting a user removes their access.
	s.DeleteUser(ctx, "bob")
	if sh, _ := s.Share(ctx, "docs"); len(sh.Access) != 0 {
		t.Fatalf("access survived the user: %+v", sh.Access)
	}
	if err := s.DeleteShare(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteShare(ctx, "docs"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
	if _, err := vol.Stat(ctx, "/other"); err != nil {
		t.Fatal("deleting a share deleted its folder")
	}
	// A share whose volume is gone is left out of grants.
	s.CreateVolume(ctx, "w", "single", 0)
	s.CreateShare(ctx, ShareRequest{Name: "ws", Volume: "w", Access: []Access{{User: "alice"}}})
	f, _ := s.FS()
	f.DeleteVolume(ctx, "w")
	if g, err := s.Grants(ctx, "alice"); err != nil || len(g) != 0 {
		t.Fatalf("grants with a missing volume = %+v, %v", g, err)
	}
	// Addresses without a public URL or SFTP port.
	y := newFixture(t, func(c *Config) { c.PublicURL, c.SFTPPort = "", 0 })
	sh = Share{Name: "z"}
	y.s.addresses(&sh)
	if sh.WebDAV != "/dav/z/" || sh.SFTP != "" {
		t.Fatalf("relative addresses = %+v", sh)
	}
}

func TestImportPool(t *testing.T) {
	ring := vfstest.Keys(t)
	c := &clock{t: time.Now().UTC()}
	a, err := Open(ctx, testConfig(t, ring, t.TempDir(), c))
	if err != nil {
		t.Fatal(err)
	}
	a.Setup(ctx, "admin", "correct horse")
	a.CreateUser(ctx, "alice", "password1", false)
	var dirs []string
	for _, n := range []string{"d1", "d2", "d3"} {
		dir := t.TempDir()
		dirs = append(dirs, dir)
		if _, err := a.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dir}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.CreatePool(ctx, "family", []string{"d1", "d2", "d3"}); err != nil {
		t.Fatal(err)
	}
	a.CreateVolume(ctx, "photos", "parity", 0)
	v, _ := a.Volume(ctx, "photos")
	photo := bytes.Repeat([]byte{1, 2, 3, 4, 5}, 1000)
	v.WriteFile(ctx, "2026/beach.jpg", nil, 0o644) // parent missing: fails
	v.MkdirAll(ctx, "2026", 0o755)
	v.WriteFile(ctx, "2026/beach.jpg", photo, 0o644)
	a.CreateShare(ctx, ShareRequest{Name: "photos", Volume: "photos", Path: "/", Access: []Access{{User: "alice", Writable: true}}})
	if err := a.Close(); err != nil { // takes a final snapshot
		t.Fatal(err)
	}

	register := func(s *Server) {
		t.Helper()
		for i, n := range []string{"d1", "d2", "d3"} {
			if _, err := s.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dirs[i]}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A new machine without the key cannot read the metadata.
	other, _ := keys.NewLocal("other", bytes.Repeat([]byte{1}, 32))
	otherRing, _ := keys.NewRing(other)
	stranger, err := Open(ctx, testConfig(t, otherRing, t.TempDir(), c))
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()
	register(stranger)
	found, err := stranger.ScanPools(ctx, []string{"d1", "d2", "d3"})
	if err != nil || len(found) != 1 || found[0].Name != "family" || found[0].LastSnapshot == nil || len(found[0].Accounts) != 3 {
		t.Fatalf("ScanPools = %+v, %v", found, err)
	}
	if _, err := stranger.ImportPool(ctx, found[0].ID, []string{"d1", "d2", "d3"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("import with the wrong key: %v", err)
	}
	if _, err := stranger.FS(); !errors.Is(err, ErrNoPool) {
		t.Fatal("a failed import left a pool behind")
	}

	// With the key, everything comes back.
	b, err := Open(ctx, testConfig(t, ring, t.TempDir(), c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.Setup(ctx, "newadmin", "correct horse")
	register(b)
	if _, err := b.ScanPools(ctx, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("scan nothing: %v", err)
	}
	rep, err := b.ImportPool(ctx, "", []string{"d1", "d2", "d3"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Name != "family" || rep.Volumes != 1 || rep.Shares != 1 || rep.Users != 2 || rep.Snapshot == nil {
		t.Fatalf("import report = %+v", rep)
	}
	v, err = b.Volume(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.ReadFile(ctx, "2026/beach.jpg"); err != nil || !bytes.Equal(got, photo) {
		t.Fatalf("imported file: %v", err)
	}
	if err := b.Authenticate(ctx, "alice", "password1"); err != nil {
		t.Fatal("imported share user cannot sign in:", err)
	}
	if g, _ := b.Grants(ctx, "alice"); len(g) != 1 || !g[0].Writable {
		t.Fatalf("imported grants = %+v", g)
	}
	if _, err := b.ImportPool(ctx, "", []string{"d1"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("import over an existing pool: %v", err)
	}
	if ps, _ := b.PoolStatus(ctx); ps.Name != "family" || len(ps.Accounts) != 3 {
		t.Fatalf("imported pool status = %+v", ps)
	}
}

func TestRecoveryKey(t *testing.T) {
	x := newFixture(t)
	tok := x.admin()
	if _, err := x.s.RecoveryKey(ctx, tok, "correct horse"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no key source: %v", err)
	}
	y := newFixture(t, func(c *Config) { c.RecoveryKey = func() ([]byte, error) { return []byte("KEY"), nil } })
	tok = y.admin()
	if _, err := y.s.RecoveryKey(ctx, tok, "wrong one!"); !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := y.s.RecoveryKey(ctx, "made-up", "correct horse"); !errors.Is(err, ErrDenied) {
		t.Fatalf("no session: %v", err)
	}
	if k, err := y.s.RecoveryKey(ctx, tok, "correct horse"); err != nil || string(k) != "KEY" {
		t.Fatalf("RecoveryKey = %q, %v", k, err)
	}
}

func TestMaintenanceSnapshotsAndPurges(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.SnapshotEvery = 50 * time.Millisecond })
	x.admin()
	x.pool(1)
	x.s.CreateVolume(ctx, "v", "single", 0)
	v, _ := x.s.Volume(ctx, "v")
	v.WriteFile(ctx, "f", bytes.Repeat([]byte("x"), 1000), 0o644)
	v.Remove(ctx, "f")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ps, _ := x.s.PoolStatus(ctx); ps.LastSnapshot != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ps, _ := x.s.PoolStatus(ctx); ps.LastSnapshot == nil {
		t.Fatal("no scheduled snapshot")
	}
	f, _ := x.s.FS()
	x.clock.advance(2 * time.Hour) // past the deletion grace
	for time.Now().Before(deadline) {
		if c, _ := f.BlockCounts(ctx); c.Released == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("released blocks were not purged")
}

func TestVolumeErrorsPassThrough(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(1)
	if _, err := x.s.CreateVolume(ctx, "bad/name", "single", 0); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("bad volume name: %v", err)
	}
	if err := x.s.SetVolumeQuota(ctx, "ghost", 1); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("quota on missing: %v", err)
	}
	if _, err := x.s.Volume(ctx, "ghost"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing volume: %v", err)
	}
}
