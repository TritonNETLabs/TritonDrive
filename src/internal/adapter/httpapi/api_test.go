package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys/tangtest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

func init() {
	// Argon2id at a cost tests can afford.
	keys.PassphraseKDF = keys.KDF{Time: 1, Memory: 1024, Threads: 1}
}

type env struct {
	t   *testing.T
	srv *httptest.Server
	s   *server.Server
	c   *http.Client
}

func newEnv(t *testing.T, tweak ...func(*server.Config)) *env {
	t.Helper()
	cfg := server.Config{
		DataDir: t.TempDir(), Keys: vfstest.Keys(t), Crypto: crypto.Options{FrameSize: 64, BlockFrames: 4},
		PasswordCost: bcrypt.MinCost, SnapshotEvery: time.Hour, PublicURL: "https://nas.example.com",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, fn := range tweak {
		fn(&cfg)
	}
	if cfg.Keeper == nil {
		k, err := keys.OpenKeeper(keys.KeeperOptions{Dir: cfg.DataDir, Logger: cfg.Logger})
		if err != nil {
			t.Fatal(err)
		}
		cfg.Keeper = k
	}
	s, err := server.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	api := &API{S: s, Version: "test", SFTPPort: 2222, NFSPort: cfg.NFSPort, SMB: cfg.SMB, S3: cfg.S3URL, Log: cfg.Logger,
		Unrecorded: func(p string) { t.Errorf("%s worked but wrote nothing to the audit log", p) }}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &env{t: t, srv: srv, s: s, c: c}
}

// call sends a request with the CSRF header and a JSON body, and decodes a
// JSON reply into out when given.
func (e *env) call(method, path string, body any, wantStatus int, out any) *http.Response {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	req.Header.Set("X-TritonDrive", "1")
	resp, err := e.c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		e.t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, wantStatus, raw)
	}
	if out != nil {
		if b, ok := out.(*[]byte); ok {
			*b = raw
		} else if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatalf("%s %s: decode %s: %v", method, path, raw, err)
		}
	}
	return resp
}

func (e *env) signIn() {
	e.t.Helper()
	e.call("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusCreated, nil)
}

func (e *env) folder(name string) {
	e.t.Helper()
	e.call("POST", "/api/accounts", map[string]any{"name": name, "provider": "folder", "settings": map[string]string{"path": e.t.TempDir()}},
		http.StatusCreated, nil)
}

func TestSessionFlow(t *testing.T) {
	e := newEnv(t)
	var st stateReply
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if !st.SetupNeeded || st.User != nil || st.Pool || st.Version != "test" || st.SFTPPort != 2222 || !st.SignIn.Password || st.SignIn.SSO != "" {
		t.Fatalf("state = %+v", st)
	}
	e.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	e.call("POST", "/api/setup", `{"username":"admin","password":"short"}`, http.StatusBadRequest, nil)
	e.call("POST", "/api/setup", `{"username":"admin"`, http.StatusBadRequest, nil)
	e.call("POST", "/api/setup", `{"username":"admin","password":"correct horse","extra":1}`, http.StatusBadRequest, nil)
	e.signIn()
	var me server.User
	e.call("GET", "/api/me", nil, http.StatusOK, &me)
	if me.Name != "admin" || !me.Admin {
		t.Fatalf("me = %+v", me)
	}
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if st.SetupNeeded || st.User == nil {
		t.Fatalf("state after setup = %+v", st)
	}
	e.call("POST", "/api/setup", map[string]string{"username": "x", "password": "correct horse"}, http.StatusConflict, nil)
	e.call("POST", "/api/logout", nil, http.StatusNoContent, nil)
	e.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	e.call("POST", "/api/logout", nil, http.StatusNoContent, nil) // already signed out
	e.call("POST", "/api/login", map[string]string{"username": "admin", "password": "wrong password"}, http.StatusUnauthorized, nil)
	e.call("POST", "/api/login", "{", http.StatusBadRequest, nil)
	e.call("POST", "/api/login", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusOK, &me)

	// A stale cookie is refused.
	u, _ := url.Parse(e.srv.URL)
	e.c.Jar.SetCookies(u, []*http.Cookie{{Name: CookieName, Value: "stale"}})
	e.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if st.User != nil {
		t.Fatal("stale cookie reported as signed in")
	}
}

func TestCSRFAndRouting(t *testing.T) {
	e := newEnv(t)
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/setup", strings.NewReader(`{}`))
	resp, err := e.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without the CSRF header: %d", resp.StatusCode)
	}
	var p problem
	e.call("GET", "/api/nope", nil, http.StatusNotFound, &p)
	if p.Code != "not_found" {
		t.Fatalf("problem = %+v", p)
	}
	e.call("GET", "/api/accounts", nil, http.StatusUnauthorized, nil)
}

func TestNASWorkflow(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	var provs []server.Provider
	e.call("GET", "/api/providers", nil, http.StatusOK, &provs)
	if len(provs) != 4 {
		t.Fatalf("providers = %+v", provs)
	}
	// Before a pool: volumes are empty, creating one says why not.
	var vols []volumeJSON
	e.call("GET", "/api/volumes", nil, http.StatusOK, &vols)
	var p problem
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusConflict, &p)
	if p.Code != "no_pool" {
		t.Fatalf("problem = %+v", p)
	}
	var pool server.PoolStatus
	e.call("GET", "/api/pool", nil, http.StatusOK, &pool)
	if pool.Exists {
		t.Fatal("pool exists")
	}

	// Accounts.
	var probe server.Probe
	e.call("POST", "/api/accounts/test", map[string]any{"provider": "folder", "settings": map[string]string{"path": t.TempDir()}}, http.StatusOK, &probe)
	if probe.Total <= 0 {
		t.Fatalf("probe = %+v", probe)
	}
	for _, n := range []string{"disk1", "disk2", "disk3"} {
		e.folder(n)
	}
	e.call("POST", "/api/accounts", map[string]any{"name": "bad", "provider": "folder", "settings": map[string]string{}}, http.StatusBadRequest, nil)
	var accts []server.Account
	e.call("GET", "/api/accounts", nil, http.StatusOK, &accts)
	if len(accts) != 3 || accts[0].Total <= 0 || accts[0].Free < 0 {
		t.Fatalf("accounts = %+v", accts)
	}
	var acct server.Account
	e.call("POST", "/api/accounts/disk1/refresh", nil, http.StatusOK, &acct)
	e.call("PATCH", "/api/accounts/disk1", map[string]int64{"quota": 1 << 30}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/accounts/disk1", map[string]any{"daily_upload": 5 << 30, "auto_rebalance": true}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/accounts/disk1", map[string]any{"daily_download": -1}, http.StatusBadRequest, nil)
	e.call("POST", "/api/accounts/disk1/refresh", nil, http.StatusOK, &acct)
	if acct.Quota != 1<<30 || acct.DailyUpload != 5<<30 || !acct.AutoRebalance || acct.Today.Day == "" {
		t.Fatalf("account after limits = %+v", acct)
	}
	var days []map[string]any
	e.call("GET", "/api/accounts/disk1/traffic?days=7", nil, http.StatusOK, &days)
	if len(days) != 7 {
		t.Fatalf("traffic = %+v", days)
	}
	e.call("GET", "/api/accounts/disk1/traffic?days=x", nil, http.StatusBadRequest, nil)
	e.call("GET", "/api/accounts/ghost/traffic", nil, http.StatusNotFound, nil)
	e.call("POST", "/api/pool/rebalance", nil, http.StatusConflict, nil) // no pool yet
	e.call("POST", "/api/accounts/ghost/refresh", nil, http.StatusNotFound, nil)

	// Pool.
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2"}}, http.StatusOK, &pool)
	if !pool.Exists || pool.Name != "home" || len(pool.Accounts) != 2 {
		t.Fatalf("pool = %+v", pool)
	}
	e.call("POST", "/api/pool", map[string]any{"name": "x", "accounts": []string{"disk3"}}, http.StatusConflict, nil)
	e.call("POST", "/api/pool/accounts", map[string]string{"account": "disk3"}, http.StatusNoContent, nil)
	var profiles []server.Profile
	e.call("GET", "/api/profiles", nil, http.StatusOK, &profiles)
	if !profiles[3].Available || profiles[4].Available {
		t.Fatalf("profiles = %+v", profiles)
	}
	var found []server.FoundPool
	e.call("POST", "/api/pool/scan", map[string]any{"accounts": []string{"disk1"}}, http.StatusOK, &found)
	if len(found) != 1 || found[0].Name != "home" {
		t.Fatalf("scan = %+v", found)
	}
	e.call("POST", "/api/pool/import", map[string]any{"accounts": []string{"disk1"}}, http.StatusConflict, nil)
	e.call("POST", "/api/pool/snapshot", nil, http.StatusNoContent, nil)
	e.call("POST", "/api/pool/scrub", map[string]bool{"deep": false}, http.StatusNoContent, nil)
	e.call("POST", "/api/pool/rebalance", nil, http.StatusNoContent, nil)
	e.call("DELETE", "/api/pool/rebalance", nil, http.StatusNoContent, nil)
	e.call("GET", "/api/pool", nil, http.StatusOK, &pool)
	if pool.Space == nil {
		t.Fatalf("pool without its space: %+v", pool)
	}

	// Volumes.
	var vol volumeJSON
	e.call("POST", "/api/volumes", map[string]any{"name": "media", "profile": "parity", "quota": 0}, http.StatusCreated, &vol)
	if vol.Name != "media" || vol.Profile != "parity" {
		t.Fatalf("volume = %+v", vol)
	}
	e.call("POST", "/api/volumes", map[string]any{"name": "media", "profile": "parity"}, http.StatusConflict, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "small", "profile": "single", "quota": 100}, http.StatusCreated, nil)
	e.call("PATCH", "/api/volumes/small", map[string]int64{"quota": 50}, http.StatusNoContent, nil)
	e.call("GET", "/api/volumes", nil, http.StatusOK, &vols)
	if len(vols) != 2 || vols[1].Quota != 50 {
		t.Fatalf("volumes = %+v", vols)
	}

	// Files.
	content := bytes.Repeat([]byte("0123456789"), 300)
	var ent entryJSON
	e.call("POST", "/api/files/media/mkdir", map[string]string{"path": "/films/2026"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/media/content?path=/films/2026/a.mkv", content, http.StatusCreated, &ent)
	if ent.Name != "a.mkv" || ent.Size != int64(len(content)) || ent.Dir {
		t.Fatalf("uploaded = %+v", ent)
	}
	e.call("PUT", "/api/files/small/content?path=/big", content, http.StatusInsufficientStorage, &p)
	if p.Code != "no_space" {
		t.Fatalf("over quota = %+v", p)
	}
	e.call("PUT", "/api/files/media/content?path=/missing/dir/x", "x", http.StatusNotFound, nil)
	e.call("PUT", "/api/files/ghost/content?path=/x", "x", http.StatusNotFound, nil)
	var list []entryJSON
	e.call("GET", "/api/files/media?path=/films/2026", nil, http.StatusOK, &list)
	if len(list) != 1 || list[0].Name != "a.mkv" {
		t.Fatalf("list = %+v", list)
	}
	e.call("GET", "/api/files/media?path=/films/2026/a.mkv", nil, http.StatusBadRequest, nil) // a file, not a folder
	var got []byte
	resp := e.call("GET", "/api/files/media/content?path=/films/2026/a.mkv", nil, http.StatusOK, &got)
	if !bytes.Equal(got, content) || !strings.Contains(resp.Header.Get("Content-Disposition"), "a.mkv") {
		t.Fatalf("download: %d bytes, %q", len(got), resp.Header.Get("Content-Disposition"))
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/files/media/content?path=/films/2026/a.mkv", nil)
	req.Header.Set("Range", "bytes=5-14")
	rr, _ := e.c.Do(req)
	part, _ := io.ReadAll(rr.Body)
	rr.Body.Close()
	if rr.StatusCode != http.StatusPartialContent || string(part) != "5678901234" {
		t.Fatalf("range download: %d %q", rr.StatusCode, part)
	}
	e.call("GET", "/api/files/media/content?path=/nope", nil, http.StatusNotFound, nil)
	e.call("POST", "/api/files/media/move", map[string]string{"from": "/films/2026/a.mkv", "to": "/films/a.mkv"}, http.StatusNoContent, nil)
	e.call("POST", "/api/files/media/mkdir", map[string]string{"path": "/films/2026/b"}, http.StatusNoContent, nil)
	e.call("POST", "/api/files/media/move", map[string]string{"from": "/films/2026", "to": "/films/a.mkv"}, http.StatusConflict, nil)
	e.call("DELETE", "/api/files/media?path=/", nil, http.StatusBadRequest, nil)
	e.call("DELETE", "/api/files/media?path=/films/nope", nil, http.StatusNotFound, nil)
	e.call("DELETE", "/api/files/media?path=/films/2026", nil, http.StatusNoContent, nil)
	e.call("GET", "/api/files/media?path=/films", nil, http.StatusOK, &list)
	if len(list) != 1 || list[0].Name != "a.mkv" {
		t.Fatalf("after move and delete = %+v", list)
	}

	// Users and shares.
	var u server.User
	e.call("POST", "/api/users", map[string]any{"name": "alice", "password": "password1"}, http.StatusCreated, &u)
	e.call("POST", "/api/users", map[string]any{"name": "alice", "password": "password1"}, http.StatusConflict, nil)
	e.call("PATCH", "/api/users/alice", map[string]any{"password": "password2"}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/users/ghost", map[string]any{}, http.StatusNotFound, nil)
	var users []server.User
	e.call("GET", "/api/users", nil, http.StatusOK, &users)
	if len(users) != 2 {
		t.Fatalf("users = %+v", users)
	}
	var sh server.Share
	e.call("POST", "/api/shares", map[string]any{"name": "films", "volume": "media", "path": "/films",
		"access": []map[string]any{{"user": "alice", "writable": true}}}, http.StatusCreated, &sh)
	if sh.WebDAV != "https://nas.example.com/dav/films/" || len(sh.Access) != 1 {
		t.Fatalf("share = %+v", sh)
	}
	e.call("PUT", "/api/shares/films", map[string]any{"volume": "media", "path": "/films", "access": []any{}}, http.StatusOK, &sh)
	var shares []server.Share
	e.call("GET", "/api/shares", nil, http.StatusOK, &shares)
	if len(shares) != 1 || len(shares[0].Access) != 0 {
		t.Fatalf("shares = %+v", shares)
	}
	e.call("DELETE", "/api/volumes/media", nil, http.StatusConflict, nil)
	e.call("DELETE", "/api/shares/films", nil, http.StatusNoContent, nil)
	e.call("DELETE", "/api/shares/films", nil, http.StatusNotFound, nil)
	e.call("DELETE", "/api/users/alice", nil, http.StatusNoContent, nil)
	e.call("DELETE", "/api/users/admin", nil, http.StatusConflict, nil)
	e.call("DELETE", "/api/volumes/small", nil, http.StatusNoContent, nil)

	// Draining and removing an account.
	e.call("POST", "/api/pool/accounts/disk3/drain", map[string]bool{"draining": true}, http.StatusConflict, nil) // parity needs 3
	e.call("DELETE", "/api/pool/accounts/disk3", nil, http.StatusConflict, nil)
	e.call("DELETE", "/api/accounts/disk3", nil, http.StatusConflict, nil)

	// Key slots (ADR-0044): changes need the password again.
	var ks server.KeyStatus
	e.call("GET", "/api/keys", nil, http.StatusOK, &ks)
	if len(ks.Slots) != 1 || ks.Slots[0].Kind != keys.SlotNode || ks.Current == "" || !ks.Saved {
		t.Fatalf("keys = %+v", ks)
	}
	var rk server.NewRecoveryKey
	e.call("POST", "/api/keys/recovery", map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	e.call("POST", "/api/keys/recovery", map[string]string{"password": "correct horse", "label": "in the safe"}, http.StatusCreated, &rk)
	if !strings.HasPrefix(rk.Key, "TDRK1-") || rk.Slot.Label != "in the safe" || !rk.Saved {
		t.Fatalf("recovery key = %+v", rk)
	}
	var ps keys.SlotInfo
	e.call("POST", "/api/keys/passphrase", map[string]string{"password": "correct horse", "passphrase": "short"}, http.StatusBadRequest, nil)
	e.call("POST", "/api/keys/passphrase", map[string]string{"password": "correct horse", "passphrase": "a long enough passphrase"}, http.StatusCreated, &ps)
	e.call("DELETE", "/api/keys/slots/"+ks.Slots[0].ID, map[string]string{"password": "correct horse"}, http.StatusConflict, nil)
	e.call("DELETE", "/api/keys/slots/00000000", map[string]string{"password": "correct horse"}, http.StatusNotFound, nil)
	e.call("DELETE", "/api/keys/slots/"+rk.Slot.ID, map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	e.call("DELETE", "/api/keys/slots/"+rk.Slot.ID, map[string]string{"password": "correct horse"}, http.StatusNoContent, nil)
	e.call("GET", "/api/keys", nil, http.StatusOK, &ks)
	if len(ks.Slots) != 2 || ks.Slots[1].ID != ps.ID {
		t.Fatalf("keys after a removal = %+v", ks)
	}
	// Rotating the master key runs in the background; Settings follows it.
	old := ks.Current
	e.call("POST", "/api/keys/rotate", map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	var rot server.KeyRotation
	e.call("POST", "/api/keys/rotate", map[string]string{"password": "correct horse"}, http.StatusAccepted, &rot)
	if !rot.Running {
		t.Fatalf("rotation = %+v", rot)
	}
	for deadline := time.Now().Add(30 * time.Second); ; {
		e.call("GET", "/api/keys", nil, http.StatusOK, &ks)
		if ks.Rotation != nil && !ks.Rotation.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the rotation did not finish: %+v", ks.Rotation)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ks.Rotation.Stage != server.RotateDone || ks.Rotation.Error != "" || ks.Current == old || len(ks.Older) != 0 {
		t.Fatalf("keys after rotating = %+v, %+v", ks, ks.Rotation)
	}
	e.call("GET", "/api/pool", nil, http.StatusOK, &pool)
	if pool.LastSnapshot == nil || len(pool.Accounts) != 3 {
		t.Fatalf("pool = %+v", pool)
	}
}

// TestPrivateVolumeRoutes: a private volume is created open; locked, its
// files are refused as volume_locked until the password opens it again.
func TestPrivateVolumeRoutes(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	var v volumeJSON
	e.call("POST", "/api/volumes", map[string]any{"name": "plain", "profile": "single"}, http.StatusCreated, &v)
	if v.Private || v.Locked {
		t.Fatalf("plain volume = %+v", v)
	}
	e.call("POST", "/api/volumes", map[string]any{"name": "secret", "profile": "single", "private": true}, http.StatusCreated, &v)
	if !v.Private || v.Locked {
		t.Fatalf("private volume = %+v", v)
	}
	e.call("PUT", "/api/files/secret/content?path=/a.txt", "hello", http.StatusCreated, nil)
	e.call("POST", "/api/volumes/plain/lock", nil, http.StatusBadRequest, nil) // not private
	e.call("POST", "/api/volumes/ghost/lock", nil, http.StatusNotFound, nil)
	e.call("POST", "/api/volumes/secret/lock", nil, http.StatusOK, &v)
	if !v.Private || !v.Locked {
		t.Fatalf("after locking = %+v", v)
	}
	var vols []volumeJSON
	e.call("GET", "/api/volumes", nil, http.StatusOK, &vols)
	if len(vols) != 2 || vols[1].Name != "secret" || !vols[1].Locked {
		t.Fatalf("volumes = %+v", vols)
	}
	var p problem
	e.call("GET", "/api/files/secret?path=/", nil, http.StatusForbidden, &p)
	if p.Code != "volume_locked" {
		t.Fatalf("listing a locked volume = %+v", p)
	}
	e.call("GET", "/api/files/secret/content?path=/a.txt", nil, http.StatusForbidden, nil)
	e.call("POST", "/api/volumes/secret/open", map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	e.call("POST", "/api/volumes/secret/open", map[string]string{"password": "correct horse"}, http.StatusOK, &v)
	if v.Locked {
		t.Fatalf("after opening = %+v", v)
	}
	var got []byte
	e.call("GET", "/api/files/secret/content?path=/a.txt", nil, http.StatusOK, &got)
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}
}

// TestChangeVolumeRoutes: a volume's protection and name change after it
// is made, and it can be made private (ADR-0052).
func TestChangeVolumeRoutes(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.folder("disk2")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "x", "profile": "single"}, http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/a.txt", "hello", http.StatusCreated, nil)

	volume := func(name string) volumeJSON {
		t.Helper()
		var vols []volumeJSON
		e.call("GET", "/api/volumes", nil, http.StatusOK, &vols)
		for _, v := range vols {
			if v.Name == name {
				return v
			}
		}
		t.Fatalf("no volume %s in %+v", name, vols)
		return volumeJSON{}
	}
	e.call("PATCH", "/api/volumes/v", map[string]any{"profile": "nope"}, http.StatusBadRequest, nil)
	e.call("PATCH", "/api/volumes/v", map[string]any{"profile": "mirror3"}, http.StatusBadRequest, nil) // needs three accounts
	e.call("PATCH", "/api/volumes/v", map[string]any{"profile": "mirror"}, http.StatusNoContent, nil)
	v := volume("v")
	if v.Profile != "mirror" || v.Moving != nil && (v.Moving.From != "single" || v.Moving.To != "mirror") {
		t.Fatalf("after the change = %+v, moving %+v", v, v.Moving)
	}
	deadline := time.Now().Add(20 * time.Second)
	for volume("v").Moving != nil {
		if time.Now().After(deadline) {
			t.Fatalf("still moving: %+v", volume("v").Moving)
		}
		time.Sleep(20 * time.Millisecond)
	}

	e.call("PATCH", "/api/volumes/v", map[string]any{"name": "a/b"}, http.StatusBadRequest, nil)
	e.call("PATCH", "/api/volumes/v", map[string]any{"name": "x"}, http.StatusConflict, nil)
	e.call("PATCH", "/api/volumes/ghost", map[string]any{"name": "y"}, http.StatusNotFound, nil)
	e.call("PATCH", "/api/volumes/v", map[string]any{"quota": 1 << 30, "name": "w"}, http.StatusNoContent, nil)
	if v := volume("w"); v.Quota != 1<<30 || v.Profile != "mirror" {
		t.Fatalf("after the rename = %+v", v)
	}
	var got []byte
	e.call("GET", "/api/files/w/content?path=/a.txt", nil, http.StatusOK, &got)
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}

	e.call("POST", "/api/volumes/ghost/private", nil, http.StatusNotFound, nil)
	e.call("POST", "/api/volumes/w/private", nil, http.StatusOK, &v)
	if !v.Private || v.Locked || v.Name != "w" {
		t.Fatalf("made private = %+v", v)
	}
	e.call("POST", "/api/volumes/w/private", nil, http.StatusConflict, nil)
	e.call("GET", "/api/files/w/content?path=/a.txt", nil, http.StatusOK, &got)
	if string(got) != "hello" {
		t.Fatalf("content after = %q", got)
	}
}

// TestTangRoutes: an administrator checks a Tang server's thumbprint, adds
// it with their password and opts a private volume in (ADR-0048).
func TestTangRoutes(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "secret", "profile": "single", "private": true}, http.StatusCreated, nil)
	srv := tangtest.New(t)
	thp := srv.Signing().Thumbprint()

	var ts []server.TangServer
	e.call("GET", "/api/tang", nil, http.StatusOK, &ts)
	if ts == nil || len(ts) != 0 {
		t.Fatalf("no Tang servers = %#v", ts)
	}
	var c server.TangCheck
	e.call("POST", "/api/tang/check", map[string]string{"url": "ftp://tang"}, http.StatusBadRequest, nil)
	e.call("POST", "/api/tang/check", map[string]string{"url": srv.URL}, http.StatusOK, &c)
	if len(c.Thumbprints) != 1 || c.Thumbprints[0] != thp {
		t.Fatalf("check = %+v", c)
	}
	e.call("POST", "/api/tang", map[string]string{"url": srv.URL, "thumbprint": thp, "password": "nope"}, http.StatusForbidden, nil)
	e.call("POST", "/api/tang", map[string]string{"url": srv.URL, "thumbprint": "not-it", "password": "correct horse"}, http.StatusBadRequest, nil)
	var added server.TangServer
	e.call("POST", "/api/tang", map[string]string{"url": srv.URL, "thumbprint": thp, "password": "correct horse"}, http.StatusCreated, &added)
	if added.URL != srv.URL || added.Answered == nil {
		t.Fatalf("added = %+v", added)
	}
	e.call("POST", "/api/tang", map[string]string{"url": srv.URL, "thumbprint": thp, "password": "correct horse"}, http.StatusConflict, nil)

	e.call("PUT", "/api/volumes/secret/tang", map[string]any{"servers": []string{added.ID}, "password": "nope"}, http.StatusForbidden, nil)
	e.call("PUT", "/api/volumes/ghost/tang", map[string]any{"servers": []string{added.ID}, "password": "correct horse"}, http.StatusNotFound, nil)
	e.call("PUT", "/api/volumes/secret/tang", map[string]any{"servers": []string{added.ID}, "password": "correct horse"}, http.StatusNoContent, nil)
	e.call("GET", "/api/tang", nil, http.StatusOK, &ts)
	if len(ts) != 1 || len(ts[0].Volumes) != 1 || ts[0].Volumes[0] != (server.TangVolume{Volume: "secret", Bound: true}) {
		t.Fatalf("Tang servers = %+v", ts)
	}
	e.call("POST", "/api/tang/"+added.ID+"/trust", map[string]string{"thumbprint": thp, "password": "correct horse"}, http.StatusOK, nil)
	e.call("DELETE", "/api/tang/"+added.ID, map[string]string{"password": "correct horse"}, http.StatusConflict, nil)
	e.call("PUT", "/api/volumes/secret/tang", map[string]any{"servers": []string{}, "password": "correct horse"}, http.StatusNoContent, nil)
	e.call("DELETE", "/api/tang/"+added.ID, map[string]string{"password": "nope"}, http.StatusForbidden, nil)
	e.call("DELETE", "/api/tang/"+added.ID, map[string]string{"password": "correct horse"}, http.StatusNoContent, nil)
	e.call("DELETE", "/api/tang/"+added.ID, map[string]string{"password": "correct horse"}, http.StatusNotFound, nil)
}

// TestServiceAccountRoutes: an administrator makes a service account and
// replaces its token; the account's client lists and opens its shares'
// volumes with the token as a bearer token, no session and no CSRF header
// (ADR-0046).
func TestServiceAccountRoutes(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "secret", "profile": "single", "private": true}, http.StatusCreated, nil)
	var sa server.NewServiceAccount
	e.call("POST", "/api/service-accounts", map[string]string{"name": "k8s"}, http.StatusCreated, &sa)
	if !sa.User.Service || !strings.HasPrefix(sa.Token, "TDSA1-") {
		t.Fatalf("service account = %+v", sa.User)
	}
	e.call("POST", "/api/service-accounts", map[string]string{"name": "k8s"}, http.StatusConflict, nil)
	e.call("PATCH", "/api/users/k8s", map[string]string{"password": "a password"}, http.StatusBadRequest, nil)
	var sh server.Share
	e.call("POST", "/api/shares", map[string]any{"name": "data", "volume": "secret", "path": "/data",
		"nfs_clients": []map[string]any{{"network": "10.0.0.0/8", "user": "k8s"}}, "nfs_wait": true}, http.StatusCreated, &sh)
	if !sh.NFSWait {
		t.Fatalf("share = %+v", sh)
	}

	service := func(method, path, token, body string, want int) []server.ServiceShare {
		t.Helper()
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req) // no cookie
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, want, raw)
		}
		var out []server.ServiceShare
		if want == http.StatusOK {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	service("GET", "/api/service/shares", "", "", http.StatusUnauthorized)
	service("GET", "/api/service/shares", "TDSA1-nonsense", "", http.StatusUnauthorized)
	got := service("GET", "/api/service/shares", sa.Token, "", http.StatusOK)
	if len(got) != 1 || got[0] != (server.ServiceShare{Share: "data", Volume: "secret", Private: true}) {
		t.Fatalf("shares = %+v", got)
	}
	e.call("POST", "/api/volumes/secret/lock", nil, http.StatusOK, nil)
	if got := service("GET", "/api/service/shares?share=data", sa.Token, "", http.StatusOK); len(got) != 1 || !got[0].Locked {
		t.Fatalf("shares, locked = %+v", got)
	}
	service("POST", "/api/service/open", sa.Token, `{"share": "other"}`, http.StatusNotFound)
	if got := service("POST", "/api/service/open", sa.Token, `{"share": "data"}`, http.StatusOK); len(got) != 1 || got[0].Locked {
		t.Fatalf("shares, opened = %+v", got)
	}

	// A new token: the old one is refused.
	var nt map[string]string
	e.call("POST", "/api/service-accounts/k8s/token", nil, http.StatusOK, &nt)
	if !strings.HasPrefix(nt["token"], "TDSA1-") || nt["token"] == sa.Token {
		t.Fatalf("new token = %v", nt)
	}
	service("POST", "/api/service/open", sa.Token, "", http.StatusUnauthorized)
	service("POST", "/api/service/open", nt["token"], "", http.StatusOK)
	e.call("POST", "/api/service-accounts/admin/token", nil, http.StatusBadRequest, nil)
}

func TestGoogleSignInRedirects(t *testing.T) {
	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			r.ParseForm()
			if r.Form.Get("code") == "good" || r.Form.Get("refresh_token") == "rt" {
				fmt.Fprint(w, `{"access_token":"at","token_type":"Bearer","expires_in":3600,"refresh_token":"rt"}`)
				return
			}
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
		case r.URL.Path == "/drive/v3/about" && strings.Contains(r.URL.RawQuery, "user"):
			fmt.Fprint(w, `{"user":{"emailAddress":"me@example.com"}}`)
		case r.URL.Path == "/drive/v3/about":
			fmt.Fprint(w, `{"storageQuota":{"usage":"5"}}`)
		default:
			fmt.Fprint(w, `{"files":[]}`)
		}
	}))
	defer g.Close()
	e := newEnv(t, func(c *server.Config) {
		c.Google = server.GoogleEndpoints{AuthURL: "https://accounts.example/o", TokenURL: g.URL + "/token", APIBase: g.URL}
	})
	e.signIn()
	var gs server.GoogleSettings
	e.call("GET", "/api/settings/google", nil, http.StatusOK, &gs)
	if gs.Configured {
		t.Fatal("configured from the start")
	}
	e.call("POST", "/api/accounts/google", map[string]any{"name": "g"}, http.StatusBadRequest, nil)
	e.call("PUT", "/api/settings/google", map[string]string{"client_id": "id", "client_secret": "s"}, http.StatusNoContent, nil)
	start := func() string {
		var out map[string]string
		e.call("POST", "/api/accounts/google", map[string]any{"name": "g"}, http.StatusOK, &out)
		u, _ := url.Parse(out["url"])
		return u.Query().Get("state")
	}
	for query, want := range map[string]string{
		"error=access_denied":             "/#/accounts?error=",
		"state=bogus&code=good":           "/#/accounts?error=",
		"state=" + start() + "&code=good": "/#/accounts?added=g",
	} {
		resp := e.call("GET", "/api/oauth/google/callback?"+query, nil, http.StatusSeeOther, nil)
		if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, want) {
			t.Errorf("%s: redirected to %s", query, loc)
		}
	}
	var accts []server.Account
	e.call("GET", "/api/accounts", nil, http.StatusOK, &accts)
	if len(accts) != 1 || accts[0].Domain != "google/me@example.com" {
		t.Fatalf("accounts = %+v", accts)
	}

	// Signing it in again (ADR-0042): the sign-in suggests its address, and
	// Google's answer comes back as signed in, not added.
	var again map[string]string
	e.call("POST", "/api/accounts/g/google", nil, http.StatusOK, &again)
	u, _ := url.Parse(again["url"])
	if u.Query().Get("login_hint") != "me@example.com" {
		t.Fatalf("signing in again: %s", again["url"])
	}
	resp := e.call("GET", "/api/oauth/google/callback?state="+u.Query().Get("state")+"&code=good", nil, http.StatusSeeOther, nil)
	if loc := resp.Header.Get("Location"); loc != "/#/accounts?signed_in=g" {
		t.Fatalf("signed in again: redirected to %s", loc)
	}
	e.call("POST", "/api/accounts/nobody/google", nil, http.StatusNotFound, nil)
	e.call("PUT", "/api/accounts/g/credentials", map[string]any{"settings": map[string]string{"refresh_token": "x"}}, http.StatusBadRequest, nil)
}

// TestMicrosoftSignInRedirects (ADR-0053): the Microsoft app is set with
// when its secret expires; a OneDrive account is added and signed in
// again through Microsoft's sign-in, which comes back to its own address.
func TestMicrosoftSignInRedirects(t *testing.T) {
	m := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			r.ParseForm()
			if r.Form.Get("code") == "good" || r.Form.Get("refresh_token") != "" {
				fmt.Fprint(w, `{"access_token":"at","token_type":"Bearer","expires_in":3600,"refresh_token":"rt"}`)
				return
			}
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
		case r.URL.Path == "/v1.0/me":
			fmt.Fprint(w, `{"userPrincipalName":"me@outlook.example"}`)
		case r.URL.Path == "/v1.0/me/drive":
			fmt.Fprint(w, `{"quota":{"total":1099511627776,"used":5,"remaining":1099511627771,"deleted":0}}`)
		case r.URL.Path == "/v1.0/me/drive/special/approot":
			fmt.Fprint(w, `{"id":"approot"}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"code":"itemNotFound"}}`)
		}
	}))
	defer m.Close()
	e := newEnv(t, func(c *server.Config) {
		c.Microsoft = server.CloudEndpoints{AuthURL: "https://login.example/authorize", TokenURL: m.URL + "/token", APIBase: m.URL}
	})
	e.signIn()
	var ms server.MicrosoftSettings
	e.call("GET", "/api/settings/microsoft", nil, http.StatusOK, &ms)
	if ms.Configured || ms.RedirectURL == "" || !strings.HasSuffix(ms.RedirectURL, "/api/oauth/microsoft/callback") {
		t.Fatalf("before it's set: %+v", ms)
	}
	e.call("POST", "/api/accounts/microsoft", map[string]any{"name": "od"}, http.StatusBadRequest, nil)
	e.call("PUT", "/api/settings/microsoft", map[string]string{"client_id": "id", "client_secret": "s"}, http.StatusBadRequest, nil)
	expires := time.Now().Add(400 * 24 * time.Hour).UTC().Truncate(time.Second)
	e.call("PUT", "/api/settings/microsoft", map[string]any{"client_id": "id", "client_secret": "s", "expires": expires}, http.StatusNoContent, nil)
	e.call("GET", "/api/settings/microsoft", nil, http.StatusOK, &ms)
	if !ms.Configured || ms.ClientID != "id" || ms.Expires == nil || !ms.Expires.Equal(expires) {
		t.Fatalf("set: %+v", ms)
	}
	var out map[string]string
	e.call("POST", "/api/accounts/microsoft", map[string]any{"name": "od"}, http.StatusOK, &out)
	u, _ := url.Parse(out["url"])
	for query, want := range map[string]string{
		"error=access_denied&error_description=The+user+cancelled": "/#/accounts?error=Microsoft+sign-in+was+not+completed%3A+access_denied%3A+The+user+cancelled",
		"state=bogus&code=good":                          "/#/accounts?error=",
		"state=" + u.Query().Get("state") + "&code=good": "/#/accounts?added=od",
	} {
		resp := e.call("GET", "/api/oauth/microsoft/callback?"+query, nil, http.StatusSeeOther, nil)
		if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, want) {
			t.Errorf("%s: redirected to %s", query, loc)
		}
	}
	var accts []server.Account
	e.call("GET", "/api/accounts", nil, http.StatusOK, &accts)
	if len(accts) != 1 || accts[0].Provider != "onedrive" || accts[0].Domain != "microsoft/me@outlook.example" || accts[0].Total != 1<<40 {
		t.Fatalf("accounts = %+v", accts)
	}
	var again map[string]string
	e.call("POST", "/api/accounts/od/microsoft", nil, http.StatusOK, &again)
	u, _ = url.Parse(again["url"])
	if u.Query().Get("login_hint") != "me@outlook.example" {
		t.Fatalf("signing in again: %s", again["url"])
	}
	resp := e.call("GET", "/api/oauth/microsoft/callback?state="+u.Query().Get("state")+"&code=good", nil, http.StatusSeeOther, nil)
	if loc := resp.Header.Get("Location"); loc != "/#/accounts?signed_in=od" {
		t.Fatalf("signed in again: redirected to %s", loc)
	}
	e.call("POST", "/api/accounts/od/google", nil, http.StatusBadRequest, nil)
}

func TestStatusMapping(t *testing.T) {
	for err, want := range map[error]int{
		server.ErrNoPool:       http.StatusConflict,
		vfs.ErrNoSpace:         http.StatusInsufficientStorage,
		server.ErrInvalid:      http.StatusBadRequest,
		fs.ErrInvalid:          http.StatusBadRequest,
		vfs.ErrIsDir:           http.StatusBadRequest,
		server.ErrDenied:       http.StatusForbidden,
		fs.ErrPermission:       http.StatusForbidden,
		server.ErrNotFound:     http.StatusNotFound,
		fs.ErrNotExist:         http.StatusNotFound,
		server.ErrConflict:     http.StatusConflict,
		vfs.ErrVolumeLocked:    http.StatusForbidden,
		vfs.ErrNotEmpty:        http.StatusConflict,
		server.ErrUnavailable:  http.StatusBadGateway,
		server.ErrLocked:       http.StatusServiceUnavailable,
		errors.New("anything"): http.StatusInternalServerError,
	} {
		if got, _ := status(fmt.Errorf("wrapped: %w", err)); got != want {
			t.Errorf("status(%v) = %d, want %d", err, got, want)
		}
	}
	if _, code := status(vfs.ErrVolumeLocked); code != "volume_locked" {
		t.Errorf("a locked volume's code = %s", code)
	}
	// An unexpected failure is logged and reported as a 500.
	var logged bytes.Buffer
	a := &API{Log: slog.New(slog.NewTextHandler(&logged, nil))}
	w := httptest.NewRecorder()
	a.fail(w, httptest.NewRequest("GET", "/api/x", nil), errors.New("boom"))
	if w.Code != 500 || !strings.Contains(logged.String(), "boom") {
		t.Fatalf("500 handling: %d %q", w.Code, logged.String())
	}
}

// TestSecurityRoutes (ADR-0049): an administrator chooses the level, and
// the web app shows a refusal as it is, or keeps this node's level over an
// imported pool's old one (none here). After a restart the node is
// locked: only the open routes answer, and /api/unlock unlocks it -- with
// a user's password if the level lets them, an administrator's, which
// signs them in too, or a recovery key.
func TestSecurityRoutes(t *testing.T) {
	var dir string
	e := newEnv(t, func(c *server.Config) { dir = c.DataDir })
	restart := func() {
		e.s.Close()
		e = newEnv(t, func(c *server.Config) { c.DataDir = dir })
	}
	e.call("DELETE", "/api/security/imported", nil, http.StatusUnauthorized, nil)
	e.signIn()
	var sec server.Security
	e.call("GET", "/api/security", nil, http.StatusOK, &sec)
	if sec.Level != keys.LevelAutomatic || sec.Env || sec.Wanted != nil || sec.Imported != nil {
		t.Fatalf("security = %+v", sec)
	}
	e.call("DELETE", "/api/security/imported", nil, http.StatusNoContent, nil)
	var p problem
	e.call("PUT", "/api/security", map[string]any{"level": "admin", "password": "correct horse"}, http.StatusConflict, &p)
	if p.Error != "Can't switch to Administrator: save a recovery key first." {
		t.Fatalf("refused = %+v", p)
	}
	var rk server.NewRecoveryKey
	e.call("POST", "/api/keys/recovery", map[string]string{"password": "correct horse"}, http.StatusCreated, &rk)
	e.call("PUT", "/api/security", map[string]any{"level": "admin", "password": "nope"}, http.StatusForbidden, nil)
	e.call("PUT", "/api/security", map[string]any{"level": "admin", "also": []string{"users"}, "password": "correct horse"}, http.StatusOK, &sec)
	if sec.Level != keys.LevelAdmin || len(sec.Also) != 1 || sec.Also[0] != keys.AlsoUsers {
		t.Fatalf("security = %+v", sec)
	}
	e.call("POST", "/api/users", map[string]any{"name": "pat", "password": "pat's password"}, http.StatusCreated, nil)

	restart()
	var st stateReply
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if !st.Locked || st.Level != keys.LevelAdmin || st.Pool || st.User != nil {
		t.Fatalf("state while locked = %+v", st)
	}
	e.call("GET", "/api/users", nil, http.StatusServiceUnavailable, &p)
	if p.Code != "node_locked" {
		t.Fatalf("a route while locked = %+v", p)
	}
	e.call("POST", "/api/unlock", map[string]string{"username": "admin", "password": "wrong password"}, http.StatusUnauthorized, nil)
	e.call("POST", "/api/unlock", map[string]string{"secret": "TDRK1-nonsense"}, http.StatusForbidden, &p)
	if p.Error != "That's not one of TritonDrive's recovery keys or passphrases." {
		t.Fatalf("a wrong recovery key = %+v", p)
	}
	// A user's unlock signs them in, to their shares (ADR-0051).
	var ur unlockReply
	e.call("POST", "/api/unlock", map[string]string{"username": "pat", "password": "pat's password"}, http.StatusOK, &ur)
	if ur.Locked || ur.User == nil || ur.User.Name != "pat" || ur.User.Admin {
		t.Fatalf("a user's unlock = %+v", ur)
	}
	e.call("GET", "/api/me", nil, http.StatusOK, nil)
	e.call("GET", "/api/users", nil, http.StatusForbidden, nil)

	restart()
	e.call("POST", "/api/unlock", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusOK, &ur)
	if ur.Locked || ur.User == nil || !ur.User.Admin {
		t.Fatalf("an administrator's unlock = %+v", ur)
	}
	e.call("GET", "/api/me", nil, http.StatusOK, nil)

	restart()
	e.call("POST", "/api/unlock", map[string]string{"secret": rk.Key}, http.StatusOK, &ur)
	if ur.Locked {
		t.Fatalf("the recovery key's unlock = %+v", ur)
	}
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if st.Locked || st.Level != keys.LevelAdmin {
		t.Fatalf("state once unlocked = %+v", st)
	}
}

// TestAlertRoutes (ADR-0050): administrators add, test, change and remove
// alert channels; Settings never gets their secrets back.
func TestAlertRoutes(t *testing.T) {
	var got []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Title, Text string } // JSON's title, or Slack's text
		json.NewDecoder(r.Body).Decode(&m)
		if m.Title == "" {
			m.Title, _, _ = strings.Cut(m.Text, "\n")
		}
		got = append(got, r.URL.Path+" "+m.Title)
	}))
	defer hook.Close()
	e := newEnv(t)
	e.call("GET", "/api/alerts", nil, http.StatusUnauthorized, nil)
	e.signIn()
	var p problem
	e.call("POST", "/api/alerts", map[string]any{"kind": "ntfy", "topic": "no spaces please"}, http.StatusBadRequest, &p)
	if p.Error != "A topic is up to 64 letters, digits, - and _." {
		t.Fatalf("refused = %+v", p)
	}
	e.call("POST", "/api/alerts/test", map[string]any{"kind": "webhook", "url": hook.URL + "/new/s3cret"}, http.StatusNoContent, nil)
	var c server.AlertChannel
	e.call("POST", "/api/alerts", map[string]any{"kind": "webhook", "url": hook.URL + "/hook/s3cret", "format": "json", "urgent_only": true}, http.StatusCreated, &c)
	if c.ID == "" || !c.UrgentOnly || c.Format != "json" || strings.Contains(c.URL, "s3cret") {
		t.Fatalf("added = %+v", c)
	}
	var raw []byte
	e.call("GET", "/api/alerts", nil, http.StatusOK, &raw)
	if strings.Contains(string(raw), "s3cret") || !strings.Contains(string(raw), `"label"`) {
		t.Fatalf("listed: %s", raw)
	}
	e.call("POST", "/api/alerts/test", map[string]any{"id": c.ID, "kind": "webhook", "url": c.URL}, http.StatusNoContent, nil)
	var ch server.AlertChannel
	e.call("PUT", "/api/alerts/"+c.ID, map[string]any{"kind": "webhook", "url": c.URL, "format": "slack"}, http.StatusOK, &ch)
	if ch.Format != "slack" || ch.UrgentOnly || ch.ID != c.ID {
		t.Fatalf("changed = %+v", ch)
	}
	e.call("PUT", "/api/alerts/nope", map[string]any{"kind": "webhook", "url": c.URL}, http.StatusNotFound, nil)
	e.call("POST", "/api/alerts/test", map[string]any{"kind": "webhook", "url": "http://127.0.0.1:1/x"}, http.StatusBadGateway, &p)
	if p.Code != "unavailable" || strings.Contains(p.Error, "/x") {
		t.Fatalf("a webhook that doesn't answer = %+v", p)
	}
	e.call("DELETE", "/api/alerts/"+c.ID, nil, http.StatusNoContent, nil)
	var al server.Alerts
	e.call("GET", "/api/alerts", nil, http.StatusOK, &al)
	if len(al.Channels) != 0 || len(al.Log) != 4 || al.Log[0].Title != "Alerts stopped here" {
		t.Fatalf("after removing = %+v", al)
	}
	if want := "/new/s3cret Test alert,/hook/s3cret Test alert,/hook/s3cret *Alerts stopped here*"; strings.Join(got, ",") != want {
		t.Fatalf("the webhook got %q; want %q", got, want)
	}
}
