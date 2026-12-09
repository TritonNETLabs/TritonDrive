package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

func TestProxiesAddr(t *testing.T) {
	trusted, err := ParseProxies("10.0.0.0/8, 192.0.2.1 ::ffff:172.18.0.0/112")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(trusted); got != "[10.0.0.0/8 192.0.2.1/32 172.18.0.0/16]" {
		t.Fatalf("ParseProxies = %s", got)
	}
	p := &Proxies{Trusted: trusted}
	for _, c := range []struct {
		remote string
		fwd    []string
		want   string
	}{
		{"198.51.100.7:5000", nil, "198.51.100.7"},
		{"[::ffff:198.51.100.7]:5000", nil, "198.51.100.7"},
		// Behind a trusted proxy: the address it says.
		{"10.1.2.3:5000", []string{"198.51.100.7"}, "198.51.100.7"},
		// Through two trusted proxies, after what the client made up.
		{"10.1.2.3:5000", []string{"203.0.113.66, 198.51.100.7", "192.0.2.1"}, "198.51.100.7"},
		// Every hop trusted: the first.
		{"10.1.2.3:5000", []string{"10.9.9.9, 192.0.2.1"}, "10.9.9.9"},
		// Nonsense stops the walk at the last address read.
		{"10.1.2.3:5000", []string{"not an address, 192.0.2.1"}, "192.0.2.1"},
		{"172.18.0.4:5000", []string{"2001:db8::7"}, "2001:db8::7"},
	} {
		r := httptest.NewRequest("GET", "/api/state", nil)
		r.RemoteAddr = c.remote
		for _, f := range c.fwd {
			r.Header.Add("X-Forwarded-For", f)
		}
		if got := p.Addr(r); got.String() != c.want {
			t.Errorf("%s via %q: %s; want %s", c.remote, c.fwd, got, c.want)
		}
	}
	if a, _ := p.Untrusted(); a.IsValid() {
		t.Fatalf("an untrusted proxy before one came: %s", a)
	}
	// A proxy not trusted: its own address, and it's noted.
	r := httptest.NewRequest("GET", "/api/state", nil)
	r.RemoteAddr = "172.19.0.5:5000"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := p.Addr(r); got.String() != "172.19.0.5" {
		t.Errorf("through an untrusted proxy: %s", got)
	}
	if a, at := p.Untrusted(); a.String() != "172.19.0.5" || at.IsZero() {
		t.Errorf("Untrusted = %s, %v", a, at)
	}
	if _, err := ParseProxies("proxy.lan"); err == nil {
		t.Error("a host name was taken")
	}
}

// browser is a browser behind the test's proxy, at an address of its own.
type browser struct {
	e     *env
	c     *http.Client
	addr  string
	agent string
}

func (e *env) from(addr string) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{e: e, c: &http.Client{Jar: jar}, addr: addr, agent: "Mozilla/5.0 Firefox/140.0 at " + addr}
}

func (b *browser) call(method, path string, body any, wantStatus int, out any) *http.Response {
	b.e.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, b.e.srv.URL+path, rd)
	req.Header.Set("X-TritonDrive", "1")
	req.Header.Set("X-Forwarded-For", b.addr)
	req.Header.Set("User-Agent", b.agent)
	resp, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		b.e.t.Fatalf("%s %s from %s: %d, want %d: %s", method, path, b.addr, resp.StatusCode, wantStatus, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			b.e.t.Fatalf("%s %s: decode %s: %v", method, path, raw, err)
		}
	}
	return resp
}

func (b *browser) signIn(name, password string, wantStatus int) *http.Response {
	b.e.t.Helper()
	return b.call("POST", "/api/login", map[string]string{"username": name, "password": password}, wantStatus, nil)
}

// newProxiedEnv is newEnv behind a proxy TritonDrive trusts: browsers say
// their address in X-Forwarded-For.
func newProxiedEnv(t *testing.T) *env {
	e := newEnv(t)
	p := &Proxies{Trusted: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}}
	api := &API{S: e.s, Version: "test", Proxies: p,
		Unrecorded: func(p string) { t.Errorf("%s worked but wrote nothing to the audit log", p) }}
	e.srv = httptest.NewServer(p.Wrap(api.Handler()))
	t.Cleanup(e.srv.Close)
	return e
}

// TestSignInProtectionAPI (ADR-0057): ten wrong passwords from one
// address, and the right one is answered 429 with Retry-After; alice's
// account refuses new browsers but takes the one she signed in with
// before. Administrators see it, with the proxies trusted, and lift it.
func TestSignInProtectionAPI(t *testing.T) {
	e := newProxiedEnv(t)
	admin := e.from("192.0.2.10")
	admin.call("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusCreated, nil)
	admin.call("POST", "/api/users", map[string]any{"name": "alice", "password": "alice's password"}, http.StatusCreated, nil)

	laptop := e.from("192.0.2.20")
	resp := laptop.signIn("alice", "alice's password", http.StatusOK)
	var kept *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == BrowserCookie {
			kept = c
		}
	}
	if kept == nil || !kept.HttpOnly || kept.MaxAge != browserMaxAge || !browserToken(kept.Value) {
		t.Fatalf("the browser cookie: %+v", kept)
	}

	attacker := e.from("198.51.100.1")
	for i := range 10 {
		attacker.signIn("alice", fmt.Sprint("guess ", i), http.StatusUnauthorized)
	}
	resp = attacker.signIn("alice", "alice's password", http.StatusTooManyRequests)
	if resp.Header.Get("Retry-After") != "3600" {
		t.Errorf("Retry-After = %q", resp.Header.Get("Retry-After"))
	}
	var said problem
	attacker.call("POST", "/api/login", map[string]string{"username": "alice", "password": "x"}, http.StatusTooManyRequests, &said)
	if said.Code != "too_many" || said.Error != "Too many wrong passwords from here. Try again in 60 minutes." {
		t.Errorf("said %+v", said)
	}

	// A new browser somewhere new is refused for alice; her laptop, moved,
	// is not.
	stranger := e.from("203.0.113.5")
	stranger.call("POST", "/api/login", map[string]string{"username": "alice", "password": "alice's password"}, http.StatusTooManyRequests, &said)
	if !strings.HasPrefix(said.Error, "Too many wrong passwords for this account from new places.") {
		t.Errorf("a new place: %q", said.Error)
	}
	laptop.addr = "203.0.113.6"
	laptop.signIn("alice", "alice's password", http.StatusOK)

	// What administrators see.
	var p protectionReply
	admin.call("GET", "/api/sign-in-protection", nil, http.StatusOK, &p)
	if len(p.Blocked) != 1 || p.Blocked[0].Address != "198.51.100.1" || len(p.Protected) != 1 || p.Protected[0].Name != "alice" ||
		p.Limits.Tries != 10 || fmt.Sprint(p.Proxies.Trusted) != "[127.0.0.0/8 ::1/128]" || p.Proxies.Untrusted != "" {
		t.Fatalf("sign-in protection: %+v", p)
	}
	laptop.call("GET", "/api/sign-in-protection", nil, http.StatusForbidden, nil)
	admin.call("POST", "/api/sign-in-protection/unblock", map[string]string{}, http.StatusBadRequest, nil)
	admin.call("POST", "/api/sign-in-protection/unblock", map[string]string{"address": "198.51.100.1"}, http.StatusNoContent, nil)
	admin.call("POST", "/api/sign-in-protection/unblock", map[string]string{"address": "198.51.100.1"}, http.StatusNotFound, nil)
	admin.call("POST", "/api/sign-in-protection/unblock", map[string]string{"name": "alice"}, http.StatusNoContent, nil)
	attacker.signIn("alice", "alice's password", http.StatusOK)
	stranger.signIn("alice", "alice's password", http.StatusOK)
}

// TestSessionsAPI (ADR-0057): alice's sessions, with where and in what
// browser; one signed out, the others, then this one; an administrator
// signs her out everywhere.
func TestSessionsAPI(t *testing.T) {
	e := newProxiedEnv(t)
	admin := e.from("192.0.2.10")
	admin.call("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusCreated, nil)
	admin.call("POST", "/api/users", map[string]any{"name": "alice", "password": "alice's password"}, http.StatusCreated, nil)
	laptop, phone, tablet := e.from("192.0.2.20"), e.from("2001:db8::20"), e.from("192.0.2.30")
	laptop.signIn("alice", "alice's password", http.StatusOK)
	phone.signIn("alice", "alice's password", http.StatusOK)
	tablet.signIn("alice", "alice's password", http.StatusOK)

	var list []server.SessionInfo
	laptop.call("GET", "/api/me/sessions", nil, http.StatusOK, &list)
	if len(list) != 3 {
		t.Fatalf("sessions = %+v", list)
	}
	byAddr := map[string]server.SessionInfo{}
	for _, s := range list {
		byAddr[s.Address] = s
	}
	if l := byAddr["192.0.2.20"]; !l.Current || l.Agent != laptop.agent || l.Kind != "password" {
		t.Errorf("the laptop's: %+v", l)
	}
	if p := byAddr["2001:db8::20"]; p.Current || p.Agent != phone.agent {
		t.Errorf("the phone's: %+v", p)
	}

	laptop.call("DELETE", "/api/me/sessions/"+byAddr["2001:db8::20"].ID, nil, http.StatusNoContent, nil)
	phone.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	laptop.call("DELETE", "/api/me/sessions/"+byAddr["2001:db8::20"].ID, nil, http.StatusNotFound, nil)
	var n map[string]int
	laptop.call("POST", "/api/me/sessions/sign-out-others", nil, http.StatusOK, &n)
	if n["signed_out"] != 1 {
		t.Errorf("signed out %v; want the tablet", n)
	}
	tablet.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	resp := laptop.call("DELETE", "/api/me/sessions/"+byAddr["192.0.2.20"].ID, nil, http.StatusNoContent, nil)
	cleared := false
	for _, c := range resp.Cookies() {
		cleared = cleared || (c.Name == CookieName && c.MaxAge < 0)
	}
	if !cleared {
		t.Error("signing this browser out kept its cookie")
	}
	laptop.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)

	laptop.signIn("alice", "alice's password", http.StatusOK)
	phone.signIn("alice", "alice's password", http.StatusOK)
	laptop.call("POST", "/api/users/alice/sign-out", nil, http.StatusForbidden, nil)
	admin.call("POST", "/api/users/alice/sign-out", nil, http.StatusOK, &n)
	if n["signed_out"] != 2 {
		t.Errorf("signed alice out of %v; want 2", n)
	}
	laptop.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	admin.call("POST", "/api/users/nobody/sign-out", nil, http.StatusNotFound, nil)
}

// TestTooManyStatus: the refusal is 429 with Retry-After, rounded up.
func TestTooManyStatus(t *testing.T) {
	if st, code := status(fmt.Errorf("wrapped: %w", &adapter.TooManyError{Account: true})); st != http.StatusTooManyRequests || code != "too_many" {
		t.Errorf("status = %d %s", st, code)
	}
}
