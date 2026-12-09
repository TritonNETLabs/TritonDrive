package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/guard"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Sign-in protection (ADR-0057). Every password TritonDrive checks -- the
// web app's sign-in, unlocking after a restart, WebDAV, SFTP, opening a
// private volume, and a password asked for again -- goes through package
// guard first: an address that guessed too much is refused, and so is an
// account's new place while someone guesses its password. The places an
// account signed in from are kept in the system database for placeKnown;
// what the guard counts is kept in memory. SMB and S3 aren't counted: their
// secrets are TritonDrive's random ones, and Samba checks SMB's itself.

const (
	// placeKnown is how long an address or a browser an account signed in
	// from stays one of its places.
	placeKnown = 30 * 24 * time.Hour
	// placeWrite is how often a place still in use is written again.
	placeWrite = time.Hour
	// touchEvery is how often a session's last use is written.
	touchEvery = 5 * time.Minute
)

// signIns is what the server keeps for sign-in protection.
type signIns struct {
	guard *guard.Guard
	mu    sync.Mutex
	// written is when each user's place was last written, to skip writes.
	written map[placeOf]time.Time
}

type placeOf struct {
	user  int64
	place string
}

func (s *Server) initSignIns() error {
	s.signins.guard = guard.New(s.cfg.Now)
	s.signins.written = map[placeOf]time.Time{}
	s.signins.guard.OnRefuse = func(e guard.Event) {
		until := e.Until.UTC().Format("15:04 UTC")
		if e.Address != "" {
			s.log.Warn("sign-in: an address is blocked after many wrong passwords", "address", e.Address, "user", e.Name,
				"protocol", e.Protocol, "until", e.Until.Format(time.RFC3339))
			s.recordByNode(Entry{Area: AreaSignIns, Action: "sign-in-protection.block",
				Text: "Blocked " + e.Address + " after many wrong passwords, until " + until + ".", About: e.Name})
		} else {
			s.log.Warn("sign-in: an account refuses new places after many wrong passwords", "user", e.Name,
				"protocol", e.Protocol, "until", e.Until.Format(time.RFC3339))
			s.recordByNode(Entry{Area: AreaSignIns, Action: "sign-in-protection.protect",
				Text: "Refusing sign-ins to " + e.Name + " from new places after many wrong passwords, until " + until + ".", About: e.Name})
		}
		s.alertsNow()
	}
	return s.metrics.Register(signInCollector{s.signins.guard})
}

// places names the places a peer signs in from: its address, by the
// guard's place, and its browser.
func places(p adapter.Peer) []string {
	var out []string
	if p.Addr.IsValid() {
		out = append(out, "a:"+guard.Show(guard.Place(p.Addr)))
	}
	if p.Browser != "" {
		sum := sha256.Sum256([]byte(p.Browser))
		out = append(out, "b:"+hex.EncodeToString(sum[:16]))
	}
	return out
}

// attempt is a sign-in with a password, as the guard counts it.
func attempt(ctx context.Context, name, password string) (guard.Attempt, adapter.Peer) {
	p, _ := adapter.PeerOf(ctx)
	return guard.Attempt{Addr: p.Addr, Name: strings.ToLower(name), Protocol: p.Protocol, Password: password}, p
}

// refuseGuessing refuses a sign-in before its password is checked, after
// many wrong ones (adapter.TooManyError).
func (s *Server) refuseGuessing(ctx context.Context, name, password string) error {
	a, p := attempt(ctx, name, password)
	if r, ok := s.signins.guard.Check(a, func() bool { return s.knowsPlace(ctx, name, p) }); !ok {
		return &adapter.TooManyError{Wait: r.Wait, Account: r.Account}
	}
	return nil
}

// wrongPassword counts a wrong password.
func (s *Server) wrongPassword(ctx context.Context, name, password string) {
	a, p := attempt(ctx, name, password)
	s.signins.guard.Failed(a, func() bool { return s.knowsPlace(ctx, name, p) })
}

// knowsPlace says whether an account signed in from the peer's address or
// browser lately.
func (s *Server) knowsPlace(ctx context.Context, name string, p adapter.Peer) bool {
	ps := places(p)
	if len(ps) == 0 || name == "" {
		return false
	}
	var known bool
	err := s.view(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(name)
		if err != nil {
			return err
		}
		known, err = tx.KnowsPlace(u.ID, ps, s.now().Add(-placeKnown))
		return err
	})
	if err != nil && !errors.Is(err, systemstore.ErrNotFound) {
		s.log.Warn("sign-in: looking up where an account signed in from", "user", name, "err", err)
	}
	return known
}

// signedInFrom records the peer's places as the user's, after a right
// password.
func (s *Server) signedInFrom(ctx context.Context, userID int64) {
	p, _ := adapter.PeerOf(ctx)
	now := s.now()
	var due []string
	s.signins.mu.Lock()
	for _, pl := range places(p) {
		k := placeOf{userID, pl}
		if now.Sub(s.signins.written[k]) >= placeWrite {
			s.signins.written[k] = now
			due = append(due, pl)
		}
	}
	if len(s.signins.written) > 100000 {
		clear(s.signins.written) // only saves writes
	}
	s.signins.mu.Unlock()
	if len(due) == 0 {
		return
	}
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.AddPlaces(userID, due, now, now.Add(-placeKnown)) }); err != nil {
		s.log.Warn("sign-in: recording where an account signed in from", "err", err)
	}
}

// ---- Sessions -----------------------------------------------------------------------

// SessionInfo is one of someone's sessions: a browser signed in.
type SessionInfo struct {
	// ID names the session; it can't be used to sign in.
	ID string `json:"id"`
	// Kind is how it began: password, sso, or link (a sign-in link).
	Kind    string     `json:"kind"`
	Created *time.Time `json:"created,omitempty"`
	Used    *time.Time `json:"used,omitempty"`
	Expires time.Time  `json:"expires"`
	Address string     `json:"address"`
	// Agent is the browser's User-Agent, for the web app to name it.
	Agent string `json:"agent"`
	// Current is the session asking.
	Current bool `json:"current"`
}

func sessionID(hash []byte) string { return base64.RawURLEncoding.EncodeToString(hash[:12]) }

func when(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Sessions lists the signed-in user's sessions that haven't ended, the
// latest used first.
func (s *Server) Sessions(ctx context.Context, token string) ([]SessionInfo, error) {
	me, err := s.sessionUser(ctx, token)
	if err != nil {
		return nil, err
	}
	cur := sha256.Sum256([]byte(token))
	var list []systemstore.Session
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { list, err = tx.Sessions(me); return err }); err != nil {
		return nil, err
	}
	now := s.now()
	out := []SessionInfo{}
	for _, x := range list {
		if x.Expires.Before(now) {
			continue
		}
		out = append(out, SessionInfo{ID: sessionID(x.TokenHash), Kind: x.Kind, Created: when(x.Created), Used: when(x.Used),
			Expires: x.Expires, Address: x.Address, Agent: x.Agent, Current: string(x.TokenHash) == string(cur[:])})
	}
	return out, nil
}

// SignOut ends one of the signed-in user's sessions. It says whether that
// was the session asking.
func (s *Server) SignOut(ctx context.Context, token, id string) (bool, error) {
	me, err := s.sessionUser(ctx, token)
	if err != nil {
		return false, err
	}
	cur := sha256.Sum256([]byte(token))
	var current bool
	var gone systemstore.Session
	err = s.update(ctx, func(tx systemstore.Tx) error {
		list, err := tx.Sessions(me)
		if err != nil {
			return err
		}
		for _, x := range list {
			if sessionID(x.TokenHash) == id {
				current, gone = string(x.TokenHash) == string(cur[:]), x
				return tx.DeleteSession(x.TokenHash)
			}
		}
		return fmt.Errorf("%w: that session has ended already", ErrNotFound)
	})
	if err != nil {
		return false, err
	}
	switch {
	case current:
		s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-out", Text: "Signed out."})
	case gone.Address != "":
		s.Record(ctx, Entry{Area: AreaSignIns, Action: "session.sign-out", Text: "Signed out a session from " + gone.Address + "."})
	default:
		s.Record(ctx, Entry{Area: AreaSignIns, Action: "session.sign-out", Text: "Signed out a session."})
	}
	return current, nil
}

// SignOutElsewhere ends the signed-in user's other sessions, and says how
// many there were.
func (s *Server) SignOutElsewhere(ctx context.Context, token string) (int, error) {
	me, err := s.sessionUser(ctx, token)
	if err != nil {
		return 0, err
	}
	cur := sha256.Sum256([]byte(token))
	n := 0
	err = s.update(ctx, func(tx systemstore.Tx) error {
		list, err := tx.Sessions(me)
		if err != nil {
			return err
		}
		for _, x := range list {
			if string(x.TokenHash) != string(cur[:]) {
				if err := tx.DeleteSession(x.TokenHash); err != nil {
					return err
				}
				n++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if n == 0 {
		s.unchanged(ctx)
		return 0, nil
	}
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "session.sign-out", Text: "Signed out everywhere else: " + count(n, "session", "sessions") + "."})
	return n, nil
}

// SignOutEverywhere ends every session of a user, for an administrator:
// the person signs in again. Their shares' passwords still work.
func (s *Server) SignOutEverywhere(ctx context.Context, name string) (int, error) {
	n := 0
	err := s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(name)
		if errors.Is(err, systemstore.ErrNotFound) {
			return fmt.Errorf("%w: user %s", ErrNotFound, name)
		}
		if err != nil {
			return err
		}
		list, err := tx.Sessions(u.ID)
		if err != nil {
			return err
		}
		now := s.now()
		for _, x := range list {
			if !x.Expires.Before(now) {
				n++
			}
		}
		if len(list) == 0 {
			return nil
		}
		return tx.DeleteSessions(systemstore.SessionFilter{UserID: u.ID})
	})
	if err == nil {
		s.log.Info("a user was signed out everywhere", "user", name, "sessions", n)
		s.Record(ctx, Entry{Area: AreaSignIns, Action: "session.sign-out", Text: "Signed " + name + " out everywhere: " + count(n, "session", "sessions") + ".", About: name})
	}
	return n, err
}

// sessionUser returns the id of the user a session belongs to.
func (s *Server) sessionUser(ctx context.Context, token string) (int64, error) {
	sum := sha256.Sum256([]byte(token))
	var id int64
	err := s.view(ctx, func(tx systemstore.Tx) error {
		sess, _, err := tx.Session(sum[:])
		if err == nil && sess.Expires.Before(s.now()) {
			err = systemstore.ErrNotFound
		}
		id = sess.UserID
		return err
	})
	if errors.Is(err, systemstore.ErrNotFound) {
		return 0, ErrDenied
	}
	return id, err
}

// peerAddress is where a session is used from, as kept with it.
func peerAddress(ctx context.Context) string {
	if p, ok := adapter.PeerOf(ctx); ok && p.Addr.IsValid() {
		return p.Addr.Unmap().String()
	}
	return ""
}

// peerAgent is the browser's User-Agent, as kept with a session.
func peerAgent(ctx context.Context) string {
	p, _ := adapter.PeerOf(ctx)
	return clip(p.Agent, 300)
}

// ---- What administrators see ------------------------------------------------------

// SignInProtection is what sign-in protection refuses, and the latest
// sign-ins that went wrong.
type SignInProtection struct {
	Blocked   []guard.Blocked   `json:"blocked"`
	Protected []guard.Protected `json:"protected"`
	Recent    []guard.Try       `json:"recent"`
	Limits    SignInLimits      `json:"limits"`
}

// SignInLimits are the guard's limits, for the web app to explain.
type SignInLimits struct {
	Tries          int `json:"tries"`
	WindowMinutes  int `json:"window_minutes"`
	BlockMinutes   int `json:"block_minutes"`
	ProtectMinutes int `json:"protect_minutes"`
	PlaceDays      int `json:"place_days"`
}

// SignInProtection reports what sign-in protection refuses now.
func (s *Server) SignInProtection() SignInProtection {
	bs, ps := s.signins.guard.Refusing()
	if bs == nil {
		bs = []guard.Blocked{}
	}
	if ps == nil {
		ps = []guard.Protected{}
	}
	rs := s.signins.guard.Recent()
	if rs == nil {
		rs = []guard.Try{}
	}
	return SignInProtection{Blocked: bs, Protected: ps, Recent: rs, Limits: SignInLimits{
		Tries: guard.Tries, WindowMinutes: int(guard.Window / time.Minute), BlockMinutes: int(guard.Block / time.Minute),
		ProtectMinutes: int(guard.Protect / time.Minute), PlaceDays: int(placeKnown / (24 * time.Hour))}}
}

// Unblock lets an address sign in again, forgetting its wrong passwords.
// by is the administrator, for the log.
func (s *Server) Unblock(ctx context.Context, address, by string) error {
	p, ok := guard.ParsePlace(strings.TrimSpace(address))
	if !ok {
		return invalid("%q is not an address", address)
	}
	if !s.signins.guard.Unblock(p) {
		return fmt.Errorf("%w: no wrong passwords from %s", ErrNotFound, guard.Show(p))
	}
	s.log.Info("sign-in: an administrator unblocked an address", "address", guard.Show(p), "by", by)
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-in-protection.unblock", Text: "Unblocked " + guard.Show(p) + "."})
	return nil
}

// LiftProtection lets an account take sign-ins from anywhere again,
// forgetting its wrong passwords. by is the administrator, for the log.
func (s *Server) LiftProtection(ctx context.Context, name, by string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if !s.signins.guard.Lift(name) {
		return fmt.Errorf("%w: no wrong passwords for %s", ErrNotFound, name)
	}
	s.log.Info("sign-in: an administrator lifted an account's protection", "user", name, "by", by)
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-in-protection.lift", Text: "Let " + name + " sign in from new places again.", About: name})
	return nil
}

// signInAlert is the alert while addresses are blocked or accounts refuse
// new places (ADR-0050): a warning, sent once.
func (s *Server) signInAlert() (alertCond, bool) {
	bs, ps := s.signins.guard.Refusing()
	if len(bs) == 0 && len(ps) == 0 {
		return alertCond{}, false
	}
	var text []string
	if len(bs) > 0 {
		var as []string
		for _, b := range bs {
			as = append(as, b.Address)
		}
		text = append(text, "Blocked after many wrong passwords: "+upTo(as, 5)+".")
	}
	if len(ps) > 0 {
		var ns []string
		for _, p := range ps {
			ns = append(ns, p.Name)
		}
		text = append(text, "Refusing sign-ins from new places, while someone guesses their password: "+upTo(ns, 5)+".")
	}
	text = append(text, "Settings lists them under Sign-in protection, where you can lift each.")
	return alertCond{key: "sign-in", kind: "sign-in", page: "settings", title: "Someone is guessing passwords",
		text: strings.Join(text, " "), fixed: "No address or account is refused for wrong passwords any more"}, true
}

// upTo writes up to n names, and how many more.
func upTo(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:n], ", "), len(names)-n)
}

// ---- Metrics ----------------------------------------------------------------------

var (
	signInWrongDesc     = desc("signin_wrong_passwords_total", "Wrong passwords, by protocol (ADR-0057).", "protocol")
	signInRefusedDesc   = desc("signin_refused_total", "Sign-ins refused after many wrong passwords, before their password was checked (ADR-0057).", "protocol")
	signInBlockedDesc   = desc("signin_blocked_addresses", "Addresses blocked after many wrong passwords (ADR-0057).")
	signInProtectedDesc = desc("signin_protected_accounts", "Accounts refusing sign-ins from new places after many wrong passwords (ADR-0057).")
)

type signInCollector struct{ g *guard.Guard }

func (c signInCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- signInWrongDesc
	ch <- signInRefusedDesc
	ch <- signInBlockedDesc
	ch <- signInProtectedDesc
}

func (c signInCollector) Collect(ch chan<- prometheus.Metric) {
	for proto, n := range c.g.Counts() {
		if proto == "" {
			proto = "other"
		}
		ch <- prometheus.MustNewConstMetric(signInWrongDesc, prometheus.CounterValue, float64(n.Wrong), proto)
		ch <- prometheus.MustNewConstMetric(signInRefusedDesc, prometheus.CounterValue, float64(n.Refused), proto)
	}
	bs, ps := c.g.Refusing()
	ch <- prometheus.MustNewConstMetric(signInBlockedDesc, prometheus.GaugeValue, float64(len(bs)))
	ch <- prometheus.MustNewConstMetric(signInProtectedDesc, prometheus.GaugeValue, float64(len(ps)))
}
