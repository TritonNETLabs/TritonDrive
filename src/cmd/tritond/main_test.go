package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pkgsftp "github.com/pkg/sftp"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

func TestOptions(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	o, err := loadOptions(env(nil))
	if err != nil || o.dataDir != "/var/lib/tritondrive" || o.listen != ":8080" || o.sftpListen != ":2222" || o.cacheBytes != 2<<30 || o.logLevel != slog.LevelInfo {
		t.Fatalf("defaults = %+v, %v", o, err)
	}
	if o.nfsListen != "off" || o.smb || o.smbRunDir != "/run/tritondrive" || o.smbPort != 0 {
		t.Fatalf("NFS and SMB are off by default: %+v", o)
	}
	if !o.pack {
		t.Fatal("packing small blocks is on by default (ADR-0022)")
	}
	if !o.writeLog {
		t.Fatal("logging small synced writes is on by default (ADR-0054)")
	}
	if !o.nfsLocks {
		t.Fatal("NFS clients' locks are on by default (ADR-0030)")
	}
	if !o.nfsDelegations {
		t.Fatal("NFSv4 delegations are on by default (ADR-0043)")
	}
	if o.nvmeListen != "off" || o.nvmeDiscovery != "off" {
		t.Fatalf("NVMe/TCP is off by default (ADR-0056): %q, %q", o.nvmeListen, o.nvmeDiscovery)
	}
	if !o.s3On() || o.s3Listen != ":9000" || o.s3Region != "us-east-1" || o.s3URL() != "http://localhost:9000" {
		t.Fatalf("S3 is on at :9000 by default (ADR-0032): %+v, %s", o, o.s3URL())
	}
	if len(o.trustedProxies) != 0 {
		t.Fatalf("proxies trusted by default: %v", o.trustedProxies)
	}
	if o, err := loadOptions(env(map[string]string{"TD_TRUSTED_PROXIES": "172.18.0.5, 10.0.0.0/8 fd00::/8"})); err != nil ||
		fmt.Sprint(o.trustedProxies) != "[172.18.0.5/32 10.0.0.0/8 fd00::/8]" {
		t.Fatalf("TD_TRUSTED_PROXIES: %v, %v", o.trustedProxies, err)
	}
	o, err = loadOptions(env(map[string]string{"TD_PUBLIC_URL": "https://nas.example.com/", "TD_CACHE_SIZE": "0", "TD_LOG_LEVEL": "debug", "TD_SFTP_PUBLIC_PORT": "12222",
		"TD_NFS_LISTEN": ":2049", "TD_NFS_PUBLIC_PORT": "20490", "TD_NFS_LOCKS": "off", "TD_NFS_DELEGATIONS": "off", "TD_SMB": "on", "TD_SMB_PORT": "4450", "TD_SMB_RUN_DIR": "/tmp/td", "TD_PACK": "off", "TD_WRITE_LOG": "off"}))
	if err != nil || o.publicURL != "https://nas.example.com" || o.cacheBytes != 0 || o.logLevel != slog.LevelDebug || o.sftpPublicPort != 12222 ||
		o.nfsListen != ":2049" || o.nfsPublicPort != 20490 || o.nfsLocks || o.nfsDelegations || !o.smb || o.smbPort != 4450 || o.smbRunDir != "/tmp/td" || o.pack || o.writeLog {
		t.Fatalf("options = %+v, %v", o, err)
	}
	for name, m := range map[string]map[string]string{
		"bad size":     {"TD_CACHE_SIZE": "lots"},
		"bad level":    {"TD_LOG_LEVEL": "loud"},
		"bad url":      {"TD_PUBLIC_URL": "nas.example.com"},
		"half tls":     {"TD_TLS_CERT": "/c.pem"},
		"ftp scheme":   {"TD_PUBLIC_URL": "ftp://x"},
		"bad port":     {"TD_SFTP_PUBLIC_PORT": "70000"},
		"bad nfs port": {"TD_NFS_PUBLIC_PORT": "0"},
		"bad nvme":     {"TD_NVME_LISTEN": "4420"},
		"nvme port":    {"TD_NVME_LISTEN": ":4420", "TD_NVME_PUBLIC_PORT": "-1"},
		"nvme address": {"TD_NVME_LISTEN": ":4420", "TD_NVME_ADDRESS": "http://nas"},
		"bad smb port": {"TD_SMB_PORT": "x"},
		"smb yes":      {"TD_SMB": "yes"},
		"pack maybe":   {"TD_PACK": "maybe"},
		"log maybe":    {"TD_WRITE_LOG": "maybe"},
		"nfs locks?":   {"TD_NFS_LOCKS": "yes"},
		"delegations?": {"TD_NFS_DELEGATIONS": "1"},
		"sqlite url":   {"TD_DATABASE_URL": "postgres://db/tritondrive"},
		"bad s3 url":   {"TD_S3_PUBLIC_URL": "s3.example.com"},
		"bad security": {"TD_SECURITY_LEVEL": "high"},
		"kek, admin":   {"TD_KEK": "env://KEK", "TD_SECURITY_LEVEL": "admin"},
		"also alone":   {"TD_UNLOCK_ALSO": "users"},
		"tang, no thp": {"TD_SECURITY_LEVEL": "network", "TD_TANG": "http://tang.lan"},
		"bad proxy":    {"TD_TRUSTED_PROXIES": "172.18.0.5, proxy.lan"},
	} {
		if _, err := loadOptions(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for in, want := range map[string]int64{"1024": 1024, "4GiB": 4 << 30, "500 MB": 500 << 20, "1tb": 1 << 40, "7B": 7, "2KiB": 2048} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v", in, got, err)
		}
	}
	if _, err := parseSize("-1GB"); err == nil {
		t.Error("negative size accepted")
	}
	if err := run(context.Background(), env(map[string]string{"TD_LOG_LEVEL": "nope"}), io.Discard, nil); err == nil {
		t.Error("run with bad options")
	}
	// The security level (ADR-0049); TD_KEK only at automatic.
	o, err = loadOptions(env(map[string]string{"TD_SECURITY_LEVEL": "network", "TD_UNLOCK_ALSO": "services", "TD_TANG": "http://tang.lan#abc"}))
	if err != nil || o.security == nil || o.security.Level != "network" || len(o.security.Also) != 1 || len(o.security.Tang) != 1 {
		t.Fatalf("a security level: %+v, %v", o.security, err)
	}
	if o, err := loadOptions(env(map[string]string{"TD_KEK": "env://KEK", "TD_SECURITY_LEVEL": "automatic"})); err != nil || o.security.Level != "automatic" {
		t.Fatalf("TD_KEK at automatic: %v", err)
	}
}

func TestOIDCOptions(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	base := map[string]string{
		"TD_PUBLIC_URL": "https://nas.example.com", "TD_OIDC_ISSUER": "https://auth.example.com/application/o/tritondrive/",
		"TD_OIDC_CLIENT_ID": "td", "TD_OIDC_CLIENT_SECRET": "s3cret", "TD_OIDC_ADMIN_GROUP": "tritondrive-admins",
	}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range base {
			m[a] = b
		}
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	o, err := loadOptions(env(base))
	if err != nil || o.oidc == nil || o.oidc.Issuer != base["TD_OIDC_ISSUER"] || o.oidc.ClientSecret != "s3cret" ||
		o.oidc.AdminGroup != "tritondrive-admins" || o.oidc.Name != "single sign-on" || o.oidc.GroupsClaim != "groups" || o.oidc.Scopes != nil {
		t.Fatalf("oidc = %+v, %v", o.oidc, err)
	}
	if o, _ := loadOptions(env(nil)); o.oidc != nil {
		t.Fatal("OIDC on without an issuer")
	}
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("from-a-file\n"), 0o600)
	m := with("TD_OIDC_CLIENT_SECRET", "")
	m["TD_OIDC_CLIENT_SECRET_FILE"], m["TD_OIDC_NAME"], m["TD_OIDC_SCOPES"] = secret, "authentik", "openid profile email groups"
	if o, err := loadOptions(env(m)); err != nil || o.oidc.ClientSecret != "from-a-file" || o.oidc.Name != "authentik" || len(o.oidc.Scopes) != 4 {
		t.Fatalf("oidc = %+v, %v", o.oidc, err)
	}
	both := with("TD_OIDC_CLIENT_SECRET_FILE", secret)
	missingFile := with("TD_OIDC_CLIENT_SECRET", "")
	missingFile["TD_OIDC_CLIENT_SECRET_FILE"] = filepath.Join(t.TempDir(), "nope")
	for name, m := range map[string]map[string]string{
		"no client":      with("TD_OIDC_CLIENT_ID", ""),
		"no admin group": with("TD_OIDC_ADMIN_GROUP", ""),
		"no public URL":  with("TD_PUBLIC_URL", ""),
		"bad issuer":     with("TD_OIDC_ISSUER", "auth.example.com"),
		"two secrets":    both,
		"missing secret": missingFile,
	} {
		if _, err := loadOptions(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoginLinkCommand(t *testing.T) {
	dir := t.TempDir()
	key, _ := keys.NewLocal("test", bytes.Repeat([]byte{7}, 32))
	ring, _ := keys.NewRing(key)
	s, err := server.Open(context.Background(), server.Config{DataDir: dir, Keys: ring, PasswordCost: bcrypt.MinCost,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	s.Setup(context.Background(), "admin", "correct horse")
	s.Close()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	var out bytes.Buffer
	if err := loginLink(context.Background(), env(map[string]string{"TD_DATA_DIR": dir}), []string{"admin"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "http://localhost:8080/api/auth/link?token=") {
		t.Fatalf("output = %q", out.String())
	}
	out.Reset()
	if err := loginLink(context.Background(), env(map[string]string{"TD_DATA_DIR": dir, "TD_PUBLIC_URL": "https://nas.example.com"}), []string{"admin"}, &out); err != nil ||
		!strings.Contains(out.String(), "https://nas.example.com/api/auth/link?token=") {
		t.Fatalf("output = %q, %v", out.String(), err)
	}
	for _, args := range [][]string{nil, {"a", "b"}, {"--help"}, {"nobody"}} {
		if err := loginLink(context.Background(), env(map[string]string{"TD_DATA_DIR": dir}), args, io.Discard); err == nil {
			t.Errorf("login-link %v: accepted", args)
		}
	}
}

// TestKeys: the daemon opens its key slots (ADR-0044) with kek.key in the
// data directory, made on first start, or with the key TD_KEK names; a key
// that opens none of them stops the start. Without its key file it starts
// locked (ADR-0049): a recovery key unlocks it.
func TestKeys(t *testing.T) {
	// start runs the daemon until it listens, and stops it.
	start := func(dir string, tweak ...func(*options)) error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		return serve(ctx, testOptions(dir, tweak...), io.Discard, func(listening) { cancel() })
	}
	dir := t.TempDir()
	if err := start(dir); err != nil {
		t.Fatal(err)
	}
	node, err := os.ReadFile(filepath.Join(dir, keys.NodeKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, keys.TableFile)); err != nil {
		t.Fatal(err)
	}
	if err := start(dir); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if again, _ := os.ReadFile(filepath.Join(dir, keys.NodeKeyFile)); !bytes.Equal(again, node) {
		t.Fatal("the node's key changed on restart")
	}
	os.Rename(filepath.Join(dir, keys.NodeKeyFile), filepath.Join(dir, "elsewhere"))
	if err := start(dir); err != nil {
		t.Fatalf("starting locked, without its key: %v", err)
	}
	if k, err := keys.OpenKeeper(keys.KeeperOptions{Dir: dir}); err != nil || !k.Locked() {
		t.Fatalf("without its key: %v", err)
	}

	// A key from the environment opens the slots it made, and no file is
	// written for it.
	envDir := t.TempDir()
	t.Setenv("TD_TEST_KEK", hex.EncodeToString(keys.GenerateKey()))
	withEnv := func(o *options) { o.kek = "env://TD_TEST_KEK" }
	for range 2 {
		if err := start(envDir, withEnv); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(envDir, keys.NodeKeyFile)); err == nil {
		t.Fatal("wrote a key file for a key from the environment")
	}
	t.Setenv("TD_TEST_KEK", hex.EncodeToString(keys.GenerateKey()))
	if err := start(envDir, withEnv); err == nil || !strings.Contains(err.Error(), "opens no slot") {
		t.Fatalf("another key: %v", err)
	}
	if err := start(t.TempDir(), func(o *options) { o.kek = "vault://x" }); err == nil {
		t.Fatal("unknown key scheme accepted")
	}
}

// daemon runs tritond on loopback ports in a temporary data directory.
type daemon struct {
	t                        *testing.T
	o                        options
	http, sftp, nfs, portmap string
	s3, nvme, nvmeDiscovery  string
	cancel                   context.CancelFunc
	done                     chan error
}

// testOptions are a daemon's options for tests: loopback ports, cheap
// crypto and password hashing.
func testOptions(dir string, tweak ...func(*options)) options {
	o := options{
		dataDir: dir, listen: "127.0.0.1:0", sftpListen: "127.0.0.1:0", publicURL: "http://nas.test",
		crypto: crypto.Options{FrameSize: 1024, BlockFrames: 4}, passwordCost: bcrypt.MinCost, logLevel: slog.LevelWarn,
		cacheBytes: 1 << 20, sftpPublicPort: 2022,
	}
	for _, fn := range tweak {
		fn(&o)
	}
	return o
}

func startDaemon(t *testing.T, dir string, tweak ...func(*options)) *daemon {
	t.Helper()
	o := testOptions(dir, tweak...)
	ctx, cancel := context.WithCancel(context.Background())
	d := &daemon{t: t, o: o, cancel: cancel, done: make(chan error, 1)}
	addrs := make(chan listening, 1)
	go func() { d.done <- serve(ctx, o, io.Discard, func(a listening) { addrs <- a }) }()
	select {
	case a := <-addrs:
		d.http, d.sftp, d.nfs, d.portmap, d.s3, d.nvme, d.nvmeDiscovery = "http://"+a.http, a.sftp, a.nfs, a.portmap, a.s3, a.nvme, a.nvmeDiscovery
	case err := <-d.done:
		t.Fatalf("daemon did not start: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("daemon start timed out")
	}
	t.Cleanup(d.stop)
	return d
}

func (d *daemon) stop() {
	if d.cancel == nil {
		return
	}
	d.cancel()
	d.cancel = nil
	if err := <-d.done; err != nil {
		d.t.Errorf("daemon stopped with %v", err)
	}
}

type client struct {
	t    *testing.T
	base string
	hc   *http.Client
}

func newClient(t *testing.T, base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{t: t, base: base, hc: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
}

func (c *client) do(method, path string, body any, want int, out any, auth ...string) []byte {
	c.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("X-TritonDrive", "1")
	if len(auth) == 2 {
		req.SetBasicAuth(auth[0], auth[1])
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		c.t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, want, raw)
	}
	if out != nil {
		json.Unmarshal(raw, out)
	}
	return raw
}

// TestNASEndToEnd drives the whole system the way a person would: through
// the HTTP API, then WebDAV and SFTP clients, across a restart.
func TestNASEndToEnd(t *testing.T) {
	dir := t.TempDir()
	d := startDaemon(t, dir)
	c := newClient(t, d.http)

	if body := c.do("GET", "/healthz", nil, 200, nil); string(body) != "ok\n" {
		t.Fatalf("healthz = %q", body)
	}
	if body := c.do("GET", "/", nil, 200, nil); !bytes.Contains(body, []byte("TritonDrive")) {
		t.Fatal("web application not served")
	}
	c.do("GET", "/metrics", nil, 404, nil) // off without TD_METRICS_TOKEN
	var state map[string]any
	c.do("GET", "/api/state", nil, 200, &state)
	if state["setup_needed"] != true {
		t.Fatalf("state = %v", state)
	}
	c.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, 201, nil)

	// Three "cloud accounts" (folders standing in for providers), one pool.
	for i := 1; i <= 3; i++ {
		c.do("POST", "/api/accounts", map[string]any{"name": fmt.Sprintf("disk%d", i), "provider": "folder",
			"settings": map[string]string{"path": filepath.Join(dir, fmt.Sprintf("cloud%d", i))}}, 201, nil)
	}
	c.do("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2", "disk3"}}, 200, nil)
	c.do("POST", "/api/volumes", map[string]any{"name": "family", "profile": "parity"}, 201, nil)
	c.do("POST", "/api/users", map[string]any{"name": "alice", "password": "alice-password"}, 201, nil)
	c.do("POST", "/api/users", map[string]any{"name": "bob", "password": "bob-password"}, 201, nil)
	var share map[string]any
	c.do("POST", "/api/shares", map[string]any{"name": "photos", "volume": "family", "path": "/photos",
		"access": []map[string]any{{"user": "alice", "writable": true}, {"user": "bob", "writable": false}}}, 201, &share)
	if share["webdav"] != "http://nas.test/dav/photos/" || share["sftp"] != "sftp://nas.test:2022/photos" {
		t.Fatalf("share = %v", share)
	}

	// WebDAV: alice uploads, bob reads but cannot write.
	photo := bytes.Repeat([]byte("JPEG"), 20000)
	c.do("PUT", "/dav/photos/beach.jpg", photo, 201, nil, "alice", "alice-password")
	c.do("MKCOL", "/dav/photos/2026", nil, 201, nil, "alice", "alice-password")
	if got := c.do("GET", "/dav/photos/beach.jpg", nil, 200, nil, "bob", "bob-password"); !bytes.Equal(got, photo) {
		t.Fatal("WebDAV read differs")
	}
	c.do("PUT", "/dav/photos/bob.txt", []byte("x"), 403, nil, "bob", "bob-password")
	c.do("GET", "/dav/photos/beach.jpg", nil, 401, nil, "bob", "wrong")
	c.do("PROPFIND", "/dav/photos/", nil, 207, nil, "alice", "alice-password")

	// SFTP: alice sees her shares, reads alice's upload, writes a file.
	conn, err := ssh.Dial("tcp", d.sftp, &ssh.ClientConfig{User: "alice", Auth: []ssh.AuthMethod{ssh.Password("alice-password")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := pkgsftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	top, err := sc.ReadDir("/")
	if err != nil || len(top) != 1 || top[0].Name() != "photos" {
		t.Fatalf("SFTP top = %v, %v", top, err)
	}
	f, err := sc.Open("/photos/beach.jpg")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, photo) {
		t.Fatal("SFTP read differs")
	}
	w, err := sc.Create("/photos/2026/notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("written over SFTP"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	sc.Close()
	conn.Close()

	// The web API sees both, and the pool accounts for them.
	var list []map[string]any
	c.do("GET", "/api/files/family?path=/photos/2026", nil, 200, &list)
	if len(list) != 1 || list[0]["name"] != "notes.txt" {
		t.Fatalf("API list = %v", list)
	}
	var vols []map[string]any
	c.do("GET", "/api/volumes", nil, 200, &vols)
	if vols[0]["used"].(float64) != float64(len(photo)+len("written over SFTP")) {
		t.Fatalf("volume usage = %v", vols[0])
	}
	// A recovery key (ADR-0044), kept with the pool's key slots in the
	// clouds.
	var recovery struct {
		Key   string `json:"key"`
		Saved bool   `json:"saved"`
	}
	c.do("POST", "/api/keys/recovery", map[string]string{"password": "wrong"}, 403, nil)
	c.do("POST", "/api/keys/recovery", map[string]string{"password": "correct horse", "label": "in the safe"}, 201, &recovery)
	if !strings.HasPrefix(recovery.Key, "TDRK1-") || !recovery.Saved {
		t.Fatalf("recovery key = %+v", recovery)
	}
	// A WebDAV client locks a file -- and its lock outlives the restart
	// (ADR-0030).
	lock, _ := http.NewRequest("LOCK", d.http+"/dav/photos/beach.jpg", strings.NewReader(`<?xml version="1.0"?>
<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner>laptop</D:owner></D:lockinfo>`))
	lock.SetBasicAuth("alice", "alice-password")
	lock.Header.Set("Timeout", "Second-3600")
	resp, err := c.hc.Do(lock)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Lock-Token") == "" {
		t.Fatalf("LOCK: %s", resp.Status)
	}

	// Restart: everything is still there.
	d.stop()
	d = startDaemon(t, dir)
	c = newClient(t, d.http)
	if got := c.do("GET", "/dav/photos/2026/notes.txt", nil, 200, nil, "alice", "alice-password"); string(got) != "written over SFTP" {
		t.Fatalf("after restart: %q", got)
	}
	c.do("POST", "/api/login", map[string]string{"username": "admin", "password": "correct horse"}, 200, nil)
	var pool map[string]any
	c.do("GET", "/api/pool", nil, 200, &pool)
	if pool["name"] != "home" || pool["health"] != "healthy" || pool["last_snapshot"] == nil {
		t.Fatalf("pool after restart = %v", pool)
	}
	// The lock holds still; an administrator sees and releases it.
	c.do("PUT", "/dav/photos/beach.jpg", []byte("over it"), 423, nil, "alice", "alice-password")
	var held []map[string]any
	c.do("GET", "/api/locks", nil, 200, &held)
	if len(held) != 1 || held[0]["volume"] != "family" || held[0]["path"] != "/photos/beach.jpg" || held[0]["protocol"] != "webdav" ||
		held[0]["holder"] != "alice over WebDAV" || held[0]["releasable"] != true {
		t.Fatalf("locks after restart = %v", held)
	}
	c.do("POST", "/api/locks/release", map[string]any{"file": held[0]["file"], "protocol": "webdav", "owner": held[0]["owner"]}, 204, nil)
	c.do("PUT", "/dav/photos/beach.jpg", []byte("over it"), 201, nil, "alice", "alice-password")

	// The machine is lost: a new one, with the same clouds, imports the
	// pool with the recovery key -- and nothing else of the old one.
	d.stop()
	d = startDaemon(t, t.TempDir())
	c = newClient(t, d.http)
	c.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "another horse"}, 201, nil)
	for i := 1; i <= 3; i++ {
		c.do("POST", "/api/accounts", map[string]any{"name": fmt.Sprintf("disk%d", i), "provider": "folder",
			"settings": map[string]string{"path": filepath.Join(dir, fmt.Sprintf("cloud%d", i))}}, 201, nil)
	}
	accounts := []string{"disk1", "disk2", "disk3"}
	var found []map[string]any
	c.do("POST", "/api/pool/scan", map[string]any{"accounts": accounts}, 200, &found)
	if len(found) != 1 || found[0]["keys"] != "slots" || fmt.Sprint(found[0]["unlock"]) != "[recovery]" {
		t.Fatalf("found = %v", found)
	}
	imp := map[string]any{"pool_id": found[0]["id"], "accounts": accounts}
	c.do("POST", "/api/pool/import", imp, 403, nil)
	imp["secret"] = strings.ToLower(recovery.Key)
	c.do("POST", "/api/pool/import", imp, 200, nil)
	if got := c.do("GET", "/dav/photos/2026/notes.txt", nil, 200, nil, "alice", "alice-password"); string(got) != "written over SFTP" {
		t.Fatalf("after import: %q", got)
	}
	var ks map[string]any
	c.do("GET", "/api/keys", nil, 200, &ks)
	if slots := ks["slots"].([]any); len(slots) != 2 || ks["saved"] != true {
		t.Fatalf("keys after import = %v", ks)
	}
}

// TestNFSLocksServed: with NFS on, the port mapper tells clients where the
// lock manager is -- the NFS port people reach -- so they lock without
// nolock (ADR-0030).
func TestNFSLocksServed(t *testing.T) {
	defer func(p string) { portmapPort = p }(portmapPort)
	portmapPort = "0" // a free port: 111 may be taken, or wanted by another test
	d := startDaemon(t, t.TempDir(), func(o *options) { o.nfsListen, o.nfsPublicPort, o.nfsLocks = "127.0.0.1:0", 20490, true })
	if d.portmap == "" {
		t.Fatal("no port mapper")
	}
	var state map[string]any
	newClient(t, d.http).do("GET", "/api/state", nil, 200, &state)
	if state["nfs_locks"] != true {
		t.Fatalf("state = %v", state)
	}
	for _, prog := range []uint32{100003, 100021} { // NFS, the lock manager
		if got := getport(t, d.portmap, prog, map[uint32]uint32{100003: 3, 100021: 4}[prog]); got != 20490 {
			t.Errorf("the port mapper puts program %d at %d, want 20490", prog, got)
		}
	}
	if got := getport(t, d.portmap, 100003, 4); got != 20490 {
		t.Errorf("the port mapper puts NFSv4 at %d, want 20490", got)
	}
	nfs4Served(t, d.nfs)
	// Off, there is no port mapper: NFSv3 clients mount with nolock.
	// NFSv4 is there all the same.
	d = startDaemon(t, t.TempDir(), func(o *options) { o.nfsListen = "127.0.0.1:0" })
	if d.portmap != "" {
		t.Fatalf("a port mapper at %s with NFS locks off", d.portmap)
	}
	nfs4Served(t, d.nfs)
}

// nfs4Served checks the NFS port serves NFSv4.2 (ADR-0031): a client sets
// up a session and lists the pseudo-root.
func nfs4Served(t *testing.T, addr string) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c := nfs4client.New(nc)
	defer c.Close()
	c.MinorVersion = 2
	if err := c.Setup("tritond test", false); err != nil {
		t.Fatalf("NFSv4: %v", err)
	}
	b, slot := c.Seq()
	b.Op(nfsv4.OpPutRootFH)
	r, err := c.DoSeq(b, slot)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := r.Next(nfsv4.OpPutRootFH); st != nfsv4.OK || err != nil {
		t.Fatalf("PUTROOTFH: %v, %v", st, err)
	}
}

// TestNFSv4LocksAcrossRestarts: an NFSv4 client's lock is saved, held
// again when tritond starts -- with NFSv3's locks off, too -- and listed
// and released by an administrator (ADR-0031).
func TestNFSv4LocksAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	nfsOn := func(o *options) { o.nfsListen = "127.0.0.1:0" }
	d := startDaemon(t, dir, nfsOn)
	c := newClient(t, d.http)
	c.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, 201, nil)
	for i := 1; i <= 3; i++ {
		c.do("POST", "/api/accounts", map[string]any{"name": fmt.Sprintf("disk%d", i), "provider": "folder",
			"settings": map[string]string{"path": filepath.Join(dir, fmt.Sprintf("cloud%d", i))}}, 201, nil)
	}
	c.do("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2", "disk3"}}, 200, nil)
	c.do("POST", "/api/volumes", map[string]any{"name": "family", "profile": "parity"}, 201, nil)
	c.do("POST", "/api/shares", map[string]any{"name": "media", "volume": "family", "path": "/media",
		"nfs_clients": []map[string]any{{"network": "127.0.0.1/32", "writable": true}}}, 201, nil)

	// A client makes a file and locks it.
	nc, err := net.DialTimeout("tcp", d.nfs, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	nfs := nfs4client.New(nc)
	defer nfs.Close()
	nfs.MinorVersion = 2
	if err := nfs.Setup("laptop", false); err != nil {
		t.Fatal(err)
	}
	ok := func(r *nfs4client.Result, ops ...nfsv4.Op) {
		t.Helper()
		for _, op := range ops {
			if st, err := r.Next(op); st != nfsv4.OK || err != nil {
				t.Fatalf("%v: %v, %v", op, st, err)
			}
		}
	}
	b, slot := nfs.Seq()
	b.Op(nfsv4.OpPutRootFH)
	b.Op(nfsv4.OpLookup).String("media")
	e := b.Op(nfsv4.OpOpen)
	e.Uint32(0)
	e.Uint32(3) // read and write
	e.Uint32(0)
	e.Uint64(0)
	e.String("open owner")
	e.Uint32(1) // create,
	e.Uint32(0) // unchecked,
	e.Uint32(0) // with no attributes
	e.Opaque(nil)
	e.Uint32(0) // by name
	e.String("notes.txt")
	r, err := nfs.DoSeq(b, slot)
	if err != nil {
		t.Fatal(err)
	}
	ok(r, nfsv4.OpPutRootFH, nfsv4.OpLookup, nfsv4.OpOpen)
	open := r.D.FixedOpaque(16)
	b, slot = nfs.Seq()
	b.Op(nfsv4.OpPutRootFH)
	b.Op(nfsv4.OpLookup).String("media")
	b.Op(nfsv4.OpLookup).String("notes.txt")
	e = b.Op(nfsv4.OpLock)
	e.Uint32(2) // a write lock,
	e.Bool(false)
	e.Uint64(0)
	e.Uint64(10)
	e.Bool(true) // for a new lock owner
	e.Uint32(0)
	e.FixedOpaque(open)
	e.Uint32(0)
	e.Uint64(nfs.ClientID)
	e.String("lock owner")
	if r, err = nfs.DoSeq(b, slot); err != nil {
		t.Fatal(err)
	}
	ok(r, nfsv4.OpPutRootFH, nfsv4.OpLookup, nfsv4.OpLookup, nfsv4.OpLock)

	// Restart, with NFSv3's locks off: the lock is held again.
	d.stop()
	d = startDaemon(t, dir, nfsOn, func(o *options) { o.nfsLocks = false })
	c = newClient(t, d.http)
	c.do("POST", "/api/login", map[string]string{"username": "admin", "password": "correct horse"}, 200, nil)
	var held []map[string]any
	c.do("GET", "/api/locks", nil, 200, &held)
	if len(held) != 1 || held[0]["path"] != "/media/notes.txt" || held[0]["protocol"] != "nfs" ||
		held[0]["holder"] != "testclient over NFSv4" || held[0]["releasable"] != true {
		t.Fatalf("locks after restart = %v", held)
	}
	c.do("POST", "/api/locks/release", map[string]any{"file": held[0]["file"], "protocol": "nfs", "owner": held[0]["owner"]}, 204, nil)
	c.do("GET", "/api/locks", nil, 200, &held)
	if len(held) != 0 {
		t.Fatalf("locks after the release = %v", held)
	}
}

// getport asks a port mapper (RFC 1833, version 2) where a program's
// version is over TCP.
func getport(t *testing.T, addr string, prog, vers uint32) uint32 {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	call := binary.BigEndian.AppendUint32(nil, 0)
	for _, x := range []uint32{7, 0, 2, 100000, 2, 3, 0, 0, 0, 0, prog, vers, 6, 0} { // xid, CALL, RPC 2, PMAP 2, GETPORT, no auth; TCP
		call = binary.BigEndian.AppendUint32(call, x)
	}
	binary.BigEndian.PutUint32(call, 1<<31|uint32(len(call)-4))
	if _, err := c.Write(call); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4+7*4)
	if _, err := io.ReadFull(c, reply); err != nil {
		t.Fatal(err)
	}
	if stat := binary.BigEndian.Uint32(reply[4+6*4-4:]); stat != 0 {
		t.Fatalf("GETPORT: accept_stat %d", stat)
	}
	return binary.BigEndian.Uint32(reply[4+6*4:])
}

func TestPortsInUse(t *testing.T) {
	d := startDaemon(t, t.TempDir())
	o := d.o
	o.dataDir = t.TempDir()
	o.listen = strings.TrimPrefix(d.http, "http://")
	if err := serve(context.Background(), o, io.Discard, nil); err == nil {
		t.Fatal("served on a port in use")
	}
	o.listen, o.sftpListen = "127.0.0.1:0", d.sftp
	if err := serve(context.Background(), o, io.Discard, nil); err == nil {
		t.Fatal("served SFTP on a port in use")
	}
}

func TestHealthcheck(t *testing.T) {
	d := startDaemon(t, t.TempDir())
	env := func(k string) string {
		if k == "TD_LISTEN" {
			return strings.TrimPrefix(d.http, "http://")
		}
		return ""
	}
	if err := healthcheck(env); err != nil {
		t.Fatal(err)
	}
	d.stop()
	if err := healthcheck(env); err == nil {
		t.Fatal("healthy after stopping")
	}
	bad := func(k string) string {
		return map[string]string{"TD_LISTEN": "no-port", "TD_LOG_LEVEL": ""}[k]
	}
	if err := healthcheck(bad); err == nil {
		t.Fatal("healthy with a bad listen address")
	}
	if err := healthcheck(func(k string) string { return map[string]string{"TD_LOG_LEVEL": "x"}[k] }); err == nil {
		t.Fatal("healthy with bad options")
	}
}

func TestNASAddressOptions(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if o, err := loadOptions(env(nil)); err != nil || o.nasAddress != "" || o.diskAddress() != "" {
		t.Fatalf("a NAS address by default: %q, %v", o.nasAddress, err)
	}
	for _, a := range []string{"192.168.200.215", "fd00::215", "files.lan"} {
		if o, err := loadOptions(env(map[string]string{"TD_NAS_ADDRESS": a})); err != nil || o.nasAddress != a {
			t.Fatalf("TD_NAS_ADDRESS %q: %q, %v", a, o.nasAddress, err)
		}
	}
	for _, a := range []string{"http://nas", "nas.lan:22", "-nas", "two words"} {
		if _, err := loadOptions(env(map[string]string{"TD_NAS_ADDRESS": a})); err == nil {
			t.Errorf("TD_NAS_ADDRESS %q accepted", a)
		}
	}

	// Disks are at TD_NVME_ADDRESS if set, else TD_NAS_ADDRESS; discovery
	// tells machines the one that wins, when it is an IP address.
	for _, tc := range []struct{ nvme, nas, want string }{
		{"", "", ""},
		{"", "192.168.200.215", "192.168.200.215"},
		{"10.50.0.5", "192.168.200.215", "10.50.0.5"},
		{"10.50.0.5", "", "10.50.0.5"},
	} {
		if got := (options{nvmeAddress: tc.nvme, nasAddress: tc.nas}).diskAddress(); got != tc.want {
			t.Errorf("TD_NVME_ADDRESS %q, TD_NAS_ADDRESS %q: disks at %q, want %q", tc.nvme, tc.nas, got, tc.want)
		}
	}
}
