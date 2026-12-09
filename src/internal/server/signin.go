package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/gdrive"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/onedrive"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// ---- Signing in to cloud accounts ---------------------------------------------
//
// Google Drive (ADR-0014) and OneDrive (ADR-0053) accounts are added by
// signing in in the browser, through the operator's own OAuth client, and
// signed in again for new credentials (ADR-0042). Both go the same way;
// signIn says what differs.

// signIn is a cloud whose accounts are added by signing in.
type signIn struct {
	provider string // the accounts' provider
	label    string // the accounts' kind, in messages: "Google Drive"
	short    string // an account, in messages: "the Drive of x"
	who      string // whose sign-in, in messages: "Google"
	client   string // the operator's client, in messages
	path     string // in the routes and the address the sign-in returns to
	setting  string // where the client is kept, sealed
	prefix   string // of its accounts' failure domains, before the address

	config    func(c oauthClient, redirect string, e CloudEndpoints) *oauth2.Config
	authURL   func(cfg *oauth2.Config, state, hint string) string
	exchange  func(ctx context.Context, cfg *oauth2.Config, code, apiBase string) (refresh, email string, err error)
	endpoints func(s *Server) CloudEndpoints
}

var googleSignIn = &signIn{
	provider: gdrive.Provider, label: "Google Drive", short: "Drive", who: "Google", client: "Google OAuth client",
	path: "google", setting: "google.client", prefix: "google/",
	config: func(c oauthClient, redirect string, e CloudEndpoints) *oauth2.Config {
		cfg := gdrive.OAuthConfig(c.ID, c.Secret, redirect, e.TokenURL)
		if e.AuthURL != "" {
			cfg.Endpoint.AuthURL = e.AuthURL
		}
		return cfg
	},
	authURL: gdrive.AuthCodeURL, exchange: gdrive.Exchange,
	endpoints: func(s *Server) CloudEndpoints { return s.cfg.Google },
}

var microsoftSignIn = &signIn{
	provider: onedrive.Provider, label: "OneDrive", short: "OneDrive", who: "Microsoft", client: "Microsoft app",
	path: "microsoft", setting: "microsoft.client", prefix: "microsoft/",
	config: func(c oauthClient, redirect string, e CloudEndpoints) *oauth2.Config {
		return onedrive.OAuthConfig(c.ID, c.Secret, redirect, e.AuthURL, e.TokenURL)
	},
	authURL: onedrive.AuthCodeURL, exchange: onedrive.Exchange,
	endpoints: func(s *Server) CloudEndpoints { return s.cfg.Microsoft },
}

// domain is the failure domain of the account with this address; email
// the address a domain names.
func (p *signIn) domain(email string) string { return p.prefix + strings.ToLower(email) }
func (p *signIn) email(domain string) string { return strings.TrimPrefix(domain, p.prefix) }
func googleDomain(email string) string       { return googleSignIn.domain(email) }
func googleEmail(domain string) string       { return googleSignIn.email(domain) }
func (s *Server) googleRedirect() string     { return s.redirect(googleSignIn) }
func (s *Server) googleClient(ctx context.Context) (oauthClient, bool, error) {
	return s.client(ctx, googleSignIn)
}

// oauthClient is the operator's OAuth client for one cloud.
type oauthClient struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
	// Expires is when the secret stops working, for Microsoft's, which
	// lasts two years at most (ADR-0053).
	Expires time.Time `json:"expires,omitzero"`
}

func (s *Server) client(ctx context.Context, p *signIn) (oauthClient, bool, error) {
	sealed, ok, err := s.setting(ctx, p.setting)
	if err != nil || !ok {
		return oauthClient{}, false, err
	}
	raw, err := s.unseal(ctx, sealed)
	if err != nil {
		return oauthClient{}, false, err
	}
	var c oauthClient
	err = json.Unmarshal(raw, &c)
	return c, err == nil, err
}

func (s *Server) setClient(ctx context.Context, p *signIn, c oauthClient) error {
	raw, _ := json.Marshal(c)
	sealed, err := s.seal(ctx, raw)
	if err != nil {
		return err
	}
	return s.setSetting(ctx, p.setting, sealed)
}

// redirect is where the cloud's sign-in sends the browser back.
func (s *Server) redirect(p *signIn) string {
	if s.cfg.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.cfg.PublicURL, "/") + "/api/oauth/" + p.path + "/callback"
}

func (s *Server) oauthConfig(p *signIn, c oauthClient) *oauth2.Config {
	return p.config(c, s.redirect(p), p.endpoints(s))
}

const oauthStateTTL = 15 * time.Minute

// startSignIn begins adding an account: it returns the cloud's sign-in
// address to send the administrator's browser to.
func (s *Server) startSignIn(ctx context.Context, p *signIn, admin, name string, quota int64) (string, error) {
	if !accountName.MatchString(name) {
		return "", invalid("account names are 1-64 letters, digits, dots, hyphens and underscores")
	}
	if quota < 0 {
		return "", invalid("negative quota")
	}
	if s.redirect(p) == "" {
		return "", invalid("set the server's public URL (TD_PUBLIC_URL) before adding %s accounts", p.who)
	}
	c, ok, err := s.client(ctx, p)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid("configure the %s in Settings first", p.client)
	}
	if err := s.unusedAccount(ctx, name, "\x00"); err != nil {
		return "", err
	}
	return s.beginSignIn(ctx, p, admin, c, systemstore.OAuthState{Name: name, Quota: quota}, "")
}

// startSignInAgain begins signing an account in again, for new
// credentials: the cloud revoked the old ones, or they expired (ADR-0042).
// It returns the cloud's sign-in address, which suggests the account's own
// address.
func (s *Server) startSignInAgain(ctx context.Context, p *signIn, admin, name string) (string, error) {
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return "", err
	}
	if r.Provider != p.provider {
		return "", invalid("%s is not a %s account; change its credentials instead", name, p.label)
	}
	if s.redirect(p) == "" {
		return "", invalid("set the server's public URL (TD_PUBLIC_URL) before signing in to %s", p.who)
	}
	c, ok, err := s.client(ctx, p)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid("configure the %s in Settings first", p.client)
	}
	return s.beginSignIn(ctx, p, admin, c, systemstore.OAuthState{Name: name, Again: true}, p.email(r.Domain))
}

// beginSignIn records a sign-in in progress and returns the address of
// the cloud's sign-in for it, suggesting the address hint if not empty.
func (s *Server) beginSignIn(ctx context.Context, p *signIn, admin string, c oauthClient, st systemstore.OAuthState, hint string) (string, error) {
	raw := make([]byte, 24)
	rand.Read(raw)
	st.State = base64.RawURLEncoding.EncodeToString(raw)
	st.Provider = p.provider
	now := s.now()
	st.Expires = now.Add(oauthStateTTL)
	err := s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(admin)
		if err != nil {
			return err
		}
		st.UserID = u.ID
		return tx.PutOAuthState(st, now)
	})
	if err != nil {
		return "", err
	}
	return p.authURL(s.oauthConfig(p, c), st.State, hint), nil
}

// finishSignIn completes the sign-in the cloud redirected back with: it
// registers the account, or, signing an account in again, gives it the new
// credentials, again true.
func (s *Server) finishSignIn(ctx context.Context, p *signIn, admin, state, code string) (Account, bool, error) {
	var st systemstore.OAuthState
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		st, err = tx.TakeOAuthState(state)
		return err
	})
	if errors.Is(err, systemstore.ErrNotFound) || err == nil && st.Provider != p.provider {
		return Account{}, false, invalid("this sign-in link is unknown or was already used; start again")
	}
	if err != nil {
		return Account{}, false, err
	}
	name, quota := st.Name, st.Quota
	if st.Owner != admin {
		return Account{}, st.Again, fmt.Errorf("%w: the sign-in was started by another user", ErrDenied)
	}
	if s.now().After(st.Expires) {
		return Account{}, st.Again, invalid("the sign-in took too long; start again")
	}
	c, ok, err := s.client(ctx, p)
	if err != nil || !ok {
		return Account{}, st.Again, invalid("the %s is not configured", p.client)
	}
	e := p.endpoints(s)
	refresh, email, err := p.exchange(ctx, s.oauthConfig(p, c), code, e.APIBase)
	if err != nil {
		return Account{}, st.Again, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	settings := map[string]string{"client_id": c.ID, "client_secret": c.Secret, "refresh_token": refresh}
	if e.APIBase != "" {
		settings["api_base"] = e.APIBase
	}
	if e.TokenURL != "" {
		settings["token_url"] = e.TokenURL
	}
	if st.Again {
		r, err := s.accountRow(ctx, name)
		if err != nil {
			return Account{}, true, err
		}
		if p.domain(email) != r.Domain {
			return Account{}, true, invalid("you signed in to %s as %s, but %s is the %s of %s: sign in again as %s",
				p.who, strings.ToLower(email), name, p.short, p.email(r.Domain), p.email(r.Domain))
		}
		a, err := s.recredential(ctx, name, r.Domain, settings)
		return a, true, err
	}
	// An account that reports no limit is added all the same -- the
	// sign-in is done -- and the web app asks for its size next.
	a, err := s.register(ctx, name, p.provider, p.domain(email), settings, quota, true)
	return a, false, err
}

// ---- Google ----------------------------------------------------------------------

// GoogleSettings is the Google OAuth client the node signs in with.
type GoogleSettings struct {
	ClientID    string `json:"client_id"`
	Configured  bool   `json:"configured"`
	RedirectURL string `json:"redirect_url"`
}

// Google reports the Google OAuth client, without its secret.
func (s *Server) Google(ctx context.Context) (GoogleSettings, error) {
	c, ok, err := s.client(ctx, googleSignIn)
	return GoogleSettings{ClientID: c.ID, Configured: ok, RedirectURL: s.redirect(googleSignIn)}, err
}

// SetGoogle stores the Google OAuth client (a "web application" client
// whose redirect URI is RedirectURL).
func (s *Server) SetGoogle(ctx context.Context, clientID, secret string) error {
	if strings.TrimSpace(clientID) == "" || strings.TrimSpace(secret) == "" {
		return invalid("both the client ID and the client secret are required")
	}
	was, _, _ := s.client(ctx, googleSignIn)
	if err := s.setClient(ctx, googleSignIn, oauthClient{ID: strings.TrimSpace(clientID), Secret: strings.TrimSpace(secret)}); err != nil {
		return err
	}
	var c changes
	c.add("Client ID", was.ID, strings.TrimSpace(clientID))
	c.secret("Client secret")
	s.Record(ctx, Entry{Area: AreaStorage, Action: "google.app", Text: "Set the Google app that Google Drive accounts sign in with.", Changes: c})
	return nil
}

// StartGoogle begins adding a Google Drive account: it returns the Google
// sign-in address to send the administrator's browser to.
func (s *Server) StartGoogle(ctx context.Context, admin, name string, quota int64) (string, error) {
	return s.startSignIn(ctx, googleSignIn, admin, name, quota)
}

// StartGoogleAgain begins signing a Google Drive account in again, for new
// credentials (ADR-0042).
func (s *Server) StartGoogleAgain(ctx context.Context, admin, name string) (string, error) {
	return s.startSignInAgain(ctx, googleSignIn, admin, name)
}

// FinishGoogle completes the sign-in Google redirected back with.
func (s *Server) FinishGoogle(ctx context.Context, admin, state, code string) (Account, bool, error) {
	return s.finishSignIn(ctx, googleSignIn, admin, state, code)
}

// ---- Microsoft -------------------------------------------------------------------

// MicrosoftSettings is the Microsoft app the node signs OneDrive accounts
// in with (ADR-0053).
type MicrosoftSettings struct {
	ClientID    string `json:"client_id"`
	Configured  bool   `json:"configured"`
	RedirectURL string `json:"redirect_url"`
	// Expires is when the app's secret stops working.
	Expires *time.Time `json:"expires,omitempty"`
}

// Microsoft reports the Microsoft app, without its secret.
func (s *Server) Microsoft(ctx context.Context) (MicrosoftSettings, error) {
	c, ok, err := s.client(ctx, microsoftSignIn)
	m := MicrosoftSettings{ClientID: c.ID, Configured: ok, RedirectURL: s.redirect(microsoftSignIn)}
	if !c.Expires.IsZero() {
		m.Expires = &c.Expires
	}
	return m, err
}

// SetMicrosoft stores the Microsoft app: its application ID, a client
// secret and when the secret expires, for an alert before it does. OneDrive
// accounts signed in through the same app get the new secret, so one that
// expired needs no new sign-ins (ADR-0053).
func (s *Server) SetMicrosoft(ctx context.Context, clientID, secret string, expires time.Time) error {
	clientID, secret = strings.TrimSpace(clientID), strings.TrimSpace(secret)
	if clientID == "" || secret == "" {
		return invalid("both the application ID and the client secret are required")
	}
	if expires.IsZero() {
		return invalid("say when the secret expires: Microsoft shows it beside the secret")
	}
	if !expires.After(s.now()) {
		return invalid("that secret has expired: make a new one")
	}
	was, _, _ := s.client(ctx, microsoftSignIn)
	if err := s.setClient(ctx, microsoftSignIn, oauthClient{ID: clientID, Secret: secret, Expires: expires.UTC()}); err != nil {
		return err
	}
	var c changes
	c.add("Application ID", was.ID, clientID)
	c.secret("Client secret")
	wasExpires := ""
	if !was.Expires.IsZero() {
		wasExpires = was.Expires.UTC().Format("2 January 2006")
	}
	c.add("Secret expires", wasExpires, expires.UTC().Format("2 January 2006"))
	s.Record(ctx, Entry{Area: AreaStorage, Action: "microsoft.app", Text: "Set the Microsoft app that OneDrive accounts sign in with.", Changes: c})
	return s.newSecret(ctx, clientID, secret)
}

// newSecret gives the OneDrive accounts signed in through an app its new
// secret, and opens the pool's again with it.
func (s *Server) newSecret(ctx context.Context, clientID, secret string) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	rows, err := s.accountRows(ctx, systemstore.AccountFilter{})
	if err != nil {
		return err
	}
	reload := false
	for _, r := range rows {
		if r.Provider != onedrive.Provider {
			continue
		}
		changed, err := s.changeSettings(ctx, r.Name, func(m map[string]string) bool {
			if m["client_id"] != clientID || m["client_secret"] == secret {
				return false
			}
			m["client_secret"] = secret
			return true
		})
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		// Checked with the new secret, as with new credentials: its usage
		// recorded and the error the old one left cleared (ADR-0042).
		if r, err = s.accountRow(ctx, r.Name); err != nil {
			return err
		}
		if _, err := s.checkAccount(ctx, r); err != nil {
			return err
		}
		reload = reload || r.InPool
	}
	if !reload {
		return nil
	}
	if err := s.reload(ctx); err != nil {
		return err
	}
	s.alertsNow() // a refusal ended is told fixed now (ADR-0050)
	return nil
}

// StartMicrosoft begins adding a OneDrive account: it returns Microsoft's
// sign-in address to send the administrator's browser to.
func (s *Server) StartMicrosoft(ctx context.Context, admin, name string, quota int64) (string, error) {
	return s.startSignIn(ctx, microsoftSignIn, admin, name, quota)
}

// StartMicrosoftAgain begins signing a OneDrive account in again, for new
// credentials (ADR-0042).
func (s *Server) StartMicrosoftAgain(ctx context.Context, admin, name string) (string, error) {
	return s.startSignInAgain(ctx, microsoftSignIn, admin, name)
}

// FinishMicrosoft completes the sign-in Microsoft redirected back with.
func (s *Server) FinishMicrosoft(ctx context.Context, admin, state, code string) (Account, bool, error) {
	return s.finishSignIn(ctx, microsoftSignIn, admin, state, code)
}

// microsoftSecretAlert warns before the Microsoft app's secret expires,
// and after, while OneDrive accounts use it (ADR-0053).
func (s *Server) microsoftSecretAlert(ctx context.Context, now time.Time, inUse bool) (alertCond, bool) {
	c, ok, err := s.client(ctx, microsoftSignIn)
	if err != nil || !ok || c.Expires.IsZero() || !inUse {
		return alertCond{}, false
	}
	const fix = "Make a new client secret for the app in Microsoft Entra (App registrations, Certificates & secrets), " +
		"then enter it in Settings, under OneDrive sign-in. The accounts need no new sign-in."
	cond := alertCond{key: "microsoft-secret", kind: "microsoft-secret", urgent: true, page: "settings",
		fixed: "The Microsoft app has a new secret"}
	switch left := c.Expires.Sub(now); {
	case left <= 0:
		cond.title = "The Microsoft app's secret has expired"
		cond.text = "OneDrive accounts can't be reached until it's replaced. " + fix
	case left <= 14*24*time.Hour:
		cond.urgent = false
		cond.title = "The Microsoft app's secret expires on " + c.Expires.Format("2 January 2006")
		cond.text = "When it expires, OneDrive accounts stop working. " + fix
	default:
		return alertCond{}, false
	}
	return cond, true
}
