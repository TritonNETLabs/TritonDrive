// Package oidctest is a fake OpenID Connect provider for tests. It serves
// discovery, signing keys, a token endpoint that checks the client secret,
// the redirect URI and PKCE, and UserInfo. Tests play the browser: Authorize
// takes the address a sign-in starts at and returns what the provider would
// send back, as if the person signed in.
package oidctest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Person is who signs in at the fake provider.
type Person struct {
	Subject  string
	Username string // preferred_username
	Email    string
	Name     string
	// Groups lists their groups; nil leaves the groups claim out.
	Groups []string
	// ProfileInUserInfo keeps preferred_username and groups out of the ID
	// token, so they come only from UserInfo.
	ProfileInUserInfo bool
	// AuthTime, when set, is reported as auth_time.
	AuthTime time.Time
}

// Tamper makes the ID token wrong in one way, to test that it is refused.
type Tamper struct {
	Nonce        string // replaces the nonce
	Audience     string // replaces the audience
	Issuer       string // replaces the issuer
	Expired      bool
	BadSignature bool // signed with a key the provider does not publish
}

// Provider is a running fake provider.
type Provider struct {
	*httptest.Server
	Issuer                 string
	ClientID, ClientSecret string
	// Now is the provider's clock. Default time.Now.
	Now func() time.Time

	mu     sync.Mutex
	codes  map[string]*grant
	tokens map[string]Person // access token to person
	last   url.Values
}

type grant struct {
	person    Person
	tamper    Tamper
	nonce     string
	challenge string
	redirect  string
	used      bool
}

const kid = "test-key"

var (
	keysOnce   sync.Once
	key, other *rsa.PrivateKey
)

// New starts a provider for the test.
func New(t testing.TB) *Provider {
	t.Helper()
	keysOnce.Do(func() {
		key, _ = rsa.GenerateKey(rand.Reader, 2048)
		other, _ = rsa.GenerateKey(rand.Reader, 2048)
	})
	p := &Provider{ClientID: "tritondrive", ClientSecret: "client-secret", Now: time.Now,
		codes: map[string]*grant{}, tokens: map[string]Person{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.keys)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", p.userinfo)
	p.Server = httptest.NewServer(mux)
	p.Issuer = p.Server.URL
	t.Cleanup(p.Server.Close)
	return p
}

// LastRequest returns the query of the last authorization request, to
// check what was asked for (prompt, max_age, scope).
func (p *Provider) LastRequest() url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

// Authorize plays the person signing in at the provider: it checks the
// authorization request and returns the query the provider would send the
// browser back with (code and state).
func (p *Provider) Authorize(authURL string, who Person, tamper ...Tamper) (url.Values, error) {
	u, err := url.Parse(authURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	switch {
	case u.Scheme+"://"+u.Host != p.URL || u.Path != "/authorize":
		return nil, fmt.Errorf("oidctest: sign-in started at %s, not this provider", authURL)
	case q.Get("client_id") != p.ClientID:
		return nil, fmt.Errorf("oidctest: unknown client %q", q.Get("client_id"))
	case q.Get("response_type") != "code":
		return nil, fmt.Errorf("oidctest: response_type %q", q.Get("response_type"))
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		return nil, fmt.Errorf("oidctest: no S256 PKCE challenge")
	case q.Get("state") == "" || q.Get("nonce") == "":
		return nil, fmt.Errorf("oidctest: no state or nonce")
	}
	g := &grant{person: who, nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
	if len(tamper) > 0 {
		g.tamper = tamper[0]
	}
	code := random()
	p.mu.Lock()
	p.codes[code] = g
	p.last = q
	p.mu.Unlock()
	return url.Values{"code": {code}, "state": {q.Get("state")}}, nil
}

func (p *Provider) discovery(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                p.Issuer,
		"authorization_endpoint":                p.URL + "/authorize",
		"token_endpoint":                        p.URL + "/token",
		"jwks_uri":                              p.URL + "/keys",
		"userinfo_endpoint":                     p.URL + "/userinfo",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (p *Provider) keys(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &key.PublicKey, KeyID: kid, Algorithm: string(jose.RS256), Use: "sig"},
	}})
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, "invalid_request")
		return
	}
	id, secret, ok := r.BasicAuth()
	if ok {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != p.ClientID || secret != p.ClientSecret {
		w.Header().Set("WWW-Authenticate", "Basic")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
		return
	}
	p.mu.Lock()
	g, ok := p.codes[r.PostForm.Get("code")]
	valid := ok && !g.used && r.PostForm.Get("grant_type") == "authorization_code" && r.PostForm.Get("redirect_uri") == g.redirect
	if valid {
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		valid = base64.RawURLEncoding.EncodeToString(sum[:]) == g.challenge
	}
	if ok {
		g.used = true
	}
	var access string
	if valid {
		access = random()
		p.tokens[access] = g.person
	}
	p.mu.Unlock()
	if !valid {
		oauthError(w, "invalid_grant")
		return
	}
	idt, err := p.idToken(g)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 300, "id_token": idt})
}

func (p *Provider) idToken(g *grant) (string, error) {
	now := p.Now()
	c := map[string]any{
		"iss": p.Issuer, "sub": g.person.Subject, "aud": p.ClientID, "nonce": g.nonce,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	}
	if g.person.Email != "" {
		c["email"] = g.person.Email
	}
	if g.person.Name != "" {
		c["name"] = g.person.Name
	}
	if !g.person.ProfileInUserInfo {
		if g.person.Username != "" {
			c["preferred_username"] = g.person.Username
		}
		if g.person.Groups != nil {
			c["groups"] = g.person.Groups
		}
	}
	if !g.person.AuthTime.IsZero() {
		c["auth_time"] = g.person.AuthTime.Unix()
	}
	t := g.tamper
	if t.Nonce != "" {
		c["nonce"] = t.Nonce
	}
	if t.Audience != "" {
		c["aud"] = t.Audience
	}
	if t.Issuer != "" {
		c["iss"] = t.Issuer
	}
	if t.Expired {
		c["iat"], c["exp"] = now.Add(-time.Hour).Unix(), now.Add(-30*time.Minute).Unix()
	}
	signWith := key
	if t.BadSignature {
		signWith = other
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: signWith, KeyID: kid}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return "", err
	}
	payload, _ := json.Marshal(c)
	obj, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return obj.CompactSerialize()
}

func (p *Provider) userinfo(w http.ResponseWriter, r *http.Request) {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	p.mu.Lock()
	who, ok := p.tokens[h[min(len(prefix), len(h)):]]
	p.mu.Unlock()
	if len(h) <= len(prefix) || !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	c := map[string]any{"sub": who.Subject}
	if who.Username != "" {
		c["preferred_username"] = who.Username
	}
	if who.Email != "" {
		c["email"] = who.Email
	}
	if who.Groups != nil {
		c["groups"] = who.Groups
	}
	writeJSON(w, http.StatusOK, c)
}

func oauthError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func random() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
