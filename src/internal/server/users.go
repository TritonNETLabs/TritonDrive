package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
)

var userName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

const (
	minPassword = 8
	// sessionTTL is how long a password session lasts; it is extended
	// while in use.
	sessionTTL = 7 * 24 * time.Hour
	// ssoSessionTTL is how long a session made through the identity
	// provider (or a login link) lasts. It is not extended, so a change
	// of groups at the provider takes effect within this long.
	ssoSessionTTL = 12 * time.Hour
	authTTL       = 5 * time.Minute
)

// Session kinds: how a session was made.
const (
	kindPassword = "password"
	kindSSO      = "sso"
	kindLink     = "link"
)

// User is a person who signs in: administrators use the web application,
// and anyone may be given access to shares.
type User struct {
	Name    string    `json:"name"`
	Admin   bool      `json:"admin"`
	Created time.Time `json:"created"`
	// SSO marks a user linked to the identity provider. They sign in to
	// the web application there, and their password is for shares only.
	SSO bool `json:"sso"`
	// SharePassword reports whether the user has a password for shares.
	SharePassword bool `json:"share_password"`
}

// userCols are the columns scanUser reads, from users aliased as u.
const userCols = `u.name, u.admin, u.created, u.issuer IS NOT NULL, length(u.hash) > 0`

type scanner interface{ Scan(...any) error }

// scanUser reads userCols, then any extra columns.
func scanUser(sc scanner, extra ...any) (User, error) {
	var u User
	var created int64
	err := sc.Scan(append([]any{&u.Name, &u.Admin, &created, &u.SSO, &u.SharePassword}, extra...)...)
	u.Created = time.Unix(0, created).UTC()
	return u, err
}

type authEntry struct {
	sum     [32]byte
	expires time.Time
}

func (s *Server) hash(password string) ([]byte, error) {
	if len(password) < minPassword {
		return nil, invalid("passwords need at least %d characters", minPassword)
	}
	if len(password) > 72 {
		return nil, invalid("passwords are limited to 72 bytes")
	}
	cost := s.cfg.PasswordCost
	if cost == 0 {
		cost = bcrypt.DefaultCost
	}
	return bcrypt.GenerateFromPassword([]byte(password), cost)
}

func validUser(name string) error {
	if !userName.MatchString(name) {
		return invalid("user names are 1-32 lower-case letters, digits, dots, hyphens and underscores, starting with a letter or digit")
	}
	return nil
}

// SetupNeeded reports whether the node waits for its first administrator
// to be created here. With an identity provider it never does:
// administrators come from the provider's group.
func (s *Server) SetupNeeded(ctx context.Context) (bool, error) {
	if s.oidc != nil {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n == 0, err
}

// Setup creates the first administrator and signs them in. It works only
// while the node has no users, and not at all with an identity provider.
func (s *Server) Setup(ctx context.Context, name, password string) (string, User, error) {
	if s.oidc != nil {
		return "", User{}, fmt.Errorf("%w: administrators come from the %s group %q; sign in with %s", ErrConflict, s.cfg.OIDC.Name, s.cfg.OIDC.AdminGroup, s.cfg.OIDC.Name)
	}
	if err := validUser(name); err != nil {
		return "", User{}, err
	}
	h, err := s.hash(password)
	if err != nil {
		return "", User{}, err
	}
	now := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO users (name, hash, admin, created) SELECT ?, ?, 1, ? WHERE NOT EXISTS (SELECT 1 FROM users)`,
		name, h, now.UnixNano())
	if err != nil {
		return "", User{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", User{}, fmt.Errorf("%w: setup is already complete", ErrConflict)
	}
	return s.Login(ctx, name, password)
}

// CreateUser adds a user who signs in with a password. With an identity
// provider they are share users: administrators come from its group.
func (s *Server) CreateUser(ctx context.Context, name, password string, admin bool) (User, error) {
	if admin && s.oidc != nil {
		return User{}, invalid("administrators come from the %s group %q; add people to it there", s.cfg.OIDC.Name, s.cfg.OIDC.AdminGroup)
	}
	if err := validUser(name); err != nil {
		return User{}, err
	}
	h, err := s.hash(password)
	if err != nil {
		return User{}, err
	}
	now := s.now()
	_, err = s.db.ExecContext(ctx, `INSERT INTO users (name, hash, admin, created) VALUES (?, ?, ?, ?)`, name, h, admin, now.UnixNano())
	if isUnique(err) {
		return User{}, fmt.Errorf("%w: user %s exists", ErrConflict, name)
	}
	if err != nil {
		return User{}, err
	}
	return User{Name: name, Admin: admin, Created: time.Unix(0, now.UnixNano()).UTC(), SharePassword: true}, nil
}

// Users lists every user by name.
func (s *Server) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users u ORDER BY u.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UserUpdate changes a user; nil fields are left alone.
type UserUpdate struct {
	Password *string `json:"password,omitempty"`
	Admin    *bool   `json:"admin,omitempty"`
}

func (s *Server) admins(ctx context.Context, tx *sql.Tx) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE admin = 1`).Scan(&n)
	return n, err
}

// UpdateUser changes a user's password or role. The last administrator
// cannot lose the role. With an identity provider, roles come from its
// group and cannot be changed here.
func (s *Server) UpdateUser(ctx context.Context, name string, u UserUpdate) error {
	var h []byte
	if u.Password != nil {
		var err error
		if h, err = s.hash(*u.Password); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	var admin bool
	if err := tx.QueryRowContext(ctx, `SELECT id, admin FROM users WHERE name = ?`, name).Scan(&id, &admin); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: user %s", ErrNotFound, name)
	} else if err != nil {
		return err
	}
	if h != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET hash = ? WHERE id = ?`, h, id); err != nil {
			return err
		}
		// A new password signs out the sessions it opened. Sessions from
		// the identity provider never depended on it.
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND kind = ?`, id, kindPassword); err != nil {
			return err
		}
	}
	if u.Admin != nil && *u.Admin != admin {
		if s.oidc != nil {
			return invalid("roles come from the %s group %q; change membership there", s.cfg.OIDC.Name, s.cfg.OIDC.AdminGroup)
		}
		if !*u.Admin {
			if n, err := s.admins(ctx, tx); err != nil {
				return err
			} else if n <= 1 {
				return fmt.Errorf("%w: %s is the last administrator", ErrConflict, name)
			}
			// Share users do not sign in to the web application.
			if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET admin = ? WHERE id = ?`, *u.Admin, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.forget(name)
	return nil
}

// DeleteUser removes a user and their sessions and share access. The last
// administrator cannot be deleted.
func (s *Server) DeleteUser(ctx context.Context, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var admin bool
	if err := tx.QueryRowContext(ctx, `SELECT admin FROM users WHERE name = ?`, name).Scan(&admin); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: user %s", ErrNotFound, name)
	} else if err != nil {
		return err
	}
	if admin {
		if n, err := s.admins(ctx, tx); err != nil {
			return err
		} else if n <= 1 {
			return fmt.Errorf("%w: %s is the last administrator", ErrConflict, name)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE name = ?`, name); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.forget(name)
	return nil
}

// check verifies a password against the stored hash. Users without a
// password (linked to the identity provider, none made yet) never match.
func (s *Server) check(ctx context.Context, name, password string) (int64, User, error) {
	var id int64
	var h []byte
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+`, u.id, u.hash FROM users u WHERE u.name = ?`, name), &id, &h)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(h) == 0) {
		// Spend the same time as a real check, so timing does not reveal
		// which names exist.
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return 0, User{}, ErrDenied
	}
	if err != nil {
		return 0, User{}, err
	}
	if bcrypt.CompareHashAndPassword(h, []byte(password)) != nil {
		return 0, User{}, ErrDenied
	}
	return id, u, nil
}

var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not a real password"), bcrypt.MinCost)

// VerifyPassword checks a user's password, for actions that ask for it again.
func (s *Server) VerifyPassword(ctx context.Context, name, password string) error {
	_, _, err := s.check(ctx, name, password)
	return err
}

func newToken() (string, []byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	tok := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(tok))
	return tok, sum[:], nil
}

// Login signs an administrator in to the web application with a password
// and returns a session token. Share-only users sign in to shares, not
// here. With an identity provider, password sign-in is off.
func (s *Server) Login(ctx context.Context, name, password string) (string, User, error) {
	if s.oidc != nil {
		return "", User{}, fmt.Errorf("%w: password sign-in is off; sign in with %s", ErrDenied, s.cfg.OIDC.Name)
	}
	id, u, err := s.check(ctx, strings.ToLower(name), password)
	if err != nil {
		return "", User{}, err
	}
	if !u.Admin {
		return "", User{}, fmt.Errorf("%w: %s is not an administrator", ErrDenied, name)
	}
	tok, err := s.newSession(ctx, id, kindPassword, s.now())
	if err != nil {
		return "", User{}, err
	}
	return tok, u, nil
}

// newSession opens a session for a user. authed is when they last proved
// who they are; zero if unknown.
func (s *Server) newSession(ctx context.Context, userID int64, kind string, authed time.Time) (string, error) {
	tok, sum, err := newToken()
	if err != nil {
		return "", err
	}
	now := s.now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires < ?`, now.UnixNano()); err != nil {
		return "", err
	}
	ttl := sessionTTL
	if kind != kindPassword {
		ttl = ssoSessionTTL
	}
	var at int64
	if !authed.IsZero() {
		at = authed.UnixNano()
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO sessions (token, user_id, expires, kind, authed) VALUES (?, ?, ?, ?, ?)`,
		sum, userID, now.Add(ttl).UnixNano(), kind, at)
	return tok, err
}

// session looks a session up, extending a password session when it is
// past half its life.
func (s *Server) session(ctx context.Context, token string) (u User, kind string, authed time.Time, err error) {
	sum := sha256.Sum256([]byte(token))
	var expires, at int64
	u, err = scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+`, s.expires, s.kind, s.authed FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token = ?`,
		sum[:]), &expires, &kind, &at)
	now := s.now()
	if errors.Is(err, sql.ErrNoRows) || (err == nil && expires < now.UnixNano()) {
		return User{}, "", time.Time{}, ErrDenied
	}
	if err != nil {
		return User{}, "", time.Time{}, err
	}
	if kind == kindPassword && time.Duration(expires-now.UnixNano()) < sessionTTL/2 {
		s.db.ExecContext(ctx, `UPDATE sessions SET expires = ? WHERE token = ?`, now.Add(sessionTTL).UnixNano(), sum[:])
	}
	if at > 0 {
		authed = time.Unix(0, at).UTC()
	}
	return u, kind, authed, nil
}

// Session returns the user a session token belongs to. Administrators
// manage the node; other users (signed in through the identity provider)
// see only their own shares.
func (s *Server) Session(ctx context.Context, token string) (User, error) {
	u, _, _, err := s.session(ctx, token)
	return u, err
}

// Logout ends a session.
func (s *Server) Logout(ctx context.Context, token string) error {
	sum := sha256.Sum256([]byte(token))
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, sum[:])
	return err
}

// endOtherSessions signs out sessions made the other way, for when the
// node switched between passwords and an identity provider.
func (s *Server) endOtherSessions(ctx context.Context) error {
	other := kindSSO
	if s.oidc != nil {
		other = kindPassword
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE kind = ?`, other)
	return err
}

// Authenticate implements adapter.Directory for share sign-in. A correct
// password is remembered briefly, since WebDAV clients send it with every
// request and bcrypt is deliberately slow.
func (s *Server) Authenticate(ctx context.Context, name, password string) error {
	sum := sha256.Sum256([]byte(name + "\x00" + password))
	now := s.now()
	s.authMu.Lock()
	e, ok := s.authCache[name]
	s.authMu.Unlock()
	if ok && now.Before(e.expires) && subtle.ConstantTimeCompare(e.sum[:], sum[:]) == 1 {
		return nil
	}
	if _, _, err := s.check(ctx, name, password); err != nil {
		if errors.Is(err, ErrDenied) {
			return adapter.ErrDenied
		}
		return err
	}
	s.authMu.Lock()
	s.authCache[name] = authEntry{sum: sum, expires: now.Add(authTTL)}
	s.authMu.Unlock()
	return nil
}

// forget drops a user's remembered share password.
func (s *Server) forget(name string) {
	s.authMu.Lock()
	delete(s.authCache, name)
	s.authMu.Unlock()
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
