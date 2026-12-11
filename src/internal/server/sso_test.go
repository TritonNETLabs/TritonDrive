package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/auth"
	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/oidctest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

const adminGroup = "tritondrive-admins"

// withOIDC signs people in through the fake provider.
func withOIDC(p *oidctest.Provider) func(*Config) {
	return func(c *Config) {
		c.OIDC = &OIDCConfig{Issuer: p.Issuer, ClientID: p.ClientID, ClientSecret: p.ClientSecret, AdminGroup: adminGroup, Name: "authentik"}
	}
}

func newSSOFixture(t *testing.T, tweak ...func(*Config)) (*fixture, *oidctest.Provider) {
	t.Helper()
	p := oidctest.New(t)
	x := newFixture(t, append([]func(*Config){withOIDC(p)}, tweak...)...)
	p.Now = x.clock.now
	return x, p
}

// sso signs a person in end to end, playing the browser.
func (x *fixture) sso(p *oidctest.Provider, reauth bool, who oidctest.Person, tamper ...oidctest.Tamper) (SSOResult, error) {
	x.t.Helper()
	u, state, err := x.s.StartSSO(ctx, reauth, "settings")
	if err != nil {
		x.t.Fatal(err)
	}
	q, err := p.Authorize(u, who, tamper...)
	if err != nil {
		x.t.Fatal(err)
	}
	if q.Get("state") != state {
		x.t.Fatalf("state %q came back as %q", state, q.Get("state"))
	}
	return x.s.FinishSSO(ctx, q.Get("state"), q.Get("code"))
}

var (
	alice = oidctest.Person{Subject: "uid-alice", Username: "alice", Email: "alice@example.com", Groups: []string{adminGroup, "family"}}
	bob   = oidctest.Person{Subject: "uid-bob", Username: "Bob Smith", Email: "bob@example.com", Groups: []string{"family"}}
)

func TestSSOAdministratorsComeFromTheGroup(t *testing.T) {
	x, p := newSSOFixture(t)
	if need, err := x.s.SetupNeeded(ctx); err != nil || need {
		t.Fatalf("SetupNeeded = %v, %v; want false with a provider", need, err)
	}
	if _, _, err := x.s.Setup(ctx, "admin", "correct horse"); !errors.Is(err, ErrConflict) {
		t.Fatalf("Setup with a provider: %v", err)
	}
	if si := x.s.SignIn(); si.Password || si.SSO != "authentik" || si.AdminGroup != adminGroup || si.RedirectURL != "https://nas.example.com/api/auth/oidc/callback" {
		t.Fatalf("SignIn = %+v", si)
	}

	// The first person in the group to sign in is the first administrator.
	res, err := x.sso(p, false, alice)
	if err != nil {
		t.Fatal(err)
	}
	if res.User.Name != "alice" || !res.User.Admin || !res.User.SSO || res.User.SharePassword || res.Return != "settings" || res.Reauth {
		t.Fatalf("alice = %+v", res)
	}
	if u, err := x.s.Session(ctx, res.Token); err != nil || u.Name != "alice" || !u.Admin {
		t.Fatalf("Session = %+v, %v", u, err)
	}
	if q := p.LastRequest(); q.Get("prompt") != "" || q.Get("max_age") != "" || !strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("authorization request = %v", q)
	}

	// Someone outside the group signs in as a share user, with a name made
	// from their provider user name.
	res, err = x.sso(p, false, bob)
	if err != nil {
		t.Fatal(err)
	}
	if res.User.Name != "bob-smith" || res.User.Admin {
		t.Fatalf("bob = %+v", res.User)
	}
	if u, err := x.s.Session(ctx, res.Token); err != nil || u.Admin {
		t.Fatalf("bob's session = %+v, %v", u, err)
	}

	// Leaving the group takes the role away, live, at the next sign-in.
	first, _ := x.sso(p, false, alice)
	left := alice
	left.Groups = []string{"family"}
	if res, err = x.sso(p, false, left); err != nil || res.User.Admin || res.User.Name != "alice" {
		t.Fatalf("alice after leaving = %+v, %v", res.User, err)
	}
	if u, _ := x.s.Session(ctx, first.Token); u.Admin {
		t.Fatal("an older session kept the administrator role")
	}
	users, _ := x.s.Users(ctx)
	if len(users) != 2 {
		t.Fatalf("users = %+v; signing in again must not add people", users)
	}

	// Sessions from the provider last 12 hours and are not extended.
	x.clock.advance(11 * time.Hour)
	if _, err := x.s.Session(ctx, res.Token); err != nil {
		t.Fatal(err)
	}
	x.clock.advance(2 * time.Hour)
	if _, err := x.s.Session(ctx, res.Token); !errors.Is(err, ErrDenied) {
		t.Fatalf("a 13-hour-old session: %v", err)
	}
}

func TestSSOPasswordsAndRolesAreOff(t *testing.T) {
	x, p := newSSOFixture(t)
	if _, _, err := x.s.Login(ctx, "alice", "whatever1"); !errors.Is(err, ErrDenied) {
		t.Fatalf("password sign-in with a provider: %v", err)
	}
	if _, err := x.s.CreateUser(ctx, "carol", "password1", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a local administrator with a provider: %v", err)
	}
	// Local share-only users are still fine, for devices and services.
	if _, err := x.s.CreateUser(ctx, "scanner", "password1", false); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Authenticate(ctx, "scanner", "password1"); err != nil {
		t.Fatal(err)
	}
	res, err := x.sso(p, false, alice)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.ChangePassword(ctx, res.Token, "whatever1", "whatever2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a password changed with a provider: %v", err)
	}
	yes, no := true, false
	if err := x.s.UpdateUser(ctx, "scanner", UserUpdate{Admin: &yes}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("promote with a provider: %v", err)
	}
	if err := x.s.UpdateUser(ctx, "alice", UserUpdate{Admin: &no}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("demote with a provider: %v", err)
	}
}

func TestSSONamesAndLinks(t *testing.T) {
	x, p := newSSOFixture(t)
	// A local user called carol is not the provider's carol: people are
	// linked on issuer and subject, never on names.
	x.s.CreateUser(ctx, "carol", "password1", false)
	carol := oidctest.Person{Subject: "uid-carol", Username: "carol"}
	res, err := x.sso(p, false, carol)
	if err != nil || res.User.Name != "carol-2" {
		t.Fatalf("carol = %+v, %v", res.User, err)
	}
	// Renamed at the provider, she keeps her account and name here.
	carol.Username = "caroline"
	if res, err = x.sso(p, false, carol); err != nil || res.User.Name != "carol-2" {
		t.Fatalf("renamed carol = %+v, %v", res.User, err)
	}

	for _, c := range []struct {
		who  oidctest.Person
		want string
	}{
		{oidctest.Person{Subject: "s1", Email: "Dana.Lee@example.com"}, "dana.lee"},
		{oidctest.Person{Subject: "s2", Username: "__!!"}, "user"},
		{oidctest.Person{Subject: "s3", Username: strings.Repeat("x", 40)}, strings.Repeat("x", 32)},
		{oidctest.Person{Subject: "s4", Username: strings.Repeat("x", 40)}, strings.Repeat("x", 30) + "-2"},
		{oidctest.Person{Subject: "s5", Username: "ÉMILE ZOLA"}, "mile-zola"},
	} {
		res, err := x.sso(p, false, c.who)
		if err != nil || res.User.Name != c.want {
			t.Errorf("%+v: name %q, %v; want %q", c.who, res.User.Name, err, c.want)
		}
	}
}

func TestSSORejectsBadAnswers(t *testing.T) {
	x, p := newSSOFixture(t)
	for name, tamper := range map[string]oidctest.Tamper{
		"another sign-in's nonce": {Nonce: "not-ours"},
		"another client":          {Audience: "someone-else"},
		"another issuer":          {Issuer: "https://evil.example.com"},
		"expired":                 {Expired: true},
		"forged signature":        {BadSignature: true},
	} {
		if _, err := x.sso(p, false, alice, tamper); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: %v; want ErrDenied", name, err)
		}
	}
	if users, _ := x.s.Users(ctx); len(users) != 0 {
		t.Fatalf("rejected sign-ins added users: %+v", users)
	}

	// States are used once, and only for a while.
	u, state, _ := x.s.StartSSO(ctx, false, "")
	q, _ := p.Authorize(u, alice)
	if _, err := x.s.FinishSSO(ctx, "made-up", q.Get("code")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown state: %v", err)
	}
	if _, err := x.s.FinishSSO(ctx, state, "wrong-code"); !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong code: %v", err)
	}
	if _, err := x.s.FinishSSO(ctx, state, q.Get("code")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("state used twice: %v", err)
	}
	u, state, _ = x.s.StartSSO(ctx, false, "../../evil")
	q, _ = p.Authorize(u, alice)
	x.clock.advance(11 * time.Minute)
	res, err := x.s.FinishSSO(ctx, state, q.Get("code"))
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("a sign-in that took too long: %v", err)
	}
	if res.Return != "" {
		t.Fatalf("return page %q; only plain page names are kept", res.Return)
	}
}

func TestSSOGroupsFromUserInfo(t *testing.T) {
	x, p := newSSOFixture(t)
	who := alice
	who.ProfileInUserInfo = true
	res, err := x.sso(p, false, who)
	if err != nil || res.User.Name != "alice" || !res.User.Admin {
		t.Fatalf("profile from UserInfo = %+v, %v", res.User, err)
	}
	// No groups claim at all: signed in, but nobody is an administrator.
	res, err = x.sso(p, false, oidctest.Person{Subject: "uid-erin", Username: "erin"})
	if err != nil || res.User.Admin {
		t.Fatalf("no groups = %+v, %v", res.User, err)
	}
}

// TestSSOKeySlotsNeedAFreshSignIn: with an identity provider, a key slot
// change asks for a sign-in there in the last few minutes.
func TestSSOKeySlotsNeedAFreshSignIn(t *testing.T) {
	x, p := newSSOFixture(t, withKeeper(t))
	// Signed in through an old session at the provider: not fresh.
	stale := alice
	stale.AuthTime = x.clock.now().Add(-3 * time.Hour)
	res, err := x.sso(p, false, stale)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.AddRecoveryKey(ctx, res.Token, "", ""); !errors.Is(err, ErrReauth) {
		t.Fatalf("stale sign-in: %v", err)
	}
	// Asked to sign in again, the provider must report a new auth_time.
	if _, err := x.sso(p, true, stale); !errors.Is(err, ErrDenied) {
		t.Fatalf("reauth without signing in again: %v", err)
	}
	if q := p.LastRequest(); q.Get("prompt") != "login" || q.Get("max_age") != "0" {
		t.Fatalf("reauth request = %v", q)
	}
	fresh := alice
	fresh.AuthTime = x.clock.now()
	res, err = x.sso(p, true, fresh)
	if err != nil || !res.Reauth {
		t.Fatalf("reauth = %+v, %v", res, err)
	}
	if k, err := x.s.AddRecoveryKey(ctx, res.Token, "", ""); err != nil || k.Key == "" {
		t.Fatalf("AddRecoveryKey = %+v, %v", k, err)
	}
	if _, err := x.s.AddPassphrase(ctx, res.Token, "", "", "a long enough passphrase"); err != nil {
		t.Fatal(err)
	}
	x.clock.advance(6 * time.Minute)
	if _, err := x.s.AddRecoveryKey(ctx, res.Token, "", ""); !errors.Is(err, ErrReauth) {
		t.Fatalf("six minutes later: %v", err)
	}
	// Share users never get it.
	b := bob
	b.AuthTime = x.clock.now()
	res, _ = x.sso(p, false, b)
	if _, err := x.s.AddRecoveryKey(ctx, res.Token, "", ""); !errors.Is(err, ErrDenied) {
		t.Fatalf("share user: %v", err)
	}
}

func TestSharePasswords(t *testing.T) {
	x, p := newSSOFixture(t)
	x.pool(1)
	x.s.CreateVolume(ctx, "docs", "single", 0)
	x.s.CreateVolume(ctx, "photos", "single", 0)
	res, _ := x.sso(p, false, bob)
	name := res.User.Name
	x.s.CreateShare(ctx, ShareRequest{Name: "photos", Volume: "photos", Path: "/", Access: []Access{{User: name, Writable: false}}})
	x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "docs", Path: "/"})

	mine, err := x.s.SharesFor(ctx, name)
	if err != nil || len(mine) != 1 || mine[0].Name != "photos" || mine[0].Volume != "" || len(mine[0].Access) != 1 || mine[0].Access[0].Writable ||
		mine[0].WebDAV != "https://nas.example.com/dav/photos/" {
		t.Fatalf("SharesFor = %+v, %v", mine, err)
	}
	if mine, _ := x.s.SharesFor(ctx, "nobody"); mine == nil || len(mine) != 0 {
		t.Fatalf("SharesFor nobody = %#v; want an empty list", mine)
	}

	// No share password until they make one.
	if err := x.s.Authenticate(ctx, name, ""); err == nil {
		t.Fatal("an empty password opened a share")
	}
	pw, err := x.s.SetSharePassword(ctx, name)
	if err != nil || len(pw) != 23 {
		t.Fatalf("SetSharePassword = %q, %v", pw, err)
	}
	if err := x.s.Authenticate(ctx, name, pw); err != nil {
		t.Fatal(err)
	}
	if users, _ := x.s.Users(ctx); !users[0].SharePassword {
		t.Fatalf("users = %+v", users)
	}
	again, _ := x.s.SetSharePassword(ctx, name)
	if err := x.s.Authenticate(ctx, name, pw); err == nil || again == pw {
		t.Fatal("the old share password still works")
	}
	// The web session does not depend on the share password.
	if _, err := x.s.Session(ctx, res.Token); err != nil {
		t.Fatal(err)
	}
	x.s.CreateUser(ctx, "scanner", "password1", false)
	if _, err := x.s.SetSharePassword(ctx, "scanner"); !errors.Is(err, ErrConflict) {
		t.Fatalf("local user: %v", err)
	}
	if _, err := x.s.SetSharePassword(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
}

func TestLoginLinks(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.s.CreateUser(ctx, "alice", "password1", false)
	if _, err := CreateLoginLink(ctx, LinkTarget{DataDir: x.cfg.DataDir}, "alice"); err == nil || !strings.Contains(err.Error(), "administrators: admin") {
		t.Fatalf("link for a share user: %v", err)
	}
	if _, err := CreateLoginLink(ctx, LinkTarget{DataDir: x.cfg.DataDir}, "ghost"); err == nil {
		t.Fatal("link for nobody")
	}
	if _, err := CreateLoginLink(ctx, LinkTarget{DataDir: filepath.Join(x.cfg.DataDir, "missing")}, "admin"); err == nil {
		t.Fatal("link without a node")
	}
	if _, err := os.Stat(filepath.Join(x.cfg.DataDir, "missing", "system.db")); err == nil {
		t.Fatal("making a link created a database")
	}

	link, err := CreateLoginLink(ctx, LinkTarget{DataDir: x.cfg.DataDir}, "ADMIN")
	if err != nil {
		t.Fatal(err)
	}
	tok, u, err := x.s.UseLoginLink(ctx, link)
	if err != nil || u.Name != "admin" {
		t.Fatalf("UseLoginLink = %+v, %v", u, err)
	}
	if _, err := x.s.Session(ctx, tok); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.UseLoginLink(ctx, link); !errors.Is(err, ErrDenied) {
		t.Fatalf("link used twice: %v", err)
	}
	link, _ = CreateLoginLink(ctx, LinkTarget{DataDir: x.cfg.DataDir}, "admin")
	x.clock.advance(11 * time.Minute)
	if _, _, err := x.s.UseLoginLink(ctx, link); !errors.Is(err, ErrDenied) {
		t.Fatalf("expired link: %v", err)
	}
}

func TestSSOLoginLinkWhenTheProviderIsDown(t *testing.T) {
	x, p := newSSOFixture(t, withKeeper(t))
	x.sso(p, false, alice)
	p.Close() // the provider goes away
	if _, _, err := x.s.StartSSO(ctx, false, ""); err != nil && !errors.Is(err, ErrUnavailable) {
		t.Fatalf("StartSSO with the provider down: %v", err)
	}
	link, err := CreateLoginLink(ctx, LinkTarget{DataDir: x.cfg.DataDir}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := x.s.UseLoginLink(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	// The link is proof enough to add a recovery key, briefly.
	if _, err := x.s.AddRecoveryKey(ctx, tok, "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestSSOStartsWithoutTheProvider(t *testing.T) {
	p := oidctest.New(t)
	p.Close()
	x := newFixture(t, withOIDC(p))
	if _, _, err := x.s.StartSSO(ctx, false, ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("StartSSO = %v; want ErrUnavailable", err)
	}
}

func TestSSOConfigChecks(t *testing.T) {
	p := oidctest.New(t)
	for name, tweak := range map[string]func(*Config){
		"no admin group": func(c *Config) { c.OIDC.AdminGroup = "" },
		"no client":      func(c *Config) { c.OIDC.ClientID = "" },
		"no public URL":  func(c *Config) { c.PublicURL = "" },
	} {
		cfg := testConfig(t, vfstest.Keys(t), t.TempDir(), &clock{t: time.Now()})
		withOIDC(p)(&cfg)
		tweak(&cfg)
		if s, err := Open(ctx, cfg); err == nil {
			s.Close()
			t.Errorf("%s: Open succeeded", name)
		}
	}
}

func TestSwitchingSignInEndsSessions(t *testing.T) {
	x := newFixture(t)
	tok := x.admin()
	p := oidctest.New(t)
	withOIDC(p)(&x.cfg)
	x.reopen()
	if _, err := x.s.Session(ctx, tok); !errors.Is(err, ErrDenied) {
		t.Fatalf("a password session survived turning the provider on: %v", err)
	}
	p.Now = x.clock.now
	res, err := x.sso(p, false, alice)
	if err != nil {
		t.Fatal(err)
	}
	x.cfg.OIDC = nil
	x.reopen()
	if _, err := x.s.Session(ctx, res.Token); !errors.Is(err, ErrDenied) {
		t.Fatalf("a provider session survived turning it off: %v", err)
	}
}

func TestSSOImportKeepsLinks(t *testing.T) {
	ring := vfstest.Keys(t)
	c := &clock{t: time.Now().UTC()}
	p := oidctest.New(t)
	p.Now = c.now
	cfg := testConfig(t, ring, t.TempDir(), c)
	withOIDC(p)(&cfg)
	a := &fixture{t: t, cfg: cfg, clock: c}
	var err error
	if a.s, err = Open(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	a.sso(p, false, alice)
	dir := t.TempDir()
	a.s.AddAccount(ctx, AccountRequest{Name: "d1", Provider: "folder", Settings: map[string]string{"path": dir}})
	if err := a.s.CreatePool(ctx, "family", []string{"d1"}); err != nil {
		t.Fatal(err)
	}
	if err := a.s.Close(); err != nil {
		t.Fatal(err)
	}

	cfg2 := testConfig(t, ring, t.TempDir(), c)
	withOIDC(p)(&cfg2)
	b := &fixture{t: t, cfg: cfg2, clock: c}
	if b.s, err = Open(ctx, cfg2); err != nil {
		t.Fatal(err)
	}
	defer b.s.Close()
	b.s.AddAccount(ctx, AccountRequest{Name: "d1", Provider: "folder", Settings: map[string]string{"path": dir}})
	if rep, err := b.s.ImportPool(ctx, "", []string{"d1"}, ""); err != nil || rep.Users != 1 {
		t.Fatalf("import = %+v, %v", rep, err)
	}
	res, err := b.sso(p, false, alice)
	if err != nil || res.User.Name != "alice" || !res.User.Admin {
		t.Fatalf("alice after import = %+v, %v; want her imported account", res.User, err)
	}
	if users, _ := b.s.Users(ctx); len(users) != 1 {
		t.Fatalf("users = %+v", users)
	}
}

// The sign-in page shows why the provider could not be used, as one plain
// line: not the error page authentik sends for an unknown application,
// and not the error's kinds in front of it.
func TestSSOSaysPlainlyWhyTheProviderFailed(t *testing.T) {
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/application/o/wrong-slug/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "\n\n<!DOCTYPE html>\n<html><head><title>TritonNET</title></head>\n<body><h1>Not Found</h1></body></html>\n")
	})
	mux.HandleFunc("/application/o/restarting/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream connect error", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/application/o/tritondrive/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"issuer": %q}`, srv.URL+"/application/o/tritondrive")
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	gone := httptest.NewServer(mux)
	gone.Close()

	for name, c := range map[string]struct{ issuer, want string }{
		"unknown application": {srv.URL + "/application/o/wrong-slug/",
			"Couldn't read authentik's sign-in settings at " + srv.URL + "/application/o/wrong-slug/: it answered 404 Not Found. " +
				"Check the issuer address: copy it exactly, including any trailing slash."},
		"provider down": {srv.URL + "/application/o/restarting/",
			"Couldn't read authentik's sign-in settings at " + srv.URL + "/application/o/restarting/: it answered 503 Service Unavailable."},
		"issuer not as stated": {srv.URL + "/application/o/tritondrive/",
			"authentik calls itself " + srv.URL + "/application/o/tritondrive, not " + srv.URL + "/application/o/tritondrive/. " +
				"Set the issuer address to exactly what it calls itself."},
		"unreachable": {gone.URL + "/application/o/tritondrive/",
			"Couldn't read authentik's sign-in settings at " + gone.URL + "/application/o/tritondrive/: "},
	} {
		t.Run(name, func(t *testing.T) {
			x := newFixture(t, func(cfg *Config) {
				cfg.OIDC = &OIDCConfig{Issuer: c.issuer, ClientID: "tritondrive", ClientSecret: "secret", AdminGroup: adminGroup, Name: "authentik"}
			})
			_, _, err := x.s.StartSSO(ctx, false, "")
			if !errors.Is(err, ErrUnavailable) || !errors.Is(err, auth.ErrProvider) {
				t.Fatalf("StartSSO = %v; want ErrUnavailable and auth.ErrProvider", err)
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, c.want) || strings.ContainsAny(msg, "<\n") || (name != "unreachable" && msg != c.want) {
				t.Errorf("StartSSO said %q; want one plain line: %q", msg, c.want)
			}
		})
	}
}
