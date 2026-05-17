package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/auth"
	"github.com/TritonNET/TritonDrive/src/internal/sqlitedb"
)

// OIDCConfig signs people in to the web application through an OpenID
// Connect provider such as authentik (ADR-0015).
type OIDCConfig struct {
	// Issuer is the provider's issuer URL, exactly as its discovery
	// document states it.
	Issuer string
	// ClientID and ClientSecret identify this node to the provider.
	ClientID, ClientSecret string
	// AdminGroup names the provider group whose members are
	// administrators. Everyone else the provider lets in may sign in to
	// see the shares they can use. Required.
	AdminGroup string
	// Name is shown on the sign-in button, such as "authentik".
	// Default "single sign-on".
	Name string
	// Scopes requested; default openid, profile, email.
	Scopes []string
	// GroupsClaim names the claim that lists groups; default "groups".
	GroupsClaim string
	// HTTPClient talks to the provider, for tests.
	HTTPClient *http.Client
}

const (
	// ssoStateTTL is how long a sign-in at the provider may take.
	ssoStateTTL = 10 * time.Minute
	// freshAuth is how recently someone must have signed in at the
	// provider to download the recovery key.
	freshAuth = 5 * time.Minute
	// authSkew tolerates the provider's clock running behind ours.
	authSkew = time.Minute
	// loginLinkTTL is how long a login link printed by
	// `tritond login-link` stays usable.
	loginLinkTTL = 10 * time.Minute
)

// CallbackPath is where the identity provider sends the browser back.
const CallbackPath = "/api/auth/oidc/callback"

func newOIDC(cfg Config) (*auth.OIDC, error) {
	c := cfg.OIDC
	if c == nil {
		return nil, nil
	}
	switch {
	case c.Issuer == "" || c.ClientID == "":
		return nil, errors.New("server: OIDC needs an issuer and a client ID")
	case c.AdminGroup == "":
		return nil, errors.New("server: OIDC needs an administrators group (TD_OIDC_ADMIN_GROUP)")
	case cfg.PublicURL == "":
		return nil, errors.New("server: OIDC needs the public URL (TD_PUBLIC_URL) to form its redirect URI")
	}
	if c.Name == "" {
		c.Name = "single sign-on"
	}
	return auth.NewOIDC(auth.OIDCConfig{
		Issuer: c.Issuer, ClientID: c.ClientID, ClientSecret: c.ClientSecret,
		RedirectURL: strings.TrimRight(cfg.PublicURL, "/") + CallbackPath,
		Scopes:      c.Scopes, GroupsClaim: c.GroupsClaim, HTTPClient: c.HTTPClient, Now: cfg.Now,
	})
}

// SignIn describes how people sign in to the web application.
type SignIn struct {
	// Password is set when the web application takes passwords.
	Password bool `json:"password"`
	// SSO names the identity provider when sign-in goes through one.
	SSO string `json:"sso,omitempty"`
	// AdminGroup is the provider group whose members are administrators.
	AdminGroup string `json:"admin_group,omitempty"`
	// RedirectURL is the address to register at the provider.
	RedirectURL string `json:"redirect_url,omitempty"`
}

// SignIn reports how people sign in to the web application.
func (s *Server) SignIn() SignIn {
	if s.oidc == nil {
		return SignIn{Password: true}
	}
	return SignIn{SSO: s.cfg.OIDC.Name, AdminGroup: s.cfg.OIDC.AdminGroup, RedirectURL: strings.TrimRight(s.cfg.PublicURL, "/") + CallbackPath}
}

// returnPage limits where a sign-in may return to: a page of the web
// application, by name.
var returnPage = regexp.MustCompile(`^[a-z]{0,20}$`)

// StartSSO begins a sign-in at the identity provider. It returns the
// address to send the browser to and the attempt's state, which the
// caller binds to the browser so the sign-in cannot be finished in
// another one. With reauth the person must sign in at the provider again,
// even if they have a session there. returnTo names the page to come back
// to.
func (s *Server) StartSSO(ctx context.Context, reauth bool, returnTo string) (url, state string, err error) {
	if s.oidc == nil {
		return "", "", fmt.Errorf("%w: sign-in through an identity provider is not configured", ErrNotFound)
	}
	if !returnPage.MatchString(returnTo) {
		returnTo = ""
	}
	a, err := s.oidc.Begin(ctx, reauth)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	now := s.now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sso_states WHERE expires < ?`, now.UnixNano()); err != nil {
		return "", "", err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO sso_states (state, nonce, verifier, reauth, return_to, created, expires) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		a.State, a.Nonce, a.Verifier, reauth, returnTo, now.UnixNano(), now.Add(ssoStateTTL).UnixNano())
	if err != nil {
		return "", "", err
	}
	return a.URL, a.State, nil
}

// SSOResult is a finished sign-in.
type SSOResult struct {
	Token string // the new session
	User  User
	// Return names the page to go back to; Reauth reports that the person
	// signed in again to confirm an action.
	Return string
	Reauth bool
}

// FinishSSO completes a sign-in the identity provider sent back: it
// verifies the provider's answer, creates or updates the user (members of
// the administrators group are administrators, everyone else is not) and
// opens a session. A state that is known but fails still reports where
// to return to.
func (s *Server) FinishSSO(ctx context.Context, state, code string) (SSOResult, error) {
	if s.oidc == nil {
		return SSOResult{}, fmt.Errorf("%w: sign-in through an identity provider is not configured", ErrNotFound)
	}
	var res SSOResult
	var nonce, verifier string
	var created, expires int64
	// Each state is used once, whatever the outcome.
	err := s.db.QueryRowContext(ctx, `DELETE FROM sso_states WHERE state = ? RETURNING nonce, verifier, reauth, return_to, created, expires`, state).
		Scan(&nonce, &verifier, &res.Reauth, &res.Return, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) || state == "" {
		return SSOResult{}, invalid("this sign-in is unknown or was already used; start again")
	}
	if err != nil {
		return SSOResult{}, err
	}
	if s.now().UnixNano() > expires {
		return res, invalid("the sign-in took too long; start again")
	}
	id, err := s.oidc.Finish(ctx, code, verifier, nonce)
	switch {
	case errors.Is(err, auth.ErrRejected):
		s.log.Warn("sign-in through the identity provider was rejected", "err", err)
		return res, fmt.Errorf("%w: %v", ErrDenied, err)
	case err != nil:
		return res, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if res.Reauth {
		// The provider was asked to make the person sign in again; check
		// that it did, after this attempt began.
		if id.AuthTime.IsZero() || id.AuthTime.Before(time.Unix(0, created).Add(-authSkew)) {
			return res, fmt.Errorf("%w: %s did not ask you to sign in again; try once more", ErrDenied, s.cfg.OIDC.Name)
		}
	}
	if !id.GroupsKnown {
		s.log.Warn("the identity provider sent no groups claim, so nobody can be an administrator; check the provider's scope mappings",
			"claim", s.cfg.OIDC.GroupsClaim, "subject", id.Subject)
	}
	admin := slices.Contains(id.Groups, s.cfg.OIDC.AdminGroup)
	uid, err := s.provision(ctx, id, admin)
	if err != nil {
		return res, err
	}
	authed := id.AuthTime
	if now := s.now(); authed.After(now) {
		authed = now
	}
	if res.Token, err = s.newSession(ctx, uid, kindSSO, authed); err != nil {
		return res, err
	}
	res.User, err = scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users u WHERE u.id = ?`, uid))
	return res, err
}

// provision finds the user linked to an identity, or creates one, and sets
// their role from the provider's groups.
func (s *Server) provision(ctx context.Context, id auth.Identity, admin bool) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var uid int64
	var name string
	err = tx.QueryRowContext(ctx, `SELECT id, name FROM users WHERE issuer = ? AND subject = ?`, id.Issuer, id.Subject).Scan(&uid, &name)
	switch {
	case err == nil:
		if _, err := tx.ExecContext(ctx, `UPDATE users SET admin = ? WHERE id = ?`, admin, uid); err != nil {
			return 0, err
		}
	case errors.Is(err, sql.ErrNoRows):
		// A new person. Their name comes from the provider, made unique;
		// an existing user with the same name is someone else as far as
		// we can tell, so they are never linked by name.
		base := nameFrom(id)
		for i := 1; ; i++ {
			name = base
			if i > 1 {
				suffix := fmt.Sprintf("-%d", i)
				name = strings.TrimRight(base[:min(len(base), 32-len(suffix))], ".-_") + suffix
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO users (name, hash, admin, created, issuer, subject) VALUES (?, x'', ?, ?, ?, ?)`,
				name, admin, s.now().UnixNano(), id.Issuer, id.Subject)
			if isUnique(err) && i < 100 {
				continue
			}
			if err != nil {
				return 0, err
			}
			uid, _ = res.LastInsertId()
			break
		}
		s.log.Info("added a user from the identity provider", "user", name, "admin", admin)
	default:
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.forget(name)
	return uid, nil
}

var nameJunk = regexp.MustCompile(`[^a-z0-9._-]+`)

// nameFrom picks a user name for an identity: the provider's user name,
// else the email address's local part, else "user".
func nameFrom(id auth.Identity) string {
	local, _, _ := strings.Cut(id.Email, "@")
	for _, c := range []string{id.Username, local} {
		n := nameJunk.ReplaceAllString(strings.ToLower(c), "-")
		n = strings.TrimLeft(n, ".-_")
		if len(n) > 32 {
			n = n[:32]
		}
		n = strings.TrimRight(n, ".-_")
		if userName.MatchString(n) {
			return n
		}
	}
	return "user"
}

// SetSharePassword makes a new random share password for a user linked
// to the identity provider and returns it; it is shown once. Users who
// sign in with a password change it as before.
func (s *Server) SetSharePassword(ctx context.Context, user string) (string, error) {
	var sso bool
	err := s.db.QueryRowContext(ctx, `SELECT issuer IS NOT NULL FROM users WHERE name = ?`, user).Scan(&sso)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: user %s", ErrNotFound, user)
	}
	if err != nil {
		return "", err
	}
	if !sso {
		return "", fmt.Errorf("%w: %s signs in with a password; an administrator sets it under Users", ErrConflict, user)
	}
	pw := sharePassword()
	h, err := s.hash(pw)
	if err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET hash = ? WHERE name = ?`, h, user); err != nil {
		return "", err
	}
	s.forget(user)
	return pw, nil
}

// sharePassword is 20 random letters and digits in groups of five, about
// 100 bits, easy to type into a drive-mapping dialog.
func sharePassword() string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789" // no look-alikes
	b := make([]byte, 20)
	rand.Read(b)
	var sb strings.Builder
	for i, c := range b {
		if i > 0 && i%5 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(alphabet[int(c)%len(alphabet)])
	}
	return sb.String()
}

// RecoveryKey returns the key material needed to recover the pool on
// another machine. It asks for proof again: the administrator's password,
// or with an identity provider a sign-in there in the last few minutes
// (ErrReauth otherwise).
func (s *Server) RecoveryKey(ctx context.Context, token, password string) ([]byte, error) {
	u, _, authed, err := s.session(ctx, token)
	if err != nil {
		return nil, err
	}
	if !u.Admin {
		return nil, fmt.Errorf("%w: only administrators may download the recovery key", ErrDenied)
	}
	if s.oidc != nil {
		if authed.IsZero() || s.now().Sub(authed) > freshAuth {
			return nil, fmt.Errorf("%w: sign in with %s again to download the recovery key", ErrReauth, s.cfg.OIDC.Name)
		}
	} else if err := s.VerifyPassword(ctx, u.Name, password); err != nil {
		return nil, err
	}
	if s.cfg.RecoveryKey == nil {
		return nil, fmt.Errorf("%w: this node's key is managed outside TritonDrive", ErrNotFound)
	}
	return s.cfg.RecoveryKey()
}

// CreateLoginLink makes a one-time link that signs an administrator in to
// the web application without a password or the identity provider: the
// way in when the provider is down or a password is lost. It works on the
// node's data directory directly, so `tritond login-link` can run beside a
// running daemon. It returns the token for /api/auth/link.
func CreateLoginLink(ctx context.Context, dataDir, user string) (string, error) {
	path := filepath.Join(dataDir, "system.db")
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("no TritonDrive node in %s: %w", dataDir, err)
	}
	db, err := sqlitedb.Open(path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	if err := sqlitedb.Migrate(ctx, db, migrations); err != nil {
		return "", err
	}
	var uid int64
	var admin bool
	err = db.QueryRowContext(ctx, `SELECT id, admin FROM users WHERE name = ?`, strings.ToLower(user)).Scan(&uid, &admin)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !admin) {
		var names []string
		rows, qerr := db.QueryContext(ctx, `SELECT name FROM users WHERE admin = 1 ORDER BY name`)
		if qerr == nil {
			for rows.Next() {
				var n string
				rows.Scan(&n)
				names = append(names, n)
			}
			rows.Close()
		}
		if len(names) == 0 {
			return "", fmt.Errorf("%s is not an administrator, and there are none yet", user)
		}
		return "", fmt.Errorf("%s is not an administrator; administrators: %s", user, strings.Join(names, ", "))
	}
	if err != nil {
		return "", err
	}
	tok, sum, err := newToken()
	if err != nil {
		return "", err
	}
	now := time.Now()
	if _, err := db.ExecContext(ctx, `DELETE FROM login_links WHERE expires < ?`, now.UnixNano()); err != nil {
		return "", err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO login_links (token, user_id, expires) VALUES (?, ?, ?)`, sum, uid, now.Add(loginLinkTTL).UnixNano())
	return tok, err
}

// UseLoginLink signs in with a link from CreateLoginLink. Each link works
// once.
func (s *Server) UseLoginLink(ctx context.Context, token string) (string, User, error) {
	sum := sha256.Sum256([]byte(token))
	var uid, expires int64
	err := s.db.QueryRowContext(ctx, `DELETE FROM login_links WHERE token = ? RETURNING user_id, expires`, sum[:]).Scan(&uid, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", User{}, fmt.Errorf("%w: this login link is unknown or was already used", ErrDenied)
	}
	if err != nil {
		return "", User{}, err
	}
	if s.now().UnixNano() > expires {
		return "", User{}, fmt.Errorf("%w: this login link has expired; make a new one", ErrDenied)
	}
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users u WHERE u.id = ?`, uid))
	if err != nil {
		return "", User{}, err
	}
	if !u.Admin {
		return "", User{}, fmt.Errorf("%w: %s is no longer an administrator", ErrDenied, u.Name)
	}
	tok, err := s.newSession(ctx, uid, kindLink, s.now())
	if err != nil {
		return "", User{}, err
	}
	s.log.Warn("signed in with a login link", "user", u.Name)
	return tok, u, nil
}
