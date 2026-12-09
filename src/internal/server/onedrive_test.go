package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// fakeMicrosoft serves Microsoft's token endpoint and as much of Graph as
// a OneDrive pool member uses: the app folder's subfolders, small uploads,
// downloads by redirect, listings and permanent deletes. Refresh tokens
// are replaced on every use, and the old ones go on working, as Microsoft's
// do, until retired; access tokens last lifetime seconds, an hour unless a
// test shortens it. The code "good-code" signs in as email.
type fakeMicrosoft struct {
	srv *httptest.Server

	mu       sync.Mutex
	email    string
	secret   string
	issued   []string // refresh tokens, oldest first
	lifetime int
	retired  map[string]bool
	access   map[string]bool
	files    map[string][]byte // "folder/name"
	dirs     map[string]bool
	signIns  int
}

func newFakeMicrosoft(t *testing.T) *fakeMicrosoft {
	m := &fakeMicrosoft{email: "Person@Outlook.example", secret: "secret", access: map[string]bool{}, retired: map[string]bool{}, lifetime: 3600,
		files: map[string][]byte{}, dirs: map[string]bool{}}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *fakeMicrosoft) endpoints() CloudEndpoints {
	return CloudEndpoints{AuthURL: "https://login.example/consumers/oauth2/v2.0/authorize", TokenURL: m.srv.URL + "/token", APIBase: m.srv.URL}
}

// works reports whether a refresh token still works.
func (m *fakeMicrosoft) works(rt string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.issued, rt) && !m.retired[rt]
}

// keepNewest retires every refresh token but the newest n, as 90 days
// unused would.
func (m *fakeMicrosoft) keepNewest(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rt := range m.issued[:max(0, len(m.issued)-n)] {
		m.retired[rt] = true
	}
}

func (m *fakeMicrosoft) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	fail := func(status int, code string) {
		reply(status, map[string]any{"error": map[string]string{"code": code, "message": code}})
	}
	p := r.URL.Path
	switch {
	case p == "/token":
		r.ParseForm()
		if r.Form.Get("client_secret") != m.secret {
			reply(401, map[string]string{"error": "invalid_client", "error_description": "AADSTS7000222: The provided client secret keys are expired."})
			return
		}
		rt := r.Form.Get("refresh_token")
		switch {
		case r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") == "good-code":
			m.signIns++
		case r.Form.Get("grant_type") == "refresh_token" && slices.Contains(m.issued, rt) && !m.retired[rt]:
		default:
			reply(400, map[string]string{"error": "invalid_grant"})
			return
		}
		n := len(m.issued) + 1
		at, rt := fmt.Sprintf("at-%d", n), fmt.Sprintf("rt-%d", n)
		m.issued = append(m.issued, rt)
		m.access[at] = true
		reply(200, map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": m.lifetime, "refresh_token": rt})
		return
	case strings.HasPrefix(p, "/dl/"):
		data, ok := m.files[strings.TrimPrefix(p, "/dl/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if rg := r.Header.Get("Range"); rg != "" {
			a, b, _ := strings.Cut(strings.TrimPrefix(rg, "bytes="), "-")
			start, _ := strconv.Atoi(a)
			end := len(data) - 1
			if b != "" {
				end, _ = strconv.Atoi(b)
			}
			if start >= len(data) {
				w.WriteHeader(416)
				return
			}
			end = min(end, len(data)-1)
			w.WriteHeader(206)
			w.Write(data[start : end+1])
			return
		}
		w.Write(data)
		return
	case !m.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]:
		fail(401, "InvalidAuthenticationToken")
		return
	}
	const app = "/v1.0/me/drive/special/approot"
	used := int64(0)
	for _, d := range m.files {
		used += int64(len(d))
	}
	switch {
	case p == "/v1.0/me":
		reply(200, map[string]any{"userPrincipalName": m.email})
	case p == "/v1.0/me/drive":
		reply(200, map[string]any{"quota": map[string]any{"total": 5 << 30, "used": used, "remaining": 5<<30 - used, "deleted": 0}})
	case p == app:
		reply(200, map[string]any{"id": "approot"})
	case p == app+"/children" && r.Method == http.MethodPost:
		var in struct{ Name string }
		json.NewDecoder(r.Body).Decode(&in)
		if m.dirs[in.Name] {
			fail(409, "nameAlreadyExists")
			return
		}
		m.dirs[in.Name] = true
		reply(201, map[string]any{"name": in.Name, "folder": map[string]any{}})
	case strings.HasPrefix(p, app+":/"):
		path, suffix, _ := strings.Cut(strings.TrimPrefix(p, app+":/"), ":")
		folder, name, isFile := strings.Cut(path, "/")
		switch {
		case !isFile && suffix == "/children":
			if !m.dirs[folder] {
				fail(404, "itemNotFound")
				return
			}
			var value []map[string]any
			var keys []string
			for k := range m.files {
				if strings.HasPrefix(k, folder+"/") {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			for _, k := range keys {
				value = append(value, map[string]any{"name": strings.TrimPrefix(k, folder+"/"), "size": len(m.files[k])})
			}
			reply(200, map[string]any{"value": value})
		case suffix == "" && r.Method == http.MethodGet:
			data, ok := m.files[path]
			if !ok {
				fail(404, "itemNotFound")
				return
			}
			reply(200, map[string]any{"id": folder + "-" + name, "name": name, "size": len(data)})
		case suffix == "/content" && r.Method == http.MethodGet:
			if _, ok := m.files[path]; !ok {
				fail(404, "itemNotFound")
				return
			}
			w.Header().Set("Location", m.srv.URL+"/dl/"+path)
			w.WriteHeader(302)
		case suffix == "/content" && r.Method == http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			if !m.dirs[folder] {
				fail(404, "itemNotFound")
				return
			}
			m.files[path] = data
			reply(201, map[string]any{"id": folder + "-" + name, "name": name, "size": len(data)})
		default:
			fail(400, "invalidRequest")
		}
	case strings.HasPrefix(p, "/v1.0/me/drive/items/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(p, "/v1.0/me/drive/items/"), "/")
		folder, name, _ := strings.Cut(id, "-")
		delete(m.files, folder+"/"+name)
		w.WriteHeader(204)
	default:
		fail(404, "itemNotFound")
	}
}

// signInOneDrive adds a OneDrive account named name, as the web app does.
func signInOneDrive(t *testing.T, s *Server, name string) Account {
	t.Helper()
	u, err := s.StartMicrosoft(ctx, "admin", name, 0)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(u)
	a, again, err := s.FinishMicrosoft(ctx, "admin", parsed.Query().Get("state"), "good-code")
	if err != nil || again {
		t.Fatalf("adding %s: again %v, %v", name, again, err)
	}
	return a
}

// oneDrivePool is a pool of a OneDrive account, od1, and two disks, with a
// parity volume v. Its access tokens last lifetime seconds.
func oneDrivePool(t *testing.T, lifetime int) (*fixture, *fakeMicrosoft) {
	t.Helper()
	m := newFakeMicrosoft(t)
	m.lifetime = lifetime
	x := newFixture(t, func(c *Config) { c.Microsoft = m.endpoints() })
	x.admin()
	if err := x.s.SetMicrosoft(ctx, "app-id", "secret", x.clock.now().Add(365*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	signInOneDrive(t, x.s, "od1")
	x.folder("disk1")
	x.folder("disk2")
	if err := x.s.CreatePool(ctx, "home", []string{"od1", "disk1", "disk2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "v", "parity", 0); err != nil {
		t.Fatal(err)
	}
	return x, m
}

// poolUses has the pool ask its accounts how full they are, as its usage
// refresh does every few minutes.
func poolUses(x *fixture) {
	if st := x.s.store.current(); st != nil {
		st.Redundancy.RefreshUsage(ctx)
	}
}

// TestMicrosoftSignIn (ADR-0053): the Microsoft app is configured with
// when its secret expires; a OneDrive account is added by signing in, its
// failure domain its address; a Google sign-in can't finish as Microsoft's;
// and signing in again must be as the same account.
func TestMicrosoftSignIn(t *testing.T) {
	m := newFakeMicrosoft(t)
	g := newFakeGoogle(t)
	x := newFixture(t, func(c *Config) { c.Microsoft, c.Google = m.endpoints(), g.endpoints() })
	s := x.s
	x.admin()
	if _, err := s.StartMicrosoft(ctx, "admin", "od1", 0); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "Microsoft app") {
		t.Fatalf("start before configuring the app: %v", err)
	}
	later := x.clock.now().Add(300 * 24 * time.Hour)
	for name, call := range map[string]func() error{
		"no secret":      func() error { return s.SetMicrosoft(ctx, "app-id", " ", later) },
		"no expiry":      func() error { return s.SetMicrosoft(ctx, "app-id", "secret", time.Time{}) },
		"expired secret": func() error { return s.SetMicrosoft(ctx, "app-id", "secret", x.clock.now().Add(-time.Hour)) },
	} {
		if err := call(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.SetMicrosoft(ctx, "app-id", "secret", later); err != nil {
		t.Fatal(err)
	}
	ms, err := s.Microsoft(ctx)
	if err != nil || !ms.Configured || ms.ClientID != "app-id" || ms.Expires == nil || !ms.Expires.Equal(later.UTC()) ||
		ms.RedirectURL != "https://nas.example.com/api/oauth/microsoft/callback" {
		t.Fatalf("Microsoft = %+v, %v", ms, err)
	}

	u, err := s.StartMicrosoft(ctx, "admin", "od1", 0)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(u)
	q := parsed.Query()
	if parsed.Host != "login.example" || q.Get("client_id") != "app-id" || q.Get("prompt") != "select_account" ||
		q.Get("redirect_uri") != "https://nas.example.com/api/oauth/microsoft/callback" {
		t.Fatalf("sign-in address %s", u)
	}
	// The state of a Google sign-in is refused, and used up.
	s.SetGoogle(ctx, "gid", "gsecret")
	gu, _ := s.StartGoogle(ctx, "admin", "gd1", 1<<30)
	gp, _ := url.Parse(gu)
	if _, _, err := s.FinishMicrosoft(ctx, "admin", gp.Query().Get("state"), "good-code"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a Google sign-in finished as Microsoft's: %v", err)
	}
	a, again, err := s.FinishMicrosoft(ctx, "admin", q.Get("state"), "good-code")
	if err != nil || again || a.Provider != "onedrive" || a.Domain != "microsoft/person@outlook.example" || a.Total != 5<<30 || a.NeedsSize {
		t.Fatalf("added %+v again %v, %v", a, again, err)
	}
	if got := settingOf(t, s, "od1", "client_secret"); got != "secret" {
		t.Fatalf("the account keeps the secret %q", got)
	}

	// Signing in again suggests the account's address, and must be it.
	if _, err := s.StartGoogleAgain(ctx, "admin", "od1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a OneDrive account signed in again through Google: %v", err)
	}
	u, err = s.StartMicrosoftAgain(ctx, "admin", "od1")
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ = url.Parse(u)
	if hint := parsed.Query().Get("login_hint"); hint != "person@outlook.example" {
		t.Fatalf("signing in again suggests %q", hint)
	}
	m.mu.Lock()
	m.email = "someone@else.example"
	m.mu.Unlock()
	if _, again, err := s.FinishMicrosoft(ctx, "admin", parsed.Query().Get("state"), "good-code"); !again || !errors.Is(err, ErrInvalid) ||
		!strings.Contains(err.Error(), "the OneDrive of person@outlook.example") {
		t.Fatalf("signed in again as another account: again %v, %v", again, err)
	}
	m.mu.Lock()
	m.email = "PERSON@outlook.example"
	m.mu.Unlock()
	u, _ = s.StartMicrosoftAgain(ctx, "admin", "od1")
	parsed, _ = url.Parse(u)
	if a, again, err := s.FinishMicrosoft(ctx, "admin", parsed.Query().Get("state"), "good-code"); err != nil || !again || a.Name != "od1" {
		t.Fatalf("signed in again: %+v again %v, %v", a, again, err)
	}
}

// TestOneDriveTokensKeptThroughARestart (ADR-0053): Microsoft replaces a
// refresh token each time it is used, and an old one lapses after 90 days
// unused: the pool keeps each new one, so after a restart, with every
// older one lapsed, the account still works.
func TestOneDriveTokensKeptThroughARestart(t *testing.T) {
	x, m := oneDrivePool(t, 3600)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		rt := settingOf(t, x.s, "od1", "refresh_token")
		if rt != "rt-1" && m.works(rt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the pool's first requests the account keeps %q; tokens issued %d", rt, len(m.issued))
		}
	}
	if err := x.s.Close(); err != nil {
		t.Fatal(err)
	}
	m.keepNewest(2) // the last, or the one before if its save was cut short
	s, err := Open(ctx, x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	x.s = s
	t.Cleanup(func() { s.Close() })
	a, err := x.s.RefreshAccount(ctx, "od1")
	if err != nil || a.Error != "" || a.Problem != nil {
		t.Fatalf("after a restart: %+v, %v", a, err)
	}
}

// TestSaveSettingsKeepsNewerCredentials: a driver opened with settings
// since replaced does not overwrite them.
func TestSaveSettingsKeepsNewerCredentials(t *testing.T) {
	x, _ := oneDrivePool(t, 3600)
	save := x.s.saveSettings("od1")
	if err := save(ctx, map[string]string{"refresh_token": "an-older-one"}, map[string]string{"refresh_token": "stale"}); err != nil {
		t.Fatal(err)
	}
	if got := settingOf(t, x.s, "od1", "refresh_token"); got == "stale" {
		t.Fatal("a driver with older settings overwrote the account's")
	}
	if err := x.s.saveSettings("ghost")(ctx, nil, map[string]string{"refresh_token": "x"}); err != nil {
		t.Fatalf("an account removed meanwhile: %v", err)
	}
}

// TestMicrosoftSecretReplaced (ADR-0053): when Microsoft refuses the app's
// secret, the alert says to enter a new one in Settings; entered, every
// OneDrive account of the app gets it and works again, with no new sign-in.
func TestMicrosoftSecretReplaced(t *testing.T) {
	x, m := oneDrivePool(t, 11) // an access token lasts a second, past oauth2's 10 s margin
	h := newAlertHook(t)
	x.hookTo(h, "/phone", true)
	m.mu.Lock()
	m.secret = "new-secret"
	m.mu.Unlock()
	time.Sleep(1500 * time.Millisecond) // the access token expires
	poolUses(x)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ps, err := x.s.PoolStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(ps.Accounts, func(a Account) bool { return a.Name == "od1" })
		if i >= 0 && ps.Accounts[i].Problem != nil && ps.Accounts[i].Problem.Kind == "refused" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("od1 is not refused: %+v", ps.Accounts)
		}
	}
	x.alertsGot(h, map[string][]string{"/phone": {"Account od1 refuses its sign-in"}})
	if m := h.last("/phone"); !strings.HasPrefix(m.Text, "Microsoft refuses the app's client secret") || !strings.Contains(m.Text, "under OneDrive sign-in") {
		t.Errorf("refused: %q", m.Text)
	}
	if err := x.s.SetMicrosoft(ctx, "app-id", "new-secret", x.clock.now().Add(700*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := settingOf(t, x.s, "od1", "client_secret"); got != "new-secret" {
		t.Fatalf("od1 keeps the secret %q", got)
	}
	// Checked with it at once: the error the refusal left is gone.
	if a, err := x.s.Account(ctx, "od1"); err != nil || a.Error != "" || a.Checked == nil {
		t.Errorf("od1 after the new secret: %+v, %v", a, err)
	}
	h.await(t, "/phone", "Fixed: Account od1 works again")
	if m.signIns != 1 {
		t.Fatalf("%d sign-ins; want only the first", m.signIns)
	}
}

// TestMicrosoftSecretExpiryAlert (ADR-0053): two weeks before the app's
// secret expires an alert says when. Once it has, the accounts' refusals
// say so; a node that finds it expired says that at once.
func TestMicrosoftSecretExpiryAlert(t *testing.T) {
	x, m := oneDrivePool(t, 3600)
	h := newAlertHook(t)
	x.hookTo(h, "/all", false)
	expires := func(in time.Duration) time.Time {
		t.Helper()
		at := x.clock.now().Add(in).UTC()
		if err := x.s.setClient(ctx, microsoftSignIn, oauthClient{ID: "app-id", Secret: "secret", Expires: at}); err != nil {
			t.Fatal(err)
		}
		return at
	}
	expires(20 * 24 * time.Hour)
	x.alertsGot(h, map[string][]string{"/all": nil})
	at := expires(13 * 24 * time.Hour)
	x.alertsGot(h, map[string][]string{"/all": {"The Microsoft app's secret expires on " + at.Format("2 January 2006")}})
	if msg := h.last("/all"); msg.Urgent || msg.Link != "https://nas.example.com/#/settings" || !strings.Contains(msg.Text, "Microsoft Entra") {
		t.Errorf("expiring: %+v", msg)
	}
	expires(-time.Hour)
	x.alertsGot(h, map[string][]string{"/all": nil})
	err := x.s.update(ctx, func(tx systemstore.Tx) error { // as a node that finds it expired
		st, err := loadAlertState(tx)
		if err != nil {
			return err
		}
		delete(st.Problems, "microsoft-secret")
		return saveAlertState(tx, st)
	})
	if err != nil {
		t.Fatal(err)
	}
	x.alertsGot(h, map[string][]string{"/all": {"The Microsoft app's secret has expired"}})
	if msg := h.last("/all"); !msg.Urgent {
		t.Errorf("expired: %+v", msg)
	}
	m.mu.Lock()
	m.secret = "secret2"
	m.mu.Unlock()
	if err := x.s.SetMicrosoft(ctx, "app-id", "secret2", x.clock.now().Add(365*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	x.alertsGot(h, map[string][]string{"/all": {"Fixed: The Microsoft app has a new secret"}})
}
