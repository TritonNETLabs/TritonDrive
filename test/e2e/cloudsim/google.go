package cloudsim

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html/template"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// GoogleNames are the host names cloudsim answers for as Google: sign-in,
// tokens and the Drive API. The bench points them at cloudsim.
var GoogleNames = []string{"accounts.google.com", "oauth2.googleapis.com", "www.googleapis.com"}

// google is Google's side of Drive accounts: one OAuth client, sign-in
// with its authorization codes, refresh tokens that last until the grant
// is revoked, access tokens that expire, and resumable upload sessions.
type google struct {
	s                      *Sim
	clientID, clientSecret string
	base                   string // where Google's URLs point; "" for Google's own

	mu        sync.Mutex
	byRefresh map[string]*account
	retired   map[string]bool // refresh tokens of revoked grants
	tokens    map[string]token
	codes     map[string]grant
	sessions  map[string]*session
	issued    int
}

type token struct {
	a       *account
	expires time.Time
}

type grant struct {
	a                  *account
	clientID, redirect string
	scope              string
	expires            time.Time
}

func newGoogle(s *Sim) *google {
	g := &google{
		s:            s,
		clientID:     derive("google", "client-id")[:24] + ".apps.googleusercontent.com",
		clientSecret: "GOCSPX-" + derive("google", "client-secret")[:28],
		byRefresh:    map[string]*account{}, retired: map[string]bool{},
		tokens: map[string]token{}, codes: map[string]grant{}, sessions: map[string]*session{},
	}
	for _, a := range s.accounts {
		if a.Kind == KindDrive {
			g.byRefresh[a.RefreshToken] = a
		}
	}
	return g
}

// GoogleClient is the OAuth client TritonDrive signs in to Drive accounts
// with, and where Google's endpoints are.
type GoogleClient struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	AuthURL      string   `json:"auth_url"`
	TokenURL     string   `json:"token_url"`
	APIBase      string   `json:"api_base"`
	Accounts     []string `json:"accounts"` // the Drive accounts' addresses, to sign in as
}

// SetGoogleBase points Google's URLs, as the control API reports them, at
// base instead of Google's own host names: for tests that serve Google on
// a port of their own.
func (s *Sim) SetGoogleBase(base string) { s.google.base = strings.TrimRight(base, "/") }

// Google reports the OAuth client.
func (s *Sim) Google() GoogleClient {
	g := s.google
	c := GoogleClient{ClientID: g.clientID, ClientSecret: g.clientSecret,
		AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token",
		APIBase: "https://www.googleapis.com", Accounts: []string{}}
	if g.base != "" {
		c.AuthURL, c.TokenURL, c.APIBase = g.base+"/o/oauth2/v2/auth", g.base+"/token", g.base
	}
	for _, a := range s.accounts {
		if a.Kind == KindDrive {
			c.Accounts = append(c.Accounts, a.Email)
		}
	}
	return c
}

// GoogleHandler serves Google, whatever host name a request is for:
// sign-in, the token endpoint and Drive v3. Drive requests pass the fault
// layer; token requests only their account's state -- revoked credentials,
// an outage -- and latency.
func (s *Sim) GoogleHandler() http.Handler {
	g := s.google
	mux := http.NewServeMux()
	mux.HandleFunc("GET /o/oauth2/v2/auth", g.authorize)
	mux.HandleFunc("GET /o/oauth2/auth", g.authorize)
	mux.Handle("POST /token", g.tokenGate(http.HandlerFunc(g.token)))
	mux.Handle("POST /o/oauth2/token", g.tokenGate(http.HandlerFunc(g.token)))
	drive := s.faults(driveFace{}, g.who, driveWrite, http.HandlerFunc(g.api))
	mux.Handle("/drive/", drive)
	mux.Handle("/upload/drive/", drive)
	return mux
}

// ServeClouds serves Google and Microsoft (CloudsHandler) on listen until
// ctx ends, over TLS with cfg (from Certificates), as they are reached.
func (s *Sim) ServeClouds(ctx context.Context, listen string, cfg *tls.Config, listening func(net.Addr)) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	hs := &http.Server{Handler: s.CloudsHandler(), TLSConfig: cfg, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		hs.Close()
	}()
	if listening != nil {
		listening(ln.Addr())
	}
	if cfg != nil {
		err = hs.ServeTLS(ln, "", "")
	} else {
		err = hs.Serve(ln)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// who finds a Drive request's account: by its upload session, which needs
// no token, or its access token.
func (g *google) who(r *http.Request) *account {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sid := r.URL.Query().Get("upload_id"); sid != "" {
		if s := g.sessions[sid]; s != nil {
			return s.a
		}
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	t, ok := g.tokens[bearer]
	if !ok || time.Now().After(t.expires) {
		return nil
	}
	return t.a
}

// issue makes an access token for an account.
func (g *google) issue(a *account) (string, time.Duration) {
	life := time.Duration(a.TokenLifetime)
	if life <= 0 {
		life = time.Hour
	}
	tok := "ya29.sim-" + random(24)
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.issued++; g.issued%256 == 0 {
		for k, t := range g.tokens {
			if now.After(t.expires) {
				delete(g.tokens, k)
			}
		}
	}
	g.tokens[tok] = token{a: a, expires: now.Add(life)}
	return tok, life
}

// refreshed finds the account a refresh token is for: nil once its grant
// is revoked, retired true.
func (g *google) refreshed(refresh string) (a *account, retired bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.byRefresh[refresh], g.retired[refresh]
}

// revoke revokes an account's grant, as Google does when the account's
// user removes the app's access or changes their password: its refresh
// token and access tokens stop working for good. Only signing in again
// gives it a new grant, with a new refresh token.
func (g *google) revoke(a *account) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.RefreshToken != "" {
		delete(g.byRefresh, a.RefreshToken)
		g.retired[a.RefreshToken] = true
	}
	a.RefreshToken = ""
	a.revoked = true
	for k, t := range g.tokens {
		if t.a == a {
			delete(g.tokens, k)
		}
	}
}

// consent grants the app access to an account, as its user's sign-in
// does: an account whose grant was revoked gets a new refresh token.
func (g *google) consent(a *account) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.RefreshToken == "" {
		a.RefreshToken = "1//" + random(20)
		g.byRefresh[a.RefreshToken] = a
	}
	a.revoked = false
}

// refreshToken is an account's refresh token: "" while its grant is
// revoked.
func (a *account) refreshToken() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.RefreshToken
}

// sessionLife is how long an upload session lasts, as Google's do: a week.
const sessionLife = 7 * 24 * time.Hour

func (g *google) startSession(a *account, id, name string, total int64) string {
	sid := "ADPycd" + random(24)
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for k, s := range g.sessions {
		if now.Sub(s.started) > sessionLife {
			if s.tmp != "" {
				os.Remove(s.tmp)
			}
			delete(g.sessions, k)
		}
	}
	g.sessions[sid] = &session{a: a, id: id, name: name, total: total, started: now}
	return sid
}

func (g *google) session(sid string) *session {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessions[sid]
}

func (g *google) endSession(sid string) {
	g.mu.Lock()
	delete(g.sessions, sid)
	g.mu.Unlock()
}

// ---- Sign-in ------------------------------------------------------------------

var chooser = template.Must(template.New("").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>Sign in - cloudsim Google Accounts</title>
<style>body{font:16px system-ui,sans-serif;max-width:28rem;margin:4rem auto;padding:0 1rem}a{display:block;padding:.75rem;border:1px solid #ccc;border-radius:.5rem;margin:.5rem 0;text-decoration:none}</style>
</head><body><h1>Choose an account</h1><p>to continue to the app. cloudsim signs in without a password.</p>
{{range .Accounts}}<a href="{{.URL}}">{{.Email}}</a>{{end}}
<p><a href="{{.Cancel}}">Cancel</a></p></body></html>`))

// authorize is Google's sign-in: with login_hint naming a Drive account it
// consents at once and redirects back with a code; without, it shows the
// accounts to choose from. Signing in again consents again: an account
// whose grant was revoked gets a new one.
func (g *google) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != g.clientID {
		http.Error(w, "Error 401: invalid_client. The OAuth client was not found.", http.StatusUnauthorized)
		return
	}
	redirect, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || redirect.Scheme != "http" && redirect.Scheme != "https" || redirect.Host == "" {
		http.Error(w, "Error 400: redirect_uri_mismatch", http.StatusBadRequest)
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
		back(url.Values{"error": {"unsupported_response_type"}})
		return
	}
	hint := strings.ToLower(q.Get("login_hint"))
	if hint == "cancel" {
		back(url.Values{"error": {"access_denied"}})
		return
	}
	a := g.s.byEmail[hint]
	if a != nil && a.Kind != KindDrive {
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
		for _, email := range g.s.Google().Accounts {
			page.Accounts = append(page.Accounts, choice{email, with(email)})
		}
		sort.Slice(page.Accounts, func(i, j int) bool { return page.Accounts[i].Email < page.Accounts[j].Email })
		page.Cancel = with("cancel")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		chooser.Execute(w, page)
		return
	}
	g.consent(a)
	code := "4/0Asim" + random(24)
	g.mu.Lock()
	g.codes[code] = grant{a: a, clientID: g.clientID, redirect: q.Get("redirect_uri"), scope: q.Get("scope"), expires: time.Now().Add(10 * time.Minute)}
	g.mu.Unlock()
	back(url.Values{"code": {code}, "scope": {q.Get("scope")}})
}

// oauthFace is the token endpoint's answers: OAuth's JSON errors.
type oauthFace struct{}

func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": description})
}

func (oauthFace) serverError(w http.ResponseWriter) {
	oauthError(w, http.StatusInternalServerError, "internal_failure", "Backend Error")
}
func (oauthFace) throttled(w http.ResponseWriter, _ time.Duration) {
	oauthError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "Rate Limit Exceeded")
}
func (oauthFace) unavailable(w http.ResponseWriter) {
	oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Service Unavailable")
}
func (oauthFace) revoked(w http.ResponseWriter) {
	oauthError(w, http.StatusBadRequest, "invalid_grant", "Token has been expired or revoked.")
}
func (oauthFace) full(w http.ResponseWriter)   { oauthFace{}.serverError(w) }
func (oauthFace) capped(w http.ResponseWriter) { oauthFace{}.throttled(w, 0) }

// tokenGate applies a token request's account state and latency: an
// outage takes the token endpoint down with the account. (A revoked
// grant's refresh token finds no account: the token endpoint refuses it.)
func (g *google) tokenGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := r.ParseForm(); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_request", "Unreadable form.")
			return
		}
		var a *account
		refresh := r.PostForm.Get("grant_type") == "refresh_token"
		if refresh {
			a, _ = g.refreshed(r.PostForm.Get("refresh_token"))
		} else {
			g.mu.Lock()
			a = g.codes[r.PostForm.Get("code")].a
			g.mu.Unlock()
		}
		if a != nil {
			if _, ok := gate(oauthFace{}, a, w, r, refresh); !ok {
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// token is Google's token endpoint: authorization codes for a refresh
// token and an access token, refresh tokens for access tokens.
func (g *google) token(w http.ResponseWriter, r *http.Request) {
	id, secret := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	if u, p, ok := r.BasicAuth(); ok {
		id, secret = u, p
	}
	if id != g.clientID || secret != g.clientSecret {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "Unauthorized")
		return
	}
	var a *account
	refresh := ""
	scope := "https://www.googleapis.com/auth/drive.appdata"
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		code := r.PostForm.Get("code")
		g.mu.Lock()
		gr, ok := g.codes[code]
		delete(g.codes, code) // once only
		g.mu.Unlock()
		if !ok || time.Now().After(gr.expires) || gr.clientID != id || gr.redirect != r.PostForm.Get("redirect_uri") {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "Bad Request")
			return
		}
		if a, refresh = gr.a, gr.a.refreshToken(); refresh == "" { // revoked since
			oauthFace{}.revoked(w)
			return
		}
		if gr.scope != "" {
			scope = gr.scope
		}
	case "refresh_token":
		var retired bool
		if a, retired = g.refreshed(r.PostForm.Get("refresh_token")); retired {
			oauthFace{}.revoked(w)
			return
		} else if a == nil {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "Bad Request")
			return
		}
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "Invalid grant_type: "+r.PostForm.Get("grant_type"))
		return
	}
	tok, life := g.issue(a)
	res := map[string]any{"access_token": tok, "expires_in": int(life / time.Second), "scope": scope, "token_type": "Bearer"}
	if refresh != "" {
		res["refresh_token"] = refresh
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(res)
}

// ---- Certificates ----------------------------------------------------------------

// Certificates issues a certificate for names -- Google's host names and
// any others cloudsim is reached by -- from a test CA kept in caDir
// (ca.pem, ca-key.pem), made the first time, and returns the TLS
// configuration that serves it. The CA's certificate is copied to
// publish/ca.pem for clients to trust; the key stays in caDir.
func Certificates(caDir, publish string, names []string) (*tls.Config, error) {
	ca, key, err := loadCA(caDir)
	if err != nil {
		return nil, err
	}
	if publish != "" {
		if err := os.MkdirAll(publish, 0o755); err != nil {
			return nil, err
		}
		b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
		tmp := filepath.Join(publish, ".ca.pem.tmp")
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, filepath.Join(publish, "ca.pem")); err != nil {
			return nil, err
		}
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: names[0]},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &leafKey.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der, ca.Raw}, PrivateKey: leafKey}},
	}, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}

func loadCA(dir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
	if cb, err := os.ReadFile(certPath); err == nil {
		kb, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, nil, err
		}
		cblock, _ := pem.Decode(cb)
		kblock, _ := pem.Decode(kb)
		if cblock == nil || kblock == nil {
			return nil, nil, fmt.Errorf("cloudsim: the test CA in %s is unreadable", dir)
		}
		ca, err := x509.ParseCertificate(cblock.Bytes)
		if err != nil {
			return nil, nil, err
		}
		k, err := x509.ParsePKCS8PrivateKey(kblock.Bytes)
		if err != nil {
			return nil, nil, err
		}
		key, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, nil, fmt.Errorf("cloudsim: the test CA's key is not ECDSA")
		}
		return ca, key, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "cloudsim test CA", Organization: []string{"TritonDrive bench"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLen: 0, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	ca, _ := x509.ParseCertificate(der)
	kder, _ := x509.MarshalPKCS8PrivateKey(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, nil, err
	}
	return ca, key, nil
}
