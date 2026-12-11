package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/auth"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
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
	// provider to change the node's key slots.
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
		Issuer: c.Issuer, Name: c.Name, ClientID: c.ClientID, ClientSecret: c.ClientSecret,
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
		return "", "", withKind(ErrUnavailable, err)
	}
	now := s.now()
	st := systemstore.SSOState{State: a.State, Nonce: a.Nonce, Verifier: a.Verifier, Reauth: reauth, ReturnTo: returnTo,
		Created: now, Expires: now.Add(ssoStateTTL)}
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.PutSSOState(st, now) }); err != nil {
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
	// Each state is used once, whatever the outcome: taking it commits on
	// its own.
	var st systemstore.SSOState
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		st, err = tx.TakeSSOState(state)
		return err
	})
	if errors.Is(err, systemstore.ErrNotFound) || state == "" {
		return SSOResult{}, invalid("this sign-in is unknown or was already used; start again")
	}
	if err != nil {
		return SSOResult{}, err
	}
	res := SSOResult{Reauth: st.Reauth, Return: st.ReturnTo}
	if s.now().After(st.Expires) {
		return res, invalid("the sign-in took too long; start again")
	}
	id, err := s.oidc.Finish(ctx, code, st.Verifier, st.Nonce)
	switch {
	case errors.Is(err, auth.ErrRejected):
		s.log.Warn("sign-in through the identity provider was rejected", "err", err)
		return res, withKind(ErrDenied, err)
	case err != nil:
		return res, withKind(ErrUnavailable, err)
	}
	if res.Reauth {
		// The provider was asked to make the person sign in again; check
		// that it did, after this attempt began.
		if id.AuthTime.IsZero() || id.AuthTime.Before(st.Created.Add(-authSkew)) {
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
	err = s.view(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByID(uid)
		res.User = toUser(u)
		return err
	})
	if err == nil {
		s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-in", Text: "Signed in with " + s.cfg.OIDC.Name + ".", By: res.User.Name})
	}
	return res, err
}

// provision finds the user linked to an identity, or creates one, and sets
// their role from the provider's groups.
func (s *Server) provision(ctx context.Context, id auth.Identity, admin bool) (int64, error) {
	var uid int64
	var name string
	created, roleChanged := false, false
	err := s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByIdentity(id.Issuer, id.Subject)
		if err == nil {
			uid, name, roleChanged = u.ID, u.Name, u.Admin != admin
			return tx.SetUserAdmin(u.ID, admin)
		}
		if !errors.Is(err, systemstore.ErrNotFound) {
			return err
		}
		// A new person. Their name comes from the provider, made unique;
		// an existing user with the same name is someone else as far as we
		// can tell, so they are never linked by name. Names are checked
		// before inserting, since some databases abort a transaction on a
		// failed insert.
		base := nameFrom(id)
		for i := 1; ; i++ {
			name = base
			if i > 1 {
				suffix := fmt.Sprintf("-%d", i)
				name = strings.TrimRight(base[:min(len(base), 32-len(suffix))], ".-_") + suffix
			}
			if _, err := tx.UserByName(name); errors.Is(err, systemstore.ErrNotFound) {
				break
			} else if err != nil {
				return err
			}
			if i >= 100 {
				return fmt.Errorf("%w: no free user name for %s", ErrConflict, base)
			}
		}
		uid, _, err = newUser(tx, systemstore.User{Name: name, Admin: admin, Created: s.now(), Issuer: id.Issuer, Subject: id.Subject})
		created = true
		return err
	})
	if err != nil {
		return 0, err
	}
	if created {
		s.log.Info("added a user from the identity provider", "user", name, "admin", admin)
		kind := "user"
		if admin {
			kind = "administrator"
		}
		s.Record(ctx, Entry{Area: AreaUsers, Action: "user.add", By: name,
			Text: "Added " + kind + " " + name + " at their first sign-in with " + s.cfg.OIDC.Name + "."})
	}
	s.forget(name)
	if roleChanged {
		s.privateChanged(ctx) // administrators hold every private volume's key
		text := "Made " + name + " a user, not an administrator, as " + s.cfg.OIDC.Name + " says."
		if admin {
			text = "Made " + name + " an administrator, as " + s.cfg.OIDC.Name + " says."
		}
		s.Record(ctx, Entry{Area: AreaUsers, Action: "user.change", By: name, Text: text,
			Changes: []Change{{What: "Administrator", From: yesNo(!admin), To: yesNo(admin)}}})
	}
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
	pw := sharePassword()
	h, err := s.hash(pw)
	if err != nil {
		return "", err
	}
	key := newUserKey(pw)
	err = s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(user)
		if err != nil {
			return err
		}
		if err := notService(u); err != nil {
			return err
		}
		if u.Issuer == "" {
			return fmt.Errorf("%w: %s signs in with a password; an administrator sets it under Users", ErrConflict, user)
		}
		if err := tx.SetUserHash(u.ID, h); err != nil {
			return err
		}
		// Their share password makes their key pair for private volumes
		// (ADR-0045).
		return tx.SetUserKey(u.ID, key)
	})
	if err != nil {
		return "", err
	}
	s.forget(user)
	s.privateChanged(ctx)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "share-password.new", Text: "Made a new share password.", Changes: []Change{{What: "Share password"}}})
	return pw, nil
}

// sharePassword is 20 random letters and digits in groups of five, about
// 100 bits, easy to type into a drive-mapping dialog.
func sharePassword() string { return randomCode(20, 5) }

// LinkTarget says where a node's system store is, for CreateLoginLink.
type LinkTarget struct {
	DataDir, Database, DatabaseURL string
}

// CreateLoginLink makes a one-time link that signs an administrator in to
// the web application without a password or the identity provider: the
// way in when the provider is down or a password is lost. It opens the
// node's system store directly, so `tritond login-link` can run beside a
// running daemon. It returns the token for /api/auth/link.
func CreateLoginLink(ctx context.Context, at LinkTarget, user string) (string, error) {
	loc := Location(at.DataDir, at.DatabaseURL, "system")
	if at.DatabaseURL == "" {
		// A SQLite store would be created by opening it; refuse instead.
		if _, err := os.Stat(loc); err != nil {
			return "", fmt.Errorf("no TritonDrive node in %s: %w", at.DataDir, err)
		}
	}
	sys, err := systemstore.Open(ctx, at.Database, loc)
	if err != nil {
		return "", err
	}
	defer sys.Close()
	tok, sum, err := newToken()
	if err != nil {
		return "", err
	}
	err = sys.Update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(strings.ToLower(user))
		if err != nil && !errors.Is(err, systemstore.ErrNotFound) {
			return err
		}
		if err != nil || !u.Admin {
			return notAdmin(tx, user)
		}
		now := time.Now()
		if err := tx.PutLoginLink(systemstore.LoginLink{TokenHash: sum, UserID: u.ID, Expires: now.Add(loginLinkTTL)}, now); err != nil {
			return err
		}
		_, err = tx.AddAudit(auditEntry(FromCommandLine(ctx), now, Entry{Area: AreaSignIns, Action: "login-link.add",
			Text: "Made a sign-in link for " + u.Name + " on the command line.", About: u.Name}))
		return err
	})
	if err != nil {
		return "", err
	}
	return tok, nil
}

// notAdmin explains a login link for someone who is not an administrator.
func notAdmin(tx systemstore.Tx, user string) error {
	all, err := tx.Users()
	if err != nil {
		return err
	}
	var names []string
	for _, u := range all {
		if u.Admin {
			names = append(names, u.Name)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("%s is not an administrator, and there are none yet", user)
	}
	return fmt.Errorf("%s is not an administrator; administrators: %s", user, strings.Join(names, ", "))
}

// UseLoginLink signs in with a link from CreateLoginLink. Each link works
// once.
func (s *Server) UseLoginLink(ctx context.Context, token string) (string, User, error) {
	sum := sha256.Sum256([]byte(token))
	var link systemstore.LoginLink
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		link, err = tx.TakeLoginLink(sum[:])
		return err
	})
	if errors.Is(err, systemstore.ErrNotFound) {
		return "", User{}, fmt.Errorf("%w: this login link is unknown or was already used", ErrDenied)
	}
	if err != nil {
		return "", User{}, err
	}
	if s.now().After(link.Expires) {
		return "", User{}, fmt.Errorf("%w: this login link has expired; make a new one", ErrDenied)
	}
	var u systemstore.User
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByID(link.UserID); return err }); err != nil {
		return "", User{}, err
	}
	if !u.Admin {
		return "", User{}, fmt.Errorf("%w: %s is no longer an administrator", ErrDenied, u.Name)
	}
	tok, err := s.newSession(ctx, u.ID, kindLink, s.now())
	if err != nil {
		return "", User{}, err
	}
	s.log.Warn("signed in with a login link", "user", u.Name)
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-in", Text: "Signed in with a sign-in link from the command line.", By: u.Name})
	return tok, toUser(u), nil
}

// withKind makes err one of a kind, such as ErrUnavailable, keeping its
// own words: the sign-in page shows them as they are, so the kind's name
// does not go in front.
func withKind(kind, err error) error { return &kinded{kind: kind, err: err} }

type kinded struct{ kind, err error }

func (k *kinded) Error() string   { return k.err.Error() }
func (k *kinded) Unwrap() []error { return []error{k.kind, k.err} }
