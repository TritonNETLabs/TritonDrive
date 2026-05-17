package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

var (
	// ErrProvider means the identity provider could not be reached, or
	// answered with something unusable.
	ErrProvider = errors.New("identity provider unavailable")
	// ErrRejected means the provider's answer did not prove who signed in:
	// a refused code, or an ID token that failed verification.
	ErrRejected = errors.New("sign-in rejected")
)

// OIDCConfig configures sign-in through an OpenID Connect provider.
type OIDCConfig struct {
	// Issuer is the provider's issuer URL exactly as its discovery
	// document states it, trailing slash included. For authentik it is
	// https://auth.example.com/application/o/<application slug>/
	Issuer string
	// ClientID and ClientSecret identify this node to the provider.
	ClientID, ClientSecret string
	// RedirectURL is where the provider sends the browser back.
	RedirectURL string
	// Scopes requested. Default: openid, profile, email.
	Scopes []string
	// GroupsClaim names the claim that lists the user's groups.
	// Default "groups", which authentik sends with the profile scope.
	GroupsClaim string
	// HTTPClient talks to the provider. Default: a 15-second timeout.
	HTTPClient *http.Client
	// Now replaces time.Now when checking token lifetimes, for tests.
	Now func() time.Time
}

// OIDC signs people in through an OpenID Connect provider with the
// authorization code flow, PKCE, state and nonce. It is safe for
// concurrent use.
type OIDC struct {
	cfg OIDCConfig

	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

// NewOIDC checks the configuration. The provider is contacted on the first
// sign-in, not here, so a provider that is down does not stop the node.
func NewOIDC(cfg OIDCConfig) (*OIDC, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("auth: OIDC needs an issuer, a client ID and a redirect URL")
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	} else if !slices.Contains(cfg.Scopes, oidc.ScopeOpenID) {
		cfg.Scopes = append([]string{oidc.ScopeOpenID}, cfg.Scopes...)
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &OIDC{cfg: cfg}, nil
}

func (o *OIDC) ctx(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, o.cfg.HTTPClient)
}

// discover reads the provider's discovery document once. A failure is
// retried on the next sign-in.
func (o *OIDC) discover(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider != nil {
		return o.provider, o.verifier, nil
	}
	p, err := oidc.NewProvider(o.ctx(ctx), o.cfg.Issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: reading %s failed (copy the issuer URL exactly, including any trailing slash): %v", ErrProvider, o.cfg.Issuer, err)
	}
	o.provider = p
	o.verifier = p.Verifier(&oidc.Config{ClientID: o.cfg.ClientID, Now: o.cfg.Now})
	return o.provider, o.verifier, nil
}

func (o *OIDC) oauth(p *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID: o.cfg.ClientID, ClientSecret: o.cfg.ClientSecret, RedirectURL: o.cfg.RedirectURL,
		Endpoint: p.Endpoint(), Scopes: o.cfg.Scopes,
	}
}

// Attempt is one sign-in in progress: the address to send the browser to,
// and the secrets to keep until it comes back.
type Attempt struct {
	URL      string
	State    string
	Nonce    string
	Verifier string // the PKCE code verifier
}

// Begin starts a sign-in. With reauth the provider is asked to make the
// person sign in again even if they have a session there (prompt=login,
// max_age=0), and to report when they did (auth_time).
func (o *OIDC) Begin(ctx context.Context, reauth bool) (Attempt, error) {
	p, _, err := o.discover(ctx)
	if err != nil {
		return Attempt{}, err
	}
	a := Attempt{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier()}
	opts := []oauth2.AuthCodeOption{oidc.Nonce(a.Nonce), oauth2.S256ChallengeOption(a.Verifier)}
	if reauth {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	a.URL = o.oauth(p).AuthCodeURL(a.State, opts...)
	return a, nil
}

// Identity is who signed in, as the provider vouches for them.
type Identity struct {
	// Issuer and Subject identify the person for good; link accounts on
	// these, never on a name or email address, which can change hands.
	Issuer, Subject string
	Username        string // preferred_username
	Name, Email     string
	Groups          []string
	// GroupsKnown reports whether the provider sent the groups claim at
	// all, which tells "in no groups" apart from "not configured".
	GroupsKnown bool
	// AuthTime is when the person last authenticated at the provider;
	// zero if it did not say.
	AuthTime time.Time
}

// Finish exchanges the code the provider returned for tokens, verifies the
// ID token against the nonce Begin chose, and returns the identity.
func (o *OIDC) Finish(ctx context.Context, code, verifier, nonce string) (Identity, error) {
	p, v, err := o.discover(ctx)
	if err != nil {
		return Identity{}, err
	}
	if code == "" {
		return Identity{}, fmt.Errorf("%w: the provider sent no code", ErrRejected)
	}
	tok, err := o.oauth(p).Exchange(o.ctx(ctx), code, oauth2.VerifierOption(verifier))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			return Identity{}, fmt.Errorf("%w: the provider refused the sign-in code: %v", ErrRejected, err)
		}
		return Identity{}, fmt.Errorf("%w: %v", ErrProvider, err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Identity{}, fmt.Errorf("%w: the provider returned no ID token", ErrRejected)
	}
	idt, err := v.Verify(o.ctx(ctx), raw)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: the ID token failed verification (the provider must sign it with a key, such as RS256): %v", ErrRejected, err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 || nonce == "" {
		return Identity{}, fmt.Errorf("%w: the ID token was issued for a different sign-in", ErrRejected)
	}
	if idt.AccessTokenHash != "" {
		if err := idt.VerifyAccessToken(tok.AccessToken); err != nil {
			return Identity{}, fmt.Errorf("%w: %v", ErrRejected, err)
		}
	}
	if idt.Subject == "" {
		return Identity{}, fmt.Errorf("%w: the ID token names no subject", ErrRejected)
	}
	var c map[string]any
	if err := idt.Claims(&c); err != nil {
		return Identity{}, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	id := Identity{Issuer: idt.Issuer, Subject: idt.Subject}
	o.read(&id, c)
	if t, ok := number(c["auth_time"]); ok && t > 0 {
		id.AuthTime = time.Unix(int64(t), 0).UTC()
	}
	if !id.GroupsKnown || id.Username == "" {
		// Some providers keep profile claims out of the ID token and hand
		// them out only from the UserInfo endpoint.
		if ui, err := p.UserInfo(o.ctx(ctx), oauth2.StaticTokenSource(tok)); err == nil && ui.Subject == id.Subject {
			var uc map[string]any
			if ui.Claims(&uc) == nil {
				o.read(&id, uc)
			}
		}
	}
	return id, nil
}

// read fills the identity's profile from claims, keeping what is already
// known.
func (o *OIDC) read(id *Identity, c map[string]any) {
	str := func(k string) string { s, _ := c[k].(string); return s }
	if id.Username == "" {
		id.Username = str("preferred_username")
	}
	if id.Name == "" {
		id.Name = str("name")
	}
	if id.Email == "" {
		id.Email = str("email")
	}
	if id.GroupsKnown {
		return
	}
	switch g := c[o.cfg.GroupsClaim].(type) {
	case []any:
		id.GroupsKnown = true
		for _, v := range g {
			if s, ok := v.(string); ok {
				id.Groups = append(id.Groups, s)
			}
		}
	case string: // some providers send a single group as a string
		id.GroupsKnown = true
		id.Groups = []string{g}
	}
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func random() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
