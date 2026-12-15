package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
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

// User is a person who signs in: administrators manage the node in the
// web application, and other users find their shares and files there
// (ADR-0051). Anyone may be given access to shares.
type User struct {
	Name    string    `json:"name"`
	Admin   bool      `json:"admin"`
	Created time.Time `json:"created"`
	// SSO marks a user linked to the identity provider. They sign in to
	// the web application there, and their password is for shares only.
	SSO bool `json:"sso"`
	// SharePassword reports whether the user has a password for shares.
	SharePassword bool `json:"share_password"`
	// SMBPassword reports whether the user has an SMB password.
	SMBPassword bool `json:"smb_password"`
	// UID is the user's numeric id: the owner of their files over NFS and
	// SFTP, and in ACLs (ADR-0026).
	UID int64 `json:"uid"`
	// Service marks a service account: no password, and its token opens
	// the private volumes it holds (ADR-0046).
	Service bool `json:"service"`
	// SecondStep reports whether the user has a second sign-in step: an
	// authenticator app (ADR-0058).
	SecondStep bool `json:"second_step"`
	// Buckets says whether the user may make buckets over S3 (ADR-0072).
	// Administrators always may.
	Buckets bool `json:"buckets"`
}

func toUser(u systemstore.User) User {
	return User{Name: u.Name, Admin: u.Admin, Created: u.Created, SSO: u.Issuer != "", SharePassword: len(u.Hash) > 0, SMBPassword: len(u.SMB) > 0, UID: u.UID,
		Service: u.Service, SecondStep: len(u.Second) > 0, Buckets: u.Buckets}
}

type authEntry struct {
	sum     [32]byte
	expires time.Time
	user    int64 // where it signs in from is recorded on each use (ADR-0057)
	app     bool  // an app password (ADR-0058): it opens no private volumes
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
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		n, err = tx.CountUsers()
		return err
	})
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
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if n, err := tx.CountUsers(); err != nil {
			return err
		} else if n > 0 {
			return fmt.Errorf("%w: setup is already complete", ErrConflict)
		}
		_, _, err := newUser(tx, systemstore.User{Name: name, Hash: h, Admin: true, Created: s.now(), Key: newUserKey(password)})
		return err
	})
	if err != nil {
		return "", User{}, err
	}
	s.Record(ctx, Entry{Area: AreaUsers, Action: "setup", Text: "Set up TritonDrive, with administrator " + name + ".", By: name})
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
	u := systemstore.User{Name: name, Hash: h, Admin: admin, Created: time.Unix(0, s.now().UnixNano()).UTC(), Key: newUserKey(password)}
	err = s.update(ctx, func(tx systemstore.Tx) (err error) {
		_, u, err = newUser(tx, u)
		return err
	})
	if errors.Is(err, systemstore.ErrExists) {
		return User{}, fmt.Errorf("%w: user %s exists", ErrConflict, name)
	}
	if err != nil {
		return User{}, err
	}
	if admin {
		s.privateChanged(ctx) // administrators hold every private volume's key
		s.Record(ctx, Entry{Area: AreaUsers, Action: "user.add", Text: "Added administrator " + name + ".", About: name})
	} else {
		s.syncWays(ctx) // they may unlock the node (ADR-0049)
		s.Record(ctx, Entry{Area: AreaUsers, Action: "user.add", Text: "Added user " + name + ".", About: name})
	}
	return toUser(u), nil
}

// Users lists every user by name.
func (s *Server) Users(ctx context.Context) ([]User, error) {
	var out []User
	err := s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.Users()
		for _, u := range all {
			out = append(out, toUser(u))
		}
		return err
	})
	return out, err
}

// UserUpdate changes a user; nil fields are left alone.
type UserUpdate struct {
	Password *string `json:"password,omitempty"`
	Admin    *bool   `json:"admin,omitempty"`
	// Buckets lets the user make buckets over S3 (ADR-0072).
	Buckets *bool `json:"buckets,omitempty"`
}

// UpdateUser changes a user's password, role, or whether they may make
// buckets over S3. The last administrator cannot lose the role. With an
// identity provider, roles come from its group and cannot be changed here.
func (s *Server) UpdateUser(ctx context.Context, name string, u UserUpdate) error {
	var h, key []byte
	if u.Password != nil {
		var err error
		if h, err = s.hash(*u.Password); err != nil {
			return err
		}
		// A new key pair goes with the new password: private volumes'
		// keys are sealed for it again (ADR-0045).
		key = newUserKey(*u.Password)
	}
	roleChanged, bucketsChanged := false, false
	err := s.update(ctx, func(tx systemstore.Tx) error {
		roleChanged, bucketsChanged = false, false
		cur, err := tx.UserByName(name)
		if err != nil {
			return err
		}
		if u.Buckets != nil && *u.Buckets != cur.Buckets {
			if err := tx.SetUserBuckets(cur.ID, *u.Buckets); err != nil {
				return err
			}
			bucketsChanged = true
		}
		if cur.Service && (h != nil || (u.Admin != nil && *u.Admin)) {
			return invalid("%s is a service account: it has no password and cannot be an administrator", name)
		}
		if h != nil {
			if err := tx.SetUserHash(cur.ID, h); err != nil {
				return err
			}
			if err := tx.SetUserKey(cur.ID, key); err != nil {
				return err
			}
			// A new password signs out the sessions it opened. Sessions
			// from the identity provider never depended on it.
			if err := tx.DeleteSessions(systemstore.SessionFilter{UserID: cur.ID, Kind: kindPassword}); err != nil {
				return err
			}
		}
		if u.Admin == nil || *u.Admin == cur.Admin {
			return nil
		}
		if s.oidc != nil {
			return invalid("roles come from the %s group %q; change membership there", s.cfg.OIDC.Name, s.cfg.OIDC.AdminGroup)
		}
		if !*u.Admin {
			if n, err := tx.CountAdmins(); err != nil {
				return err
			} else if n <= 1 {
				return fmt.Errorf("%w: %s is the last administrator", ErrConflict, name)
			}
			if err := s.keepsAdminWay(tx, name); err != nil {
				return err
			}
			// The new role takes effect at their next sign-in.
			if err := tx.DeleteSessions(systemstore.SessionFilter{UserID: cur.ID}); err != nil {
				return err
			}
		}
		roleChanged = true
		return tx.SetUserAdmin(cur.ID, *u.Admin)
	})
	if err != nil {
		return err
	}
	s.forget(name)
	s.privateChanged(ctx)
	var said []string
	var c changes
	if h != nil {
		said = append(said, "changed "+name+"'s password")
		c.secret("Password")
	}
	if roleChanged {
		if *u.Admin {
			said = append(said, "made "+name+" an administrator")
		} else {
			said = append(said, "made "+name+" a user, not an administrator")
		}
		c.add("Administrator", yesNo(!*u.Admin), yesNo(*u.Admin))
	}
	if bucketsChanged {
		if *u.Buckets {
			said = append(said, "let "+name+" make buckets over S3")
		} else {
			said = append(said, "stopped "+name+" making buckets over S3")
		}
		c.add("May make buckets", yesNo(!*u.Buckets), yesNo(*u.Buckets))
	}
	if len(said) == 0 {
		s.unchanged(ctx)
		return nil
	}
	s.Record(ctx, Entry{Area: AreaUsers, Action: "user.change", Text: sentence(strings.Join(said, ", and ")), About: name, Changes: c})
	return nil
}

// DeleteUser removes a user and their sessions and share access. The last
// administrator cannot be deleted.
func (s *Server) DeleteUser(ctx context.Context, name string) error {
	kind := "user"
	err := s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(name)
		if err != nil {
			return err
		}
		switch {
		case u.Service:
			kind = "service account"
		case u.Admin:
			kind = "administrator"
		}
		if u.Admin {
			if n, err := tx.CountAdmins(); err != nil {
				return err
			} else if n <= 1 {
				return fmt.Errorf("%w: %s is the last administrator", ErrConflict, name)
			}
			if err := s.keepsAdminWay(tx, name); err != nil {
				return err
			}
		}
		return tx.DeleteUser(u.ID)
	})
	if err != nil {
		return err
	}
	s.forget(name)
	s.s3.forget()
	s.changes.notify()
	s.privateChanged(ctx)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "user.delete", Text: "Deleted " + kind + " " + name + ".", About: name})
	return nil
}

// check verifies a password against the stored hash, if sign-in
// protection lets it be tried (ADR-0057). Users without a password (linked
// to the identity provider, none made yet) never match.
func (s *Server) check(ctx context.Context, name, password string) (int64, User, error) {
	if err := s.refuseGuessing(ctx, name, password); err != nil {
		return 0, User{}, err
	}
	return s.verify(ctx, name, password)
}

// verify checks a password against the stored hash: a wrong one is
// counted, and where a right one came from is recorded (ADR-0057).
func (s *Server) verify(ctx context.Context, name, password string) (int64, User, error) {
	id, u, err := s.checkHash(ctx, name, password)
	if err == nil {
		s.signedInFrom(ctx, id)
	}
	return id, u, err
}

// checkHash checks a password against the stored hash, counting a wrong
// one. Where a right one came from is the caller's to record: a sign-in
// with a second step records it once the code is right (ADR-0058).
func (s *Server) checkHash(ctx context.Context, name, password string) (int64, User, error) {
	var u systemstore.User
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		u, err = tx.UserByName(name)
		return err
	})
	if errors.Is(err, systemstore.ErrNotFound) || (err == nil && len(u.Hash) == 0) {
		// Spend the same time as a real check, so timing does not reveal
		// which names exist.
		checkDummy(password)
		s.wrongPassword(ctx, name, password)
		return 0, User{}, ErrDenied
	}
	if err != nil {
		return 0, User{}, err
	}
	if bcrypt.CompareHashAndPassword(u.Hash, []byte(password)) != nil {
		s.wrongPassword(ctx, name, password)
		return 0, User{}, ErrDenied
	}
	return u.ID, toUser(u), nil
}

var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not a real password"), bcrypt.MinCost)

// checkDummy spends the time of a password check.
func checkDummy(password string) { bcrypt.CompareHashAndPassword(dummyHash, []byte(password)) }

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

// Login signs a user in to the web application with a password and
// returns a session token. Administrators manage the node; other users see
// their shares and their files (ADR-0051). Service accounts have no
// password. With an identity provider, password sign-in is off. Someone
// with a second step, or who must set one up, gets a *NeedSecondStep
// (ADR-0058): FinishSignIn signs them in once their code is right.
func (s *Server) Login(ctx context.Context, name, password string) (string, User, error) {
	if s.oidc != nil {
		return "", User{}, fmt.Errorf("%w: password sign-in is off; sign in with %s", ErrDenied, s.cfg.OIDC.Name)
	}
	name = strings.ToLower(name)
	if err := s.refuseGuessing(ctx, name, password); err != nil {
		return "", User{}, err
	}
	id, u, err := s.checkHash(ctx, name, password)
	if err != nil {
		return "", User{}, err
	}
	if err := s.needsSecond(ctx, id, password); err != nil {
		// Signed in once their code is right.
		s.unchanged(ctx)
		return "", User{}, err
	}
	s.signedInFrom(ctx, id)
	tok, err := s.newSession(ctx, id, kindPassword, s.now())
	if err != nil {
		return "", User{}, err
	}
	s.signedIn(ctx, u.Name, password)
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-in", Text: "Signed in with a password.", By: u.Name})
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
	ttl := sessionTTL
	if kind != kindPassword {
		ttl = ssoSessionTTL
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if err := tx.DeleteSessions(systemstore.SessionFilter{ExpiredBefore: now}); err != nil {
			return err
		}
		return tx.CreateSession(systemstore.Session{TokenHash: sum, UserID: userID, Expires: now.Add(ttl), Kind: kind, Authed: authed,
			Created: now, Used: now, Address: peerAddress(ctx), Agent: peerAgent(ctx)})
	})
	return tok, err
}

// session looks a session up. It is a read, so requests check their
// sessions in parallel; a password session past half its life is extended
// with a short write, and its last use and address are written every
// touchEvery (ADR-0057).
func (s *Server) session(ctx context.Context, token string) (User, string, time.Time, error) {
	sum := sha256.Sum256([]byte(token))
	var sess systemstore.Session
	var su systemstore.User
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		sess, su, err = tx.Session(sum[:])
		return err
	})
	now := s.now()
	if errors.Is(err, systemstore.ErrNotFound) || (err == nil && sess.Expires.Before(now)) {
		return User{}, "", time.Time{}, ErrDenied
	}
	if err != nil {
		return User{}, "", time.Time{}, err
	}
	extend := sess.Kind == kindPassword && sess.Expires.Sub(now) < sessionTTL/2
	touch := now.Sub(sess.Used) >= touchEvery
	if extend || touch {
		addr := peerAddress(ctx)
		if addr == "" {
			addr = sess.Address
		}
		s.update(ctx, func(tx systemstore.Tx) error {
			if extend {
				if err := tx.SetSessionExpiry(sum[:], now.Add(sessionTTL)); err != nil {
					return err
				}
			}
			if touch {
				return tx.TouchSession(sum[:], now, addr)
			}
			return nil
		})
	}
	return toUser(su), sess.Kind, sess.Authed, nil
}

// Session returns the user a session token belongs to. Administrators
// manage the node; other users see only their own shares.
func (s *Server) Session(ctx context.Context, token string) (User, error) {
	u, _, _, err := s.session(ctx, token)
	return u, err
}

// ChangePassword changes the signed-in user's own password, which they
// prove with their current one (ADR-0051). Their copies of private
// volumes' keys are sealed again for the new password, so the volumes
// still open with it -- those locked now too. Every session of theirs that
// a password made ends, this one too; the token returned is a new one for
// this browser. With an identity provider, passwords are changed there.
func (s *Server) ChangePassword(ctx context.Context, token, current, password string) (string, User, error) {
	if s.oidc != nil {
		return "", User{}, plainError{"You sign in with " + s.cfg.OIDC.Name + ": change your password there. Your share password is made under Share password.", ErrConflict}
	}
	me, _, _, err := s.session(ctx, token)
	if err != nil {
		return "", User{}, err
	}
	if current == password {
		return "", User{}, plainError{"The new password is the one you have now. Choose another.", ErrInvalid}
	}
	h, err := s.hash(password)
	if err != nil {
		return "", User{}, err
	}
	id, _, err := s.check(ctx, me.Name, current)
	if errors.Is(err, ErrDenied) {
		return "", User{}, plainError{"Your current password is wrong.", ErrDenied}
	}
	if err != nil {
		return "", User{}, err
	}
	var was systemstore.User
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { was, err = tx.UserByID(id); return err }); err != nil {
		return "", User{}, err
	}
	// The old key pair opens this user's copies; the new one is what they
	// are sealed for from now on.
	old, hadKey := userKey(was.Key)
	var oldPriv []byte
	if hadKey {
		s.kdfRun(func() []byte { oldPriv, err = old.Private(current); return nil })
		if err != nil {
			return "", User{}, err
		}
		defer clear(oldPriv)
	}
	raw := s.kdfRun(func() []byte { return newUserKey(password) })
	nk, _ := userKey(raw)
	holder := userHolder(me.Name)
	sum := sha256.Sum256([]byte(token))
	resealed := 0
	err = s.update(ctx, func(tx systemstore.Tx) error {
		resealed = 0
		cur, err := tx.UserByID(id)
		if err != nil {
			return err
		}
		if !bytes.Equal(cur.Hash, was.Hash) {
			return plainError{"Your password was changed a moment ago. Sign in again.", ErrConflict}
		}
		if err := tx.SetUserHash(id, h); err != nil {
			return err
		}
		if err := tx.SetUserKey(id, raw); err != nil {
			return err
		}
		if hadKey {
			copies, err := tx.VolumeKeys("")
			if err != nil {
				return err
			}
			for _, c := range copies {
				if c.Holder != holder || !bytes.Equal(c.Public, old.Public) {
					continue
				}
				key, err := keys.OpenSealed(oldPriv, c.Sealed, volumeKeyAAD(c.Volume, c.Key, c.Holder))
				if err != nil {
					// Left for syncVolume to drop, as a copy for an old
					// key pair is.
					s.log.Warn("a copy of a private volume's key does not open", "volume", c.Volume, "key", c.Key, "holder", c.Holder, "err", err)
					continue
				}
				c.Sealed, err = keys.SealFor(nk.Public, key, volumeKeyAAD(c.Volume, c.Key, c.Holder))
				clear(key)
				if err != nil {
					return fmt.Errorf("sealing %s's key for %s: %w", c.Volume, holder, err)
				}
				c.Public, c.Created = slices.Clone(nk.Public), s.now()
				if err := tx.PutVolumeKey(c); err != nil {
					return err
				}
				resealed++
			}
		}
		if err := tx.DeleteSession(sum[:]); err != nil {
			return err
		}
		return tx.DeleteSessions(systemstore.SessionFilter{UserID: id, Kind: kindPassword})
	})
	if err != nil {
		return "", User{}, err
	}
	s.forget(me.Name)
	s.privateChanged(ctx)
	s.log.Info("a user changed their password", "user", me.Name, "private_volume_keys", resealed)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "password.change", Text: "Changed their password.", Changes: []Change{{What: "Password"}}})
	tok, err := s.newSession(ctx, id, kindPassword, s.now())
	if err != nil {
		return "", User{}, err
	}
	u, _, _, err := s.session(ctx, tok)
	return tok, u, err
}

// Logout ends a session.
func (s *Server) Logout(ctx context.Context, token string) error {
	sum := sha256.Sum256([]byte(token))
	name := ""
	err := s.update(ctx, func(tx systemstore.Tx) error {
		name = ""
		if _, u, err := tx.Session(sum[:]); err == nil {
			name = u.Name
		} else if !errors.Is(err, systemstore.ErrNotFound) {
			return err
		}
		return tx.DeleteSession(sum[:])
	})
	if err != nil {
		return err
	}
	if name == "" {
		s.unchanged(ctx) // signed out already
		return nil
	}
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-out", Text: "Signed out.", By: name})
	return nil
}

// endOtherSessions signs out sessions made the other way, for when the
// node switched between passwords and an identity provider.
func (s *Server) endOtherSessions(ctx context.Context) error {
	other := kindSSO
	if s.oidc != nil {
		other = kindPassword
	}
	return s.update(ctx, func(tx systemstore.Tx) error { return tx.DeleteSessions(systemstore.SessionFilter{Kind: other}) })
}

// Authenticate implements adapter.Directory for share sign-in. A correct
// password is remembered briefly, since WebDAV clients send it with every
// request and bcrypt is deliberately slow. Sign-in protection (ADR-0057)
// refuses even a remembered one from an address that guessed too much.
// App passwords work too, and only they for someone with a second step
// (ADR-0058); they open no private volumes.
func (s *Server) Authenticate(ctx context.Context, name, password string) error {
	if err := s.refuseGuessing(ctx, name, password); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(name + "\x00" + password))
	now := s.now()
	s.authMu.Lock()
	e, ok := s.authCache[name]
	s.authMu.Unlock()
	if ok && now.Before(e.expires) && subtle.ConstantTimeCompare(e.sum[:], sum[:]) == 1 {
		s.signedInFrom(ctx, e.user)
		if !e.app && (s.priv.anyLocked.Load() || s.Locked()) {
			s.signedIn(ctx, name, password)
		}
		return nil
	}
	id, app, err := s.verifyShare(ctx, name, password)
	if err != nil {
		if errors.Is(err, ErrDenied) {
			return adapter.ErrDenied
		}
		return err
	}
	s.authMu.Lock()
	s.authCache[name] = authEntry{sum: sum, expires: now.Add(authTTL), user: id, app: app}
	s.authMu.Unlock()
	if !app {
		s.signedIn(ctx, name, password)
	}
	return nil
}

// forget drops a user's remembered share password.
func (s *Server) forget(name string) {
	s.authMu.Lock()
	delete(s.authCache, name)
	s.authMu.Unlock()
}
