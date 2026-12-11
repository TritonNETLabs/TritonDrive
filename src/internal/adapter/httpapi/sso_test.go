package httpapi

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/oidctest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newSSOEnv(t *testing.T) (*env, *oidctest.Provider, *testClock) {
	t.Helper()
	p := oidctest.New(t)
	c := &testClock{t: time.Now().UTC()}
	p.Now = c.now
	e := newEnv(t, func(cfg *server.Config) {
		cfg.Now = c.now
		cfg.OIDC = &server.OIDCConfig{Issuer: p.Issuer, ClientID: p.ClientID, ClientSecret: p.ClientSecret, AdminGroup: "admins", Name: "authentik"}
	})
	return e, p, c
}

// browser returns the same server seen from another browser.
func (e *env) browser() *env {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &env{t: e.t, srv: e.srv, s: e.s, c: c}
}

// sso plays the browser through a sign-in: start, the provider, and the
// callback. It returns where the callback sends the browser.
func (e *env) sso(p *oidctest.Provider, start string, who oidctest.Person, tamper ...oidctest.Tamper) string {
	e.t.Helper()
	loc := e.call("GET", start, nil, http.StatusSeeOther, nil).Header.Get("Location")
	q, err := p.Authorize(loc, who, tamper...)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.call("GET", server.CallbackPath+"?"+q.Encode(), nil, http.StatusSeeOther, nil).Header.Get("Location")
}

var (
	ssoAlice = oidctest.Person{Subject: "a1", Username: "alice", Groups: []string{"admins"}}
	ssoBob   = oidctest.Person{Subject: "b1", Username: "bob", Groups: []string{"family"}}
)

func TestSSOSignIn(t *testing.T) {
	e, p, _ := newSSOEnv(t)
	var st stateReply
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if st.SetupNeeded || st.User != nil || st.SignIn.Password || st.SignIn.SSO != "authentik" || st.SignIn.AdminGroup != "admins" ||
		st.SignIn.RedirectURL != "https://nas.example.com/api/auth/oidc/callback" {
		t.Fatalf("state = %+v", st)
	}
	var prob problem
	e.call("POST", "/api/login", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusForbidden, &prob)
	if prob.Code != "sso_only" || !strings.Contains(prob.Error, "authentik") {
		t.Fatalf("password sign-in = %+v", prob)
	}
	e.call("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, http.StatusConflict, nil)

	// Starting sends the browser to the provider and binds the attempt to it.
	resp := e.call("GET", "/api/auth/oidc/start?return=settings", nil, http.StatusSeeOther, nil)
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, p.URL+"/authorize?") {
		t.Fatalf("start redirects to %q", loc)
	}
	var bound *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == ssoCookie {
			bound = c
		}
	}
	if bound == nil || !bound.HttpOnly || bound.Path != "/api/auth/oidc/" || bound.SameSite != http.SameSiteLaxMode {
		t.Fatalf("binding cookie = %+v", bound)
	}

	if loc := e.sso(p, "/api/auth/oidc/start?return=settings", ssoAlice); loc != "/#/settings" {
		t.Fatalf("after sign-in: %q", loc)
	}
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if st.User == nil || st.User.Name != "alice" || !st.User.Admin || !st.User.SSO {
		t.Fatalf("state after sign-in = %+v", st.User)
	}
	e.call("GET", "/api/accounts", nil, http.StatusOK, nil)

	// Someone outside the group sees only their own shares.
	b := e.browser()
	if loc := b.sso(p, "/api/auth/oidc/start", ssoBob); loc != "/#/" {
		t.Fatalf("bob lands on %q", loc)
	}
	b.call("GET", "/api/accounts", nil, http.StatusForbidden, &prob)
	if prob.Code != "admin_only" {
		t.Fatalf("share user on an admin route = %+v", prob)
	}
	b.call("GET", "/api/users", nil, http.StatusForbidden, nil)
	b.call("POST", "/api/keys/recovery", map[string]string{}, http.StatusForbidden, nil)
	var mine []server.Share
	b.call("GET", "/api/me/shares", nil, http.StatusOK, &mine)
	if mine == nil || len(mine) != 0 {
		t.Fatalf("bob's shares = %#v", mine)
	}
	var pw map[string]string
	b.call("POST", "/api/me/share-password", nil, http.StatusOK, &pw)
	if len(pw["password"]) != 23 {
		t.Fatalf("share password = %v", pw)
	}
	if err := e.s.Authenticate(ctx, "bob", pw["password"]); err != nil {
		t.Fatal(err)
	}
	b.call("POST", "/api/logout", nil, http.StatusNoContent, nil)
	b.call("GET", "/api/me/shares", nil, http.StatusUnauthorized, nil)
}

func TestSSOCallbackChecks(t *testing.T) {
	e, p, _ := newSSOEnv(t)
	// Finished in another browser: refused, no session.
	loc := e.call("GET", "/api/auth/oidc/start", nil, http.StatusSeeOther, nil).Header.Get("Location")
	q, _ := p.Authorize(loc, ssoAlice)
	other := e.browser()
	got := other.call("GET", server.CallbackPath+"?"+q.Encode(), nil, http.StatusSeeOther, nil).Header.Get("Location")
	if !strings.HasPrefix(got, "/#/?error=") || !strings.Contains(got, "another+browser") {
		t.Fatalf("callback in another browser goes to %q", got)
	}
	other.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)

	// The provider says no: back where it started, with the reason.
	loc = e.call("GET", "/api/auth/oidc/start?return=settings", nil, http.StatusSeeOther, nil).Header.Get("Location")
	u, _ := url.Parse(loc)
	state := u.Query().Get("state")
	cancel := url.Values{"state": {state}, "error": {"access_denied"}, "error_description": {"Policy denied"}}
	got = e.call("GET", server.CallbackPath+"?"+cancel.Encode(), nil, http.StatusSeeOther, nil).Header.Get("Location")
	if !strings.HasPrefix(got, "/#/settings?error=") || !strings.Contains(got, "access_denied") || !strings.Contains(got, "Policy+denied") {
		t.Fatalf("cancelled sign-in goes to %q", got)
	}
	e.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)

	// A forged token: an error, no session.
	got = e.sso(p, "/api/auth/oidc/start", ssoAlice, oidctest.Tamper{BadSignature: true})
	if !strings.HasPrefix(got, "/#/?error=") {
		t.Fatalf("forged token goes to %q", got)
	}
	e.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)

	// Pages to return to are plain names only.
	if got := e.sso(p, "/api/auth/oidc/start?return=//evil.example.com", ssoAlice); got != "/#/" {
		t.Fatalf("odd return page goes to %q", got)
	}
}

// TestSSOKeySlots: with an identity provider, a key slot change asks for a
// sign-in there in the last few minutes, not a password.
func TestSSOKeySlots(t *testing.T) {
	e, p, c := newSSOEnv(t)
	stale := ssoAlice
	stale.AuthTime = c.now().Add(-2 * time.Hour)
	e.sso(p, "/api/auth/oidc/start", stale)
	var prob problem
	e.call("POST", "/api/keys/recovery", map[string]string{}, http.StatusForbidden, &prob)
	if prob.Code != "reauth" {
		t.Fatalf("stale session = %+v", prob)
	}
	fresh := ssoAlice
	fresh.AuthTime = c.now()
	if loc := e.sso(p, "/api/auth/oidc/start?reauth=1&return=settings", fresh); loc != "/#/settings?confirmed=1" {
		t.Fatalf("after confirming: %q", loc)
	}
	var key server.NewRecoveryKey
	e.call("POST", "/api/keys/recovery", map[string]string{}, http.StatusCreated, &key)
	if !strings.HasPrefix(key.Key, "TDRK1-") {
		t.Fatalf("key = %+v", key)
	}
	c.advance(10 * time.Minute)
	e.call("POST", "/api/keys/recovery", map[string]string{}, http.StatusForbidden, &prob)
	if prob.Code != "reauth" {
		t.Fatalf("ten minutes later = %+v", prob)
	}
}

func TestLoginLinkRoute(t *testing.T) {
	var dir string
	e := newEnv(t, func(c *server.Config) { dir = c.DataDir })
	e.signIn()
	// Without a provider, starting a provider sign-in says so.
	if loc := e.call("GET", "/api/auth/oidc/start", nil, http.StatusSeeOther, nil).Header.Get("Location"); !strings.HasPrefix(loc, "/#/?error=") {
		t.Fatalf("start without a provider goes to %q", loc)
	}
	link, err := server.CreateLoginLink(ctx, server.LinkTarget{DataDir: dir}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	b := e.browser()
	if loc := b.call("GET", "/api/auth/link?token="+link, nil, http.StatusSeeOther, nil).Header.Get("Location"); loc != "/#/" {
		t.Fatalf("login link goes to %q", loc)
	}
	b.call("GET", "/api/accounts", nil, http.StatusOK, nil)
	c := e.browser()
	if loc := c.call("GET", "/api/auth/link?token="+link, nil, http.StatusSeeOther, nil).Header.Get("Location"); !strings.Contains(loc, "error=") {
		t.Fatalf("a used link goes to %q", loc)
	}
	c.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
}

// What went wrong comes back to the sign-in page as one short line: here
// authentik's whole 404 page for an application it doesn't know, which
// used to land in the address and on the page.
func TestSSOErrorsComeBackAsOneLine(t *testing.T) {
	authentik := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("\n\n<!DOCTYPE html>\n<html><body>" + strings.Repeat("<p>Not Found</p>\n", 500) + "</body></html>\n"))
	}))
	t.Cleanup(authentik.Close)
	issuer := authentik.URL + "/application/o/tritondrive/"
	e := newEnv(t, func(cfg *server.Config) {
		cfg.OIDC = &server.OIDCConfig{Issuer: issuer, ClientID: "tritondrive", ClientSecret: "secret", AdminGroup: "admins", Name: "authentik"}
	})
	loc := e.call("GET", "/api/auth/oidc/start", nil, http.StatusSeeOther, nil).Header.Get("Location")
	q, err := url.ParseQuery(strings.TrimPrefix(loc, "/#/?"))
	want := "Couldn't read authentik's sign-in settings at " + issuer + ": it answered 404 Not Found. " +
		"Check the issuer address: copy it exactly, including any trailing slash."
	if err != nil || !strings.HasPrefix(loc, "/#/?error=") || q.Get("error") != want {
		t.Fatalf("starting sent the browser to %q; want the sign-in page saying %q", loc, want)
	}

	for in, want := range map[string]string{
		"Start again.": "Start again.",
		"sign-in rejected: oauth2: cannot fetch token: 400 Bad Request\nResponse: <html>": "sign-in rejected: oauth2: cannot fetch token: 400 Bad Request",
		strings.Repeat("x", 400): strings.Repeat("x", 300) + "…",
	} {
		if got, _ := url.ParseQuery(errorQuery(in)); got.Get("error") != want {
			t.Errorf("errorQuery(%.30q) = %q; want %q", in, got.Get("error"), want)
		}
	}
}
