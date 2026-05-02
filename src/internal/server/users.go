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
	sessionTTL  = 7 * 24 * time.Hour
	authTTL     = 5 * time.Minute
)

// User is a person who signs in: administrators use the web application,
// and anyone may be given access to shares.
type User struct {
	Name    string    `json:"name"`
	Admin   bool      `json:"admin"`
	Created time.Time `json:"created"`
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

// SetupNeeded reports whether the node has no users yet.
func (s *Server) SetupNeeded(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n == 0, err
}

// Setup creates the first administrator and signs them in. It works only
// while the node has no users.
func (s *Server) Setup(ctx context.Context, name, password string) (string, User, error) {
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

// CreateUser adds a user.
func (s *Server) CreateUser(ctx context.Context, name, password string, admin bool) (User, error) {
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
	return User{Name: name, Admin: admin, Created: time.Unix(0, now.UnixNano()).UTC()}, nil
}

// Users lists every user by name.
func (s *Server) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, admin, created FROM users ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var created int64
		if err := rows.Scan(&u.Name, &u.Admin, &created); err != nil {
			return nil, err
		}
		u.Created = time.Unix(0, created).UTC()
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
// cannot lose the role.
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
	var admin bool
	if err := tx.QueryRowContext(ctx, `SELECT admin FROM users WHERE name = ?`, name).Scan(&admin); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: user %s", ErrNotFound, name)
	} else if err != nil {
		return err
	}
	if h != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET hash = ? WHERE name = ?`, h, name); err != nil {
			return err
		}
		// Changing a password signs the user out everywhere.
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = (SELECT id FROM users WHERE name = ?)`, name); err != nil {
			return err
		}
	}
	if u.Admin != nil && *u.Admin != admin {
		if !*u.Admin {
			if n, err := s.admins(ctx, tx); err != nil {
				return err
			} else if n <= 1 {
				return fmt.Errorf("%w: %s is the last administrator", ErrConflict, name)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET admin = ? WHERE name = ?`, *u.Admin, name); err != nil {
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

// check verifies a password against the stored hash.
func (s *Server) check(ctx context.Context, name, password string) (int64, User, error) {
	var id, created int64
	var h []byte
	u := User{Name: name}
	err := s.db.QueryRowContext(ctx, `SELECT id, hash, admin, created FROM users WHERE name = ?`, name).Scan(&id, &h, &u.Admin, &created)
	if errors.Is(err, sql.ErrNoRows) {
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
	u.Created = time.Unix(0, created).UTC()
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

// Login signs an administrator in to the web application and returns a
// session token. Share-only users sign in to shares, not here.
func (s *Server) Login(ctx context.Context, name, password string) (string, User, error) {
	id, u, err := s.check(ctx, strings.ToLower(name), password)
	if err != nil {
		return "", User{}, err
	}
	if !u.Admin {
		return "", User{}, fmt.Errorf("%w: %s is not an administrator", ErrDenied, name)
	}
	tok, sum, err := newToken()
	if err != nil {
		return "", User{}, err
	}
	now := s.now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires < ?`, now.UnixNano()); err != nil {
		return "", User{}, err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO sessions (token, user_id, expires) VALUES (?, ?, ?)`, sum, id, now.Add(sessionTTL).UnixNano()); err != nil {
		return "", User{}, err
	}
	return tok, u, nil
}

// Session returns the administrator a session token belongs to, extending
// the session when it is past half its life.
func (s *Server) Session(ctx context.Context, token string) (User, error) {
	sum := sha256.Sum256([]byte(token))
	var u User
	var expires, created int64
	err := s.db.QueryRowContext(ctx, `SELECT u.name, u.admin, u.created, s.expires FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token = ?`,
		sum[:]).Scan(&u.Name, &u.Admin, &created, &expires)
	now := s.now()
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (expires < now.UnixNano() || !u.Admin)) {
		return User{}, ErrDenied
	}
	if err != nil {
		return User{}, err
	}
	if time.Duration(expires-now.UnixNano()) < sessionTTL/2 {
		s.db.ExecContext(ctx, `UPDATE sessions SET expires = ? WHERE token = ?`, now.Add(sessionTTL).UnixNano(), sum[:])
	}
	u.Created = time.Unix(0, created).UTC()
	return u, nil
}

// Logout ends a session.
func (s *Server) Logout(ctx context.Context, token string) error {
	sum := sha256.Sum256([]byte(token))
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, sum[:])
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
