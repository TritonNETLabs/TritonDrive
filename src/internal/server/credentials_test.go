package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/folder"
)

// keyedProvider is a folder account that answers only to its folder's
// current key, as an S3 account answers only to an active access key: the
// tests' provider with credentials to change (ADR-0042).
const keyedProvider = "keyed-test"

var activeKeys = struct {
	sync.Mutex
	by map[string]string // folder path to its key
}{by: map[string]string{}}

func setKey(dir, key string) {
	activeKeys.Lock()
	defer activeKeys.Unlock()
	activeKeys.by[dir] = key
}

func init() {
	backend.Register(keyedProvider, func(_ context.Context, cfg backend.Config) (backend.Backend, error) {
		b, err := folder.New(cfg.Name, cfg.Domain, cfg.Settings["path"])
		if err != nil {
			return nil, err
		}
		return &keyed{Backend: b, dir: cfg.Settings["path"], key: cfg.Settings["key"]}, nil
	})
}

var keyedAccounts = Provider{
	ID: keyedProvider, Label: "Keyed folder",
	Fields: []Field{
		{Key: "path", Label: "Folder", Kind: "text", Required: true},
		{Key: "key", Label: "Key", Kind: "secret", Required: true, Credential: true},
	},
	Domain: func(s map[string]string) (string, error) {
		return "keyed/" + strings.Trim(filepath.ToSlash(s["path"]), "/"), nil
	},
}

type keyed struct {
	backend.Backend
	dir, key string
}

func (k *keyed) refused() error {
	activeKeys.Lock()
	defer activeKeys.Unlock()
	if activeKeys.by[k.dir] != k.key {
		return fmt.Errorf("%s: InvalidAccessKeyId: %w", k.Name(), backend.ErrCredentials)
	}
	return nil
}

func (k *keyed) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	if err := k.refused(); err != nil {
		return err
	}
	return k.Backend.Put(ctx, id, data)
}

func (k *keyed) Get(ctx context.Context, id backend.ObjectID, off, n int64) ([]byte, error) {
	if err := k.refused(); err != nil {
		return nil, err
	}
	return k.Backend.Get(ctx, id, off, n)
}

func (k *keyed) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	if err := k.refused(); err != nil {
		return backend.ObjectInfo{}, err
	}
	return k.Backend.Stat(ctx, id)
}

func (k *keyed) Delete(ctx context.Context, id backend.ObjectID) error {
	if err := k.refused(); err != nil {
		return err
	}
	return k.Backend.Delete(ctx, id)
}

func (k *keyed) List(ctx context.Context, prefix string, fn func(backend.ObjectInfo) error) error {
	if err := k.refused(); err != nil {
		return err
	}
	return k.Backend.List(ctx, prefix, fn)
}

// settingOf is one of an account's stored settings.
func settingOf(t *testing.T, s *Server, name, key string) string {
	t.Helper()
	r, err := s.accountRow(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.settingsOf(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	return m[key]
}

// TestChangeCredentials (ADR-0042): a pool member whose key was revoked
// takes a new one for the same storage. Settings naming other storage, a
// key the account refuses and an unknown setting are refused and change
// nothing; so is a key that sees none of the pool's data there. The new
// key is stored, the pool uses it at once -- every file reads, and new
// data goes to the account again.
func TestChangeCredentials(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.ExtraProviders = []Provider{keyedAccounts} })
	x.admin()
	s := x.s
	dir := t.TempDir()
	setKey(dir, "k1")
	if _, err := s.AddAccount(ctx, AccountRequest{Name: "keyed", Provider: keyedProvider, Quota: 1 << 30,
		Settings: map[string]string{"path": dir, "key": "k1"}}); err != nil {
		t.Fatal(err)
	}
	x.folder("disk1")
	x.folder("disk2")
	if err := s.CreatePool(ctx, "home", []string{"keyed", "disk1", "disk2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVolume(ctx, "v", "parity", 0); err != nil {
		t.Fatal(err)
	}
	v, err := s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for i := range 6 {
		data := make([]byte, 300)
		rand.Read(data)
		name := fmt.Sprintf("f%d.bin", i)
		if err := v.WriteFile(ctx, name, data, 0o644); err != nil {
			t.Fatal(err)
		}
		files[name] = data
	}
	held := len(shardFiles(t, dir))
	if held == 0 {
		t.Fatal("no shards on the keyed account")
	}

	// The key is revoked, and a new one made.
	setKey(dir, "k2")
	for what, change := range map[string]map[string]string{
		"other storage":   {"path": t.TempDir(), "key": "k2"},
		"a refused key":   {"key": "k3"},
		"unknown setting": {"colour": "red"},
	} {
		if _, err := s.ChangeCredentials(ctx, "keyed", change); err == nil {
			t.Errorf("%s: accepted", what)
		}
		if k := settingOf(t, s, "keyed", "key"); k != "k1" {
			t.Fatalf("%s: the key became %q", what, k)
		}
	}
	if _, err := s.ChangeCredentials(ctx, "keyed", map[string]string{"path": t.TempDir(), "key": "k2"}); !errors.Is(err, ErrInvalid) ||
		!strings.Contains(err.Error(), "other storage") {
		t.Fatalf("other storage: %v", err)
	}
	if _, err := s.ChangeCredentials(ctx, "ghost", map[string]string{"key": "k2"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such account: %v", err)
	}

	// Seen with the new key, the account holds none of the pool's data:
	// refused.
	aside := filepath.Join(t.TempDir(), "td")
	if err := os.Rename(filepath.Join(dir, "td"), aside); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeCredentials(ctx, "keyed", map[string]string{"key": "k2"}); !errors.Is(err, ErrInvalid) ||
		!strings.Contains(err.Error(), "none of the pool's data") {
		t.Fatalf("a key that sees none of the pool's data: %v", err)
	}
	if err := os.Rename(aside, filepath.Join(dir, "td")); err != nil {
		t.Fatal(err)
	}

	// The new key: stored, and used at once.
	a, err := s.ChangeCredentials(ctx, "keyed", map[string]string{"key": "k2"})
	if err != nil {
		t.Fatal(err)
	}
	if !a.Healthy || a.Problem != nil || a.Error != "" || settingOf(t, s, "keyed", "key") != "k2" || settingOf(t, s, "keyed", "path") != dir {
		t.Fatalf("after the new key: %+v", a)
	}
	if a.Details["key"] != "" {
		t.Fatalf("the key shown: %v", a.Details)
	}
	v, err = s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		got, err := v.ReadFile(ctx, name)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s after the new key: %v", name, err)
		}
	}
	after := make([]byte, 300)
	rand.Read(after)
	if err := v.WriteFile(ctx, "after.bin", after, 0o644); err != nil {
		t.Fatal(err)
	}
	if n := len(shardFiles(t, dir)); n <= held {
		t.Fatalf("the keyed account took no new shards: %d, %d before", n, held)
	}
}

// TestGoogleSignInAgain (ADR-0042): a Drive account whose grant Google
// revoked is signed in again. The sign-in suggests its Google address;
// signed in as another Google account, it is refused and nothing changes;
// signed in as itself, the new token is kept and the account reached with
// it. Only registered Drive accounts sign in again, and Drive accounts take
// new credentials no other way.
func TestGoogleSignInAgain(t *testing.T) {
	g := newFakeGoogle(t)
	x := newFixture(t, func(c *Config) { c.Google = g.endpoints() })
	s := x.s
	x.admin()
	if err := s.SetGoogle(ctx, "id", "secret"); err != nil {
		t.Fatal(err)
	}
	x.folder("disk")
	stateOf := func(u string, err error) (string, url.Values) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		parsed, _ := url.Parse(u)
		return parsed.Query().Get("state"), parsed.Query()
	}
	st, _ := stateOf(s.StartGoogle(ctx, "admin", "gdrive1", 1<<30))
	if _, again, err := s.FinishGoogle(ctx, "admin", st, "good-code"); err != nil || again {
		t.Fatalf("adding: again %v, %v", again, err)
	}

	if _, err := s.StartGoogleAgain(ctx, "admin", "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such account: %v", err)
	}
	if _, err := s.StartGoogleAgain(ctx, "admin", "disk"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a folder account: %v", err)
	}
	if _, err := s.ChangeCredentials(ctx, "gdrive1", map[string]string{"refresh_token": "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a Drive account's token changed directly: %v", err)
	}

	// Google revokes the grant: the account is refused.
	g.revoked = "rt"
	if a, err := s.RefreshAccount(ctx, "gdrive1"); err != nil || a.Error == "" {
		t.Fatalf("revoked: %+v, %v", a, err)
	}

	// Signed in as another Google account: refused, nothing changed.
	st, q := stateOf(s.StartGoogleAgain(ctx, "admin", "gdrive1"))
	if q.Get("login_hint") != "person@example.com" {
		t.Fatalf("the sign-in suggests %q", q.Get("login_hint"))
	}
	g.email = "Someone@Else.com"
	_, again, err := s.FinishGoogle(ctx, "admin", st, "again-code")
	if !errors.Is(err, ErrInvalid) || !again || !strings.Contains(err.Error(), "someone@else.com") || !strings.Contains(err.Error(), "person@example.com") {
		t.Fatalf("signed in as another account: again %v, %v", again, err)
	}
	if rt := settingOf(t, s, "gdrive1", "refresh_token"); rt != "rt" {
		t.Fatalf("after another account's sign-in the token is %q", rt)
	}

	// Signed in as itself: the new token kept, the account reached.
	g.email = "Person@Example.com"
	st, _ = stateOf(s.StartGoogleAgain(ctx, "admin", "gdrive1"))
	if _, _, err := s.FinishGoogle(ctx, "other", st, "again-code"); !errors.Is(err, ErrDenied) {
		t.Fatalf("another user's sign-in: %v", err)
	}
	st, _ = stateOf(s.StartGoogleAgain(ctx, "admin", "gdrive1"))
	a, again, err := s.FinishGoogle(ctx, "admin", st, "again-code")
	if err != nil || !again || a.Name != "gdrive1" || a.Error != "" {
		t.Fatalf("signed in again: %+v again %v, %v", a, again, err)
	}
	if rt := settingOf(t, s, "gdrive1", "refresh_token"); rt != "rt2" {
		t.Fatalf("signed in again, the token is %q", rt)
	}
	if a, err := s.RefreshAccount(ctx, "gdrive1"); err != nil || a.Error != "" {
		t.Fatalf("refreshed with the new token: %+v, %v", a, err)
	}
}
