package cloudsim

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// MicrosoftNames are the host names cloudsim answers for as Microsoft:
// sign-in and tokens, Graph, and the addresses Graph hands out for upload
// sessions and downloads. The bench points them at cloudsim.
var MicrosoftNames = []string{"login.microsoftonline.com", "graph.microsoft.com", "api.onedrive.com", "my.microsoftpersonalcontent.com"}

// microsoft is Microsoft's side of OneDrive accounts: one app, registered
// for personal accounts, with a client secret that can expire; sign-in
// with authorization codes; refresh tokens replaced at each use, the old
// ones lasting until they lapse; access tokens that expire; upload
// sessions and download addresses.
type microsoft struct {
	s        *Sim
	clientID string
	base     string // where Microsoft's URLs point; "" for Microsoft's own

	mu            sync.Mutex
	secret        string
	secretExpires time.Time
	expired       map[string]bool // secrets that expired: refused as expired
	refresh       map[string]refreshGrant
	lapsed        map[*account]time.Time // refresh tokens issued before lapse
	tokens        map[string]token
	codes         map[string]grant
	uploads       map[string]*upload
	downloads     map[string]token // a download address's account; its file in id
	ids           map[string]string
	issued        int
}

// refreshGrant is a refresh token: whose, and when it was issued.
type refreshGrant struct {
	a      *account
	issued time.Time
}

// secretLife is how long a client secret lasts: Microsoft's longest.
const secretLife = 2 * 365 * 24 * time.Hour

func newMicrosoft(s *Sim) *microsoft {
	h := derive("microsoft", "client-id")
	m := &microsoft{
		s:        s,
		clientID: h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32],
		secret:   "SiM8Q~" + derive("microsoft", "client-secret")[:34], secretExpires: time.Now().Add(secretLife),
		expired: map[string]bool{}, refresh: map[string]refreshGrant{}, lapsed: map[*account]time.Time{},
		tokens: map[string]token{}, codes: map[string]grant{},
		uploads: map[string]*upload{}, downloads: map[string]token{}, ids: map[string]string{},
	}
	now := time.Now()
	for _, a := range s.accounts {
		if a.Kind == KindOneDrive {
			m.refresh[a.RefreshToken] = refreshGrant{a, now}
			a.refreshIssued = now
		}
	}
	return m
}

// MicrosoftClient is the app TritonDrive signs in to OneDrive accounts
// with, and where Microsoft's endpoints are.
type MicrosoftClient struct {
	ClientID      string    `json:"client_id"`
	ClientSecret  string    `json:"client_secret"`
	SecretExpires time.Time `json:"secret_expires"`
	AuthURL       string    `json:"auth_url"`
	TokenURL      string    `json:"token_url"`
	APIBase       string    `json:"api_base"`
	Accounts      []string  `json:"accounts"` // the OneDrive accounts' addresses, to sign in as
}

// SetMicrosoftBase points Microsoft's URLs -- those the control API
// reports, and those Graph hands out -- at base instead of Microsoft's own
// host names: for tests that serve Microsoft on a port of their own.
func (s *Sim) SetMicrosoftBase(base string) { s.microsoft.base = strings.TrimRight(base, "/") }

func (m *microsoft) at(host string) string {
	if m.base != "" {
		return m.base
	}
	return "https://" + host
}

func (m *microsoft) graphBase() string  { return m.at("graph.microsoft.com") }
func (m *microsoft) uploadBase() string { return m.at("api.onedrive.com") }

// Microsoft reports the app.
func (s *Sim) Microsoft() MicrosoftClient {
	m := s.microsoft
	m.mu.Lock()
	c := MicrosoftClient{ClientID: m.clientID, ClientSecret: m.secret, SecretExpires: m.secretExpires.UTC().Truncate(time.Second),
		AuthURL:  m.at("login.microsoftonline.com") + "/consumers/oauth2/v2.0/authorize",
		TokenURL: m.at("login.microsoftonline.com") + "/consumers/oauth2/v2.0/token",
		APIBase:  m.graphBase(), Accounts: []string{}}
	m.mu.Unlock()
	for _, a := range s.accounts {
		if a.Kind == KindOneDrive {
			c.Accounts = append(c.Accounts, a.Email)
		}
	}
	return c
}

// newSecret ends the app's client secret, as when it expires, and gives the
// app a new one, as its administrator adds in Microsoft Entra. The old one
// is refused from then on, as expired.
func (s *Sim) newSecret() MicrosoftClient {
	m := s.microsoft
	m.mu.Lock()
	m.expired[m.secret] = true
	m.secret = "SiM8Q~" + random(17)
	m.secretExpires = time.Now().Add(secretLife)
	m.mu.Unlock()
	return s.Microsoft()
}

// MicrosoftHandler serves Microsoft, whatever host name a request is for:
// sign-in, the token endpoint, Graph, upload sessions and downloads. Graph,
// upload and download requests pass the fault layer; token requests only
// their account's state -- an outage -- and latency.
func (s *Sim) MicrosoftHandler() http.Handler {
	m := s.microsoft
	mux := http.NewServeMux()
	mux.HandleFunc("GET /consumers/oauth2/v2.0/authorize", m.authorize)
	mux.Handle("POST /consumers/oauth2/v2.0/token", m.tokenGate(http.HandlerFunc(m.token)))
	mux.Handle("/v1.0/", s.faults(graphFace{}, m.who, graphWrite, http.HandlerFunc(m.graph)))
	mux.Handle("/rup/", s.faults(graphFace{}, m.who, graphWrite, http.HandlerFunc(m.piece)))
	mux.Handle("GET /dl/", s.faults(graphFace{}, m.who, graphWrite, http.HandlerFunc(m.download)))
	return mux
}

// CloudsHandler serves Google and Microsoft together, whatever host name a
// request is for: their paths do not overlap.
func (s *Sim) CloudsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", s.GoogleHandler())
	ms := s.MicrosoftHandler()
	for _, p := range []string{"/consumers/", "/v1.0/", "/rup/", "/dl/"} {
		mux.Handle(p, ms)
	}
	return mux
}

// who finds a Microsoft request's account: by its upload session or
// download address, which need no token, or its access token.
func (m *microsoft) who(r *http.Request) *account {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case strings.HasPrefix(r.URL.Path, "/rup/"):
		if u := m.uploads[strings.TrimPrefix(r.URL.Path, "/rup/")]; u != nil {
			return u.a
		}
		return nil
	case strings.HasPrefix(r.URL.Path, "/dl/"):
		if d, ok := m.downloads[strings.TrimPrefix(r.URL.Path, "/dl/")]; ok && time.Now().Before(d.expires) {
			return d.a
		}
		return nil
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	t, ok := m.tokens[bearer]
	if !ok || time.Now().After(t.expires) {
		return nil
	}
	return t.a
}

// issue makes an access token and a new refresh token for an account.
func (m *microsoft) issue(a *account) (access, refresh string, life time.Duration) {
	life = time.Duration(a.TokenLifetime)
	if life <= 0 {
		life = time.Hour
	}
	access, refresh = "EwB4A8l6"+random(24), "M.C5"+random(28)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.issued++; m.issued%256 == 0 {
		for k, t := range m.tokens {
			if now.After(t.expires) {
				delete(m.tokens, k)
			}
		}
		for k, d := range m.downloads {
			if now.After(d.expires) {
				delete(m.downloads, k)
				delete(m.ids, k)
			}
		}
	}
	m.tokens[access] = token{a: a, expires: now.Add(life)}
	m.refresh[refresh] = refreshGrant{a, now}
	a.mu.Lock()
	a.refreshIssued = now
	a.mu.Unlock()
	return access, refresh, life
}

// revoke removes the app's access to an account, as its user does at
// account.live.com: its refresh and access tokens stop working for good.
// Only signing in again gives it new ones.
func (m *microsoft) revoke(a *account) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, g := range m.refresh {
		if g.a == a {
			delete(m.refresh, k)
		}
	}
	for k, t := range m.tokens {
		if t.a == a {
			delete(m.tokens, k)
		}
	}
	a.mu.Lock()
	a.revoked = true
	a.mu.Unlock()
}

// lapse makes an account's refresh tokens issued before a time lapse, as
// Microsoft's do 90 days after they are issued.
func (m *microsoft) lapse(a *account, before time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if before.After(m.lapsed[a]) {
		m.lapsed[a] = before
	}
}

func (m *microsoft) downloadURL(a *account, id string) string {
	tok := random(24)
	m.mu.Lock()
	m.downloads[tok] = token{a: a, expires: time.Now().Add(time.Hour)}
	m.ids[tok] = id
	m.mu.Unlock()
	return m.at("my.microsoftpersonalcontent.com") + "/dl/" + tok
}

// downloading is a download address's account and file: nil once it has
// expired.
func (m *microsoft) downloading(tok string) (*account, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.downloads[tok]
	if !ok || time.Now().After(d.expires) {
		return nil, ""
	}
	return d.a, m.ids[tok]
}

// uploadLife is how long an upload session lasts unused.
const uploadLife = 24 * time.Hour

func (m *microsoft) startUpload(a *account, path string) (string, time.Time) {
	sid := random(24)
	now := time.Now()
	u := &upload{a: a, path: path, expires: now.Add(uploadLife), total: -1}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, old := range m.uploads {
		if now.After(old.expires) {
			old.mu.Lock()
			if old.tmp != "" {
				os.Remove(old.tmp)
			}
			old.mu.Unlock()
			delete(m.uploads, k)
		}
	}
	m.uploads[sid] = u
	return sid, u.expires
}

func (m *microsoft) uploading(sid string) *upload {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uploads[sid]
}

func (m *microsoft) endUpload(sid string) {
	m.mu.Lock()
	delete(m.uploads, sid)
	m.mu.Unlock()
}

// ---- Sign-in ------------------------------------------------------------------

var msChooser = template.Must(template.New("").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>Sign in to your account - cloudsim Microsoft</title>
<style>body{font:16px system-ui,sans-serif;max-width:28rem;margin:4rem auto;padding:0 1rem}a{display:block;padding:.75rem;border:1px solid #ccc;border-radius:.5rem;margin:.5rem 0;text-decoration:none}</style>
</head><body><h1>Pick an account</h1><p>to continue to the app. cloudsim signs in without a password.</p>
{{range .Accounts}}<a href="{{.URL}}">{{.Email}}</a>{{end}}
<p><a href="{{.Cancel}}">Cancel</a></p></body></html>`))

// authorize is Microsoft's sign-in for personal accounts: with login_hint
// naming a OneDrive account it consents at once and redirects back with a
// code; without, it shows the accounts to pick from. Signing in again
// consents again: an account whose access was removed gets it back.
func (m *microsoft) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != m.clientID {
		http.Error(w, "AADSTS700016: Application with identifier '"+q.Get("client_id")+"' was not found.", http.StatusBadRequest)
		return
	}
	redirect, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || redirect.Scheme != "http" && redirect.Scheme != "https" || redirect.Host == "" {
		http.Error(w, "AADSTS50011: The redirect URI does not match the redirect URIs configured for the application.", http.StatusBadRequest)
		return
	}
	back := func(params url.Values) {
		u := *redirect
		v := u.Query()
		for k, vs := range params {
			v[k] = vs
		}
		if st := q.Get("state"); st != "" {
			v.Set("state", st)
		}
		u.RawQuery = v.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	}
	if q.Get("response_type") != "code" {
		back(url.Values{"error": {"unsupported_response_type"}, "error_description": {"AADSTS70005: response_type 'token' is not enabled for the application."}})
		return
	}
	hint := strings.ToLower(q.Get("login_hint"))
	if hint == "cancel" {
		back(url.Values{"error": {"access_denied"}, "error_description": {"The user has denied access to the scope requested by the client application."}})
		return
	}
	a := m.s.byEmail[hint]
	if a != nil && a.Kind != KindOneDrive {
		a = nil
	}
	if a == nil {
		type choice struct{ Email, URL string }
		var page struct {
			Accounts []choice
			Cancel   string
		}
		with := func(hint string) string {
			v := r.URL.Query()
			v.Set("login_hint", hint)
			return r.URL.Path + "?" + v.Encode()
		}
		for _, email := range m.s.Microsoft().Accounts {
			page.Accounts = append(page.Accounts, choice{email, with(email)})
		}
		sort.Slice(page.Accounts, func(i, j int) bool { return page.Accounts[i].Email < page.Accounts[j].Email })
		page.Cancel = with("cancel")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		msChooser.Execute(w, page)
		return
	}
	a.mu.Lock()
	a.revoked = false
	a.mu.Unlock()
	code := "M.C5_BAY." + random(24)
	m.mu.Lock()
	m.codes[code] = grant{a: a, clientID: m.clientID, redirect: q.Get("redirect_uri"), scope: q.Get("scope"), expires: time.Now().Add(10 * time.Minute)}
	m.mu.Unlock()
	back(url.Values{"code": {code}})
}

// tokenGate applies a token request's account state and latency: an
// outage takes the token endpoint down with the account. (A revoked
// account's refresh tokens find no account: the token endpoint refuses
// them.)
func (m *microsoft) tokenGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := r.ParseForm(); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_request", "AADSTS900144: The request body is unreadable.")
			return
		}
		var a *account
		refresh := r.PostForm.Get("grant_type") == "refresh_token"
		m.mu.Lock()
		if refresh {
			a = m.refresh[r.PostForm.Get("refresh_token")].a
		} else {
			a = m.codes[r.PostForm.Get("code")].a
		}
		m.mu.Unlock()
		if a != nil {
			if _, ok := gate(oauthFace{}, a, w, r, false); !ok {
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// token is Microsoft's token endpoint: authorization codes for an access
// token and a refresh token, refresh tokens for an access token and a new
// refresh token.
func (m *microsoft) token(w http.ResponseWriter, r *http.Request) {
	id, secret := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	if u, p, ok := r.BasicAuth(); ok {
		id, secret = u, p
	}
	m.mu.Lock()
	known, current, expired := id == m.clientID, secret == m.secret, m.expired[secret]
	m.mu.Unlock()
	switch {
	case !known:
		oauthError(w, http.StatusBadRequest, "unauthorized_client", "AADSTS700016: Application with identifier '"+id+"' was not found.")
		return
	case expired:
		oauthError(w, http.StatusUnauthorized, "invalid_client", "AADSTS7000222: The provided client secret keys for app '"+id+"' are expired.")
		return
	case !current:
		oauthError(w, http.StatusUnauthorized, "invalid_client", "AADSTS7000215: Invalid client secret provided.")
		return
	}
	var a *account
	scope := "Files.ReadWrite.AppFolder User.Read"
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		code := r.PostForm.Get("code")
		m.mu.Lock()
		gr, ok := m.codes[code]
		delete(m.codes, code) // once only
		m.mu.Unlock()
		if !ok || time.Now().After(gr.expires) || gr.redirect != r.PostForm.Get("redirect_uri") {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "AADSTS70000: The provided authorization code is invalid or has expired.")
			return
		}
		a = gr.a
		if gr.scope != "" {
			scope = gr.scope
		}
	case "refresh_token":
		m.mu.Lock()
		g, ok := m.refresh[r.PostForm.Get("refresh_token")]
		lapsed := ok && !g.issued.After(m.lapsed[g.a])
		m.mu.Unlock()
		switch {
		case !ok:
			oauthError(w, http.StatusBadRequest, "invalid_grant", "AADSTS70000: The provided refresh token is not valid: the user may have revoked the app's access.")
			return
		case lapsed:
			g.a.fault("lapsed")
			oauthError(w, http.StatusBadRequest, "invalid_grant", "AADSTS70008: The provided authorization code or refresh token has expired due to inactivity.")
			return
		}
		a = g.a
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", fmt.Sprintf("AADSTS70003: The app requested an unsupported grant type '%s'.", r.PostForm.Get("grant_type")))
		return
	}
	access, refresh, life := m.issue(a)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "scope": scope,
		"expires_in": int(life / time.Second), "ext_expires_in": int(life / time.Second),
		"access_token": access, "refresh_token": refresh})
}
