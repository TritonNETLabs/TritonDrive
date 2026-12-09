package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"

	"github.com/TritonNETLabs/TritonDrive/src/internal/auth/totp"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// A second sign-in step (ADR-0058). Someone who signs in with a password
// may add an authenticator app: then the web app's sign-in asks for its
// code after the password, or one of ten recovery codes, each used once.
// The app's secret is sealed at rest like every secret, so codes are
// checked only once the node is unlocked: after a restart the password
// unlocks it as before, and the code is asked before they are signed in.
//
// WebDAV and SFTP can't ask for a code. They take app passwords: random
// ones a person makes for each app or device, kept as hashes. Someone with
// a second step signs in to them with app passwords only. App passwords
// don't open private volumes or unlock the node: those keys come from the
// password itself (ADR-0045).
//
// An administrator may require a second step of administrators or of
// everyone: someone without one sets it up as they sign in. A sign-in link
// (tritond login-link) skips the step: it is how an administrator who lost
// their phone and codes gets back in.

const (
	// pendingTTL is how long a sign-in waits for its code.
	pendingTTL = 5 * time.Minute
	// codeTries is how many wrong codes a sign-in takes before the
	// password is asked again.
	codeTries = 5
	// setupTTL is how long a new secret waits for its first code.
	setupTTL = 10 * time.Minute
	// recoveryCount is how many recovery codes a person gets.
	recoveryCount = 10
	// maxAppPasswords is how many app passwords one person keeps.
	maxAppPasswords = 50
	// maxPending is how many sign-ins may wait for their codes at once.
	maxPending = 10000
	// secondIssuer names TritonDrive in the authenticator app.
	secondIssuer = "TritonDrive"
	// settingSecondRequired holds who must use a second step: admins or
	// everyone; nobody when missing.
	settingSecondRequired = "sign_in.second_step_required"
)

// Who must use a second step.
const (
	RequireNobody   = "off"
	RequireAdmins   = "admins"
	RequireEveryone = "everyone"
)

// NeedSecondStep is a sign-in's answer when the password is right and a
// code is still needed: Pending names the sign-in for FinishSignIn. Setup
// says the person must first add the step, as an administrator requires
// (SignInSetup).
type NeedSecondStep struct {
	Pending string
	Setup   bool
}

func (e *NeedSecondStep) Error() string { return "a second sign-in step is needed" }

// ErrStartAgain means a sign-in waiting for its code ended -- too many
// wrong codes, or too long -- and the password is asked again.
var ErrStartAgain = errors.New("sign in again")

// SecondStepSetup is what a person adds to their authenticator app: the
// QR code, or the secret typed in.
type SecondStepSetup struct {
	Secret string `json:"secret"`
	URI    string `json:"uri"`
	// QR is the QR code of URI, as a PNG data URL.
	QR string `json:"qr"`
}

// SecondStepStatus is someone's second step, for their settings.
type SecondStepStatus struct {
	On           bool `json:"on"`
	RecoveryLeft int  `json:"recovery_left"`
	// Required says an administrator requires it of them: they can't turn
	// it off.
	Required bool `json:"required"`
}

// AppPasswordInfo is one of someone's app passwords, without the password.
type AppPasswordInfo struct {
	ID      int64      `json:"id"`
	Name    string     `json:"name"`
	Created time.Time  `json:"created"`
	Used    *time.Time `json:"used,omitempty"`
	Address string     `json:"address,omitempty"`
}

// pendingSignIn is a sign-in whose password was right, waiting for its
// code. It keeps the password: once the code comes, it opens the person's
// private volumes, as a sign-in does.
type pendingSignIn struct {
	user     int64
	name     string
	password []byte
	setup    bool
	secret   []byte // a new secret, while setting up
	expires  time.Time
	wrong    int
}

type enrollment struct {
	secret  []byte
	expires time.Time
}

// secondSteps is what the server keeps in memory for second steps.
type secondSteps struct {
	mu        sync.Mutex
	pending   map[[32]byte]*pendingSignIn
	enrolling map[int64]enrollment
}

// secondRequired says whether u must have a second step.
func (s *Server) secondRequired(ctx context.Context, u systemstore.User) (bool, error) {
	if u.Service || s.oidc != nil {
		return false, nil
	}
	who, err := s.SecondStepRequired(ctx)
	switch {
	case err != nil:
		return false, err
	case who == RequireEveryone:
		return true, nil
	case who == RequireAdmins:
		return u.Admin, nil
	}
	return false, nil
}

// needsSecond holds a sign-in whose password was right for its second
// step, when the user has one or must set one up: NeedSecondStep. nil if
// they are signed in at once.
func (s *Server) needsSecond(ctx context.Context, id int64, password string) error {
	var u systemstore.User
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByID(id); return err }); err != nil {
		return err
	}
	setup := len(u.Second) == 0
	if setup {
		need, err := s.secondRequired(ctx, u)
		if err != nil || !need {
			return err
		}
	}
	tok, sum, err := newToken()
	if err != nil {
		return err
	}
	now := s.now()
	s.second.mu.Lock()
	defer s.second.mu.Unlock()
	for k, p := range s.second.pending {
		if now.After(p.expires) {
			clear(p.password)
			delete(s.second.pending, k)
		}
	}
	if len(s.second.pending) >= maxPending {
		return plainError{"Too many sign-ins are waiting for their codes. Try again in a few minutes.", ErrUnavailable}
	}
	s.second.pending[[32]byte(sum)] = &pendingSignIn{user: id, name: u.Name, password: []byte(password), setup: setup, expires: now.Add(pendingTTL)}
	return &NeedSecondStep{Pending: tok, Setup: setup}
}

// pendingFor returns the sign-in pending names, or ErrStartAgain.
func (s *Server) pendingFor(pending string) (*pendingSignIn, [32]byte, error) {
	sum := sha256.Sum256([]byte(pending))
	s.second.mu.Lock()
	defer s.second.mu.Unlock()
	p := s.second.pending[sum]
	if p == nil {
		return nil, sum, plainError{"This sign-in has ended. Sign in again.", ErrStartAgain}
	}
	if s.now().After(p.expires) {
		clear(p.password)
		delete(s.second.pending, sum)
		return nil, sum, plainError{"This sign-in took too long. Sign in again.", ErrStartAgain}
	}
	return p, sum, nil
}

// SignInSetup gives someone who must add a second step as they sign in a
// new secret for their app. Asked again, it gives the same one.
func (s *Server) SignInSetup(ctx context.Context, pending string) (SecondStepSetup, error) {
	p, _, err := s.pendingFor(pending)
	if err != nil {
		return SecondStepSetup{}, err
	}
	s.second.mu.Lock()
	if !p.setup {
		s.second.mu.Unlock()
		return SecondStepSetup{}, fmt.Errorf("%w: this sign-in needs a code, not a new app", ErrInvalid)
	}
	if p.secret == nil {
		p.secret = totp.NewSecret()
	}
	secret := p.secret
	s.second.mu.Unlock()
	return setupFor(p.name, secret)
}

// FinishSignIn finishes a sign-in waiting for its second step, with a code
// from the person's app or a recovery code. For someone setting the step
// up, the first code of their new secret turns it on, and their recovery
// codes are returned. Wrong codes count as wrong passwords (ADR-0057);
// after codeTries the password is asked again: ErrStartAgain.
func (s *Server) FinishSignIn(ctx context.Context, pending, code string) (string, User, []string, error) {
	p, sum, err := s.pendingFor(pending)
	if err != nil {
		return "", User{}, nil, err
	}
	guess := "code:" + strings.TrimSpace(code)
	if err := s.refuseGuessing(ctx, p.name, guess); err != nil {
		return "", User{}, nil, err
	}
	ok, codes, how, err := s.takeCode(ctx, p, code)
	if err != nil {
		return "", User{}, nil, err
	}
	s.second.mu.Lock()
	if s.second.pending[sum] != p {
		// Another request finished or ended it meanwhile.
		s.second.mu.Unlock()
		return "", User{}, nil, plainError{"This sign-in has ended. Sign in again.", ErrStartAgain}
	}
	if !ok {
		p.wrong++
		ended := p.wrong >= codeTries
		if ended {
			clear(p.password)
			delete(s.second.pending, sum)
		}
		s.second.mu.Unlock()
		s.wrongPassword(ctx, p.name, guess)
		if ended {
			return "", User{}, nil, plainError{"Too many wrong codes. Sign in again.", ErrStartAgain}
		}
		return "", User{}, nil, plainError{"That code is wrong. Type the newest one from your app, or a recovery code.", ErrDenied}
	}
	delete(s.second.pending, sum)
	s.second.mu.Unlock()
	password := string(p.password)
	clear(p.password)
	s.signedInFrom(ctx, p.user)
	tok, err := s.newSession(ctx, p.user, kindPassword, s.now())
	if err != nil {
		return "", User{}, nil, err
	}
	u, _, _, err := s.session(ctx, tok)
	if err != nil {
		return "", User{}, nil, err
	}
	s.signedIn(ctx, p.name, password)
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "sign-in", Text: "Signed in with a password and " + how + ".", By: p.name})
	return tok, u, codes, nil
}

// takeCode checks a sign-in's code: a code of the person's app, taken
// once, or a recovery code; while setting up, the first code of the new
// secret, which turns the step on. how says which, for the audit log.
func (s *Server) takeCode(ctx context.Context, p *pendingSignIn, code string) (ok bool, codes []string, how string, err error) {
	now := s.now()
	const fromApp = "a code from the app"
	if p.setup {
		s.second.mu.Lock()
		secret := p.secret
		s.second.mu.Unlock()
		if secret == nil {
			return false, nil, "", fmt.Errorf("%w: add TritonDrive to your app first", ErrInvalid)
		}
		step, ok := totp.Check(secret, code, now, 0)
		if !ok {
			return false, nil, "", nil
		}
		codes, err := s.turnOn(ctx, p.user, secret, step)
		return err == nil, codes, fromApp, err
	}
	var u systemstore.User
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByID(p.user); return err }); err != nil {
		return false, nil, "", err
	}
	if len(u.Second) == 0 {
		// Turned off meanwhile, by them or an administrator.
		return false, nil, "", plainError{"Your second step was turned off. Sign in again.", ErrStartAgain}
	}
	if _, isCode := totp.Normal(code); isCode {
		secret, err := s.unseal(ctx, u.Second)
		if err != nil {
			return false, nil, "", err
		}
		defer clear(secret)
		step, ok := totp.Check(secret, code, now, u.SecondStep)
		if !ok {
			return false, nil, "", nil
		}
		err = s.update(ctx, func(tx systemstore.Tx) (err error) { ok, err = tx.UseSecondStep(u.ID, step); return err })
		return ok, nil, fromApp, err
	}
	var left int
	err = s.update(ctx, func(tx systemstore.Tx) (err error) {
		if ok, err = tx.UseRecoveryCode(u.ID, recoveryHash(code), now); err != nil || !ok {
			return err
		}
		left, err = tx.RecoveryCodesLeft(u.ID)
		return err
	})
	if ok {
		s.log.Info("a user signed in with a recovery code", "user", u.Name, "left", left)
	}
	return ok, nil, "a recovery code, with " + count(left, "code", "codes") + " left", err
}

// turnOn turns a user's second step on with secret, whose code of step
// they just typed, and makes their recovery codes.
func (s *Server) turnOn(ctx context.Context, user int64, secret []byte, step int64) ([]string, error) {
	sealed, err := s.seal(ctx, secret)
	if err != nil {
		return nil, err
	}
	codes, hashes := newRecoveryCodes()
	var name string
	err = s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByID(user)
		if err != nil {
			return err
		}
		name = u.Name
		if err := tx.SetUserSecond(user, sealed); err != nil {
			return err
		}
		if _, err := tx.UseSecondStep(user, step); err != nil {
			return err
		}
		return tx.SetRecoveryCodes(user, hashes)
	})
	if err != nil {
		return nil, err
	}
	// Their own password stops working over WebDAV and SFTP at once.
	s.forget(name)
	s.log.Info("a user turned on a second sign-in step", "user", name)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "second-step.on", Text: "Turned on a second sign-in step, with an authenticator app.", By: name})
	return codes, nil
}

// setupFor is what name adds to their app for secret.
func setupFor(name string, secret []byte) (SecondStepSetup, error) {
	uri := totp.URI(secondIssuer, name, secret)
	c, err := qr.Encode(uri, qr.M)
	if err != nil {
		return SecondStepSetup{}, err
	}
	c.Scale = 6
	return SecondStepSetup{Secret: totp.Encode(secret), URI: uri, QR: "data:image/png;base64," + base64.StdEncoding.EncodeToString(c.PNG())}, nil
}

// randomCode is n random letters and digits in groups, with no look-alikes.
func randomCode(n, group int) string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, n)
	rand.Read(b)
	var sb strings.Builder
	for i, c := range b {
		if i > 0 && i%group == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(alphabet[int(c)%len(alphabet)])
	}
	return sb.String()
}

// typed is a code or password as typed: lower case, without spaces or
// dashes.
func typed(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, strings.ToLower(strings.TrimSpace(s)))
}

// recoveryHash is what is kept of a recovery code. Twelve characters are
// about 59 bits, too many to try.
func recoveryHash(code string) []byte {
	sum := sha256.Sum256([]byte("tritondrive recovery code\x00" + typed(code)))
	return sum[:]
}

// appHash is what is kept of an app password: about 99 random bits, so a
// plain hash, which a share sign-in checks at once, gives nothing away.
func appHash(password string) []byte {
	sum := sha256.Sum256([]byte("tritondrive app password\x00" + typed(password)))
	return sum[:]
}

// newRecoveryCodes makes recovery codes, and the hashes kept of them.
func newRecoveryCodes() ([]string, [][]byte) {
	codes := make([]string, recoveryCount)
	hashes := make([][]byte, recoveryCount)
	for i := range codes {
		codes[i] = randomCode(12, 4)
		hashes[i] = recoveryHash(codes[i])
	}
	return codes, hashes
}

// me is the stored user a session belongs to.
func (s *Server) me(ctx context.Context, token string) (systemstore.User, error) {
	id, err := s.sessionUser(ctx, token)
	if err != nil {
		return systemstore.User{}, err
	}
	var u systemstore.User
	err = s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByID(id); return err })
	return u, err
}

// withPassword checks the password of the user a session belongs to, for
// a change to how they sign in.
func (s *Server) withPassword(ctx context.Context, token, password string) (systemstore.User, error) {
	u, err := s.me(ctx, token)
	if err != nil {
		return u, err
	}
	if s.oidc != nil {
		return u, plainError{"You sign in with " + s.cfg.OIDC.Name + ": its own second step applies.", ErrConflict}
	}
	if err := notService(u); err != nil {
		return u, err
	}
	if _, _, err := s.check(ctx, u.Name, password); err != nil {
		if errors.Is(err, ErrDenied) {
			return u, plainError{"Your password is wrong.", ErrDenied}
		}
		return u, err
	}
	return u, nil
}

// ---- Your second step -----------------------------------------------------------

// SecondStep says whether the signed-in user has a second step.
func (s *Server) SecondStep(ctx context.Context, token string) (SecondStepStatus, error) {
	u, err := s.me(ctx, token)
	if err != nil {
		return SecondStepStatus{}, err
	}
	st := SecondStepStatus{On: len(u.Second) > 0}
	if st.Required, err = s.secondRequired(ctx, u); err != nil {
		return st, err
	}
	err = s.view(ctx, func(tx systemstore.Tx) (err error) { st.RecoveryLeft, err = tx.RecoveryCodesLeft(u.ID); return err })
	return st, err
}

// StartSecondStep gives the signed-in user, who proves it's them with
// their password, a new secret for their app. ConfirmSecondStep turns it
// on with its first code.
func (s *Server) StartSecondStep(ctx context.Context, token, password string) (SecondStepSetup, error) {
	u, err := s.withPassword(ctx, token, password)
	if err != nil {
		return SecondStepSetup{}, err
	}
	secret := totp.NewSecret()
	s.second.mu.Lock()
	now := s.now()
	for id, e := range s.second.enrolling {
		if now.After(e.expires) {
			delete(s.second.enrolling, id)
		}
	}
	s.second.enrolling[u.ID] = enrollment{secret: secret, expires: now.Add(setupTTL)}
	s.second.mu.Unlock()
	return setupFor(u.Name, secret)
}

// ConfirmSecondStep turns the signed-in user's second step on with the
// first code of the secret StartSecondStep gave, and returns their
// recovery codes. Their other browsers are signed out: they signed in
// without it.
func (s *Server) ConfirmSecondStep(ctx context.Context, token, code string) ([]string, error) {
	u, err := s.me(ctx, token)
	if err != nil {
		return nil, err
	}
	s.second.mu.Lock()
	e, ok := s.second.enrolling[u.ID]
	s.second.mu.Unlock()
	if !ok || s.now().After(e.expires) {
		return nil, plainError{"That took too long. Start again.", ErrConflict}
	}
	step, ok := totp.Check(e.secret, code, s.now(), 0)
	if !ok {
		return nil, plainError{"That code is wrong. Type the newest one from your app.", ErrDenied}
	}
	codes, err := s.turnOn(ctx, u.ID, e.secret, step)
	if err != nil {
		return nil, err
	}
	s.second.mu.Lock()
	delete(s.second.enrolling, u.ID)
	s.second.mu.Unlock()
	if _, err := s.SignOutElsewhere(ctx, token); err != nil {
		s.log.Warn("signing out a user's other browsers", "user", u.Name, "err", err)
	}
	return codes, nil
}

// TurnOffSecondStep turns the signed-in user's second step off, with their
// password; not while an administrator requires it of them.
func (s *Server) TurnOffSecondStep(ctx context.Context, token, password string) error {
	u, err := s.withPassword(ctx, token, password)
	if err != nil {
		return err
	}
	if need, err := s.secondRequired(ctx, u); err != nil || need {
		if err != nil {
			return err
		}
		return plainError{"An administrator requires a second step for you, so it stays on.", ErrConflict}
	}
	if err := s.secondOff(ctx, u.ID); err != nil {
		return err
	}
	s.log.Info("a user turned off their second sign-in step", "user", u.Name)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "second-step.off", Text: "Turned off their second sign-in step."})
	return nil
}

func (s *Server) secondOff(ctx context.Context, id int64) error {
	return s.update(ctx, func(tx systemstore.Tx) error {
		if err := tx.SetUserSecond(id, nil); err != nil {
			return err
		}
		return tx.SetRecoveryCodes(id, nil)
	})
}

// NewRecoveryCodes makes the signed-in user new recovery codes, with their
// password; the old ones stop working.
func (s *Server) NewRecoveryCodes(ctx context.Context, token, password string) ([]string, error) {
	u, err := s.withPassword(ctx, token, password)
	if err != nil {
		return nil, err
	}
	if len(u.Second) == 0 {
		return nil, plainError{"Turn on a second step first.", ErrConflict}
	}
	codes, hashes := newRecoveryCodes()
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.SetRecoveryCodes(u.ID, hashes) }); err != nil {
		return nil, err
	}
	s.log.Info("a user made new recovery codes", "user", u.Name)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "recovery-codes.new", Text: "Made new recovery codes. The old ones stopped working."})
	return codes, nil
}

// ---- For administrators ----------------------------------------------------------

// TurnOffSecondStepFor turns a user's second step off, for an
// administrator who proves it's them: for someone who lost their phone
// and their recovery codes. If it is required of them, they set it up
// again as they next sign in.
func (s *Server) TurnOffSecondStepFor(ctx context.Context, token, password, name string) error {
	if err := s.confirm(ctx, token, password, "turn off someone's second step"); err != nil {
		return err
	}
	var id int64
	if err := s.view(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(name)
		id = u.ID
		return err
	}); err != nil {
		return err
	}
	if err := s.secondOff(ctx, id); err != nil {
		return err
	}
	by, _ := s.Session(ctx, token)
	s.log.Info("an administrator turned off a user's second sign-in step", "user", name, "by", by.Name)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "second-step.off", Text: "Turned off " + name + "'s second sign-in step.", About: name})
	return nil
}

// SecondStepRequired says who must use a second step: RequireNobody,
// RequireAdmins or RequireEveryone.
func (s *Server) SecondStepRequired(ctx context.Context) (string, error) {
	var v []byte
	err := s.view(ctx, func(tx systemstore.Tx) (err error) { v, _, err = tx.Setting(settingSecondRequired); return err })
	switch string(v) {
	case RequireAdmins, RequireEveryone:
		return string(v), err
	}
	return RequireNobody, err
}

// SetSecondStepRequired sets who must use a second step, for an
// administrator who proves it's them. Those without one set it up as they
// next sign in; browsers signed in now stay.
func (s *Server) SetSecondStepRequired(ctx context.Context, token, password, who string) error {
	if s.oidc != nil {
		return plainError{"People sign in with " + s.cfg.OIDC.Name + ": require a second step there.", ErrConflict}
	}
	switch who {
	case RequireNobody, RequireAdmins, RequireEveryone:
	default:
		return invalid("who must use a second step: off, admins or everyone, not %q", who)
	}
	if err := s.confirm(ctx, token, password, "change who must use a second step"); err != nil {
		return err
	}
	was, err := s.SecondStepRequired(ctx)
	if err != nil {
		return err
	}
	if was == who {
		s.unchanged(ctx)
		return nil
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if who == RequireNobody {
			return tx.DeleteSetting(settingSecondRequired)
		}
		return tx.SetSetting(settingSecondRequired, []byte(who))
	})
	if err != nil {
		return err
	}
	by, _ := s.Session(ctx, token)
	s.log.Info("who must use a second sign-in step changed", "required", who, "by", by.Name)
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "second-step.required", Text: "Changed who must use a second sign-in step.",
		Changes: []Change{{What: "Who must use a second step", From: requiredText[was], To: requiredText[who]}}})
	return nil
}

// requiredText says who must use a second step.
var requiredText = map[string]string{RequireNobody: "nobody", RequireAdmins: "administrators", RequireEveryone: "everyone"}

// ---- App passwords ----------------------------------------------------------------

// AppPasswords lists the signed-in user's app passwords, the newest first.
func (s *Server) AppPasswords(ctx context.Context, token string) ([]AppPasswordInfo, error) {
	id, err := s.sessionUser(ctx, token)
	if err != nil {
		return nil, err
	}
	var list []systemstore.AppPassword
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { list, err = tx.AppPasswords(id); return err }); err != nil {
		return nil, err
	}
	out := make([]AppPasswordInfo, 0, len(list))
	for _, p := range list {
		out = append(out, appPasswordInfo(p))
	}
	return out, nil
}

func appPasswordInfo(p systemstore.AppPassword) AppPasswordInfo {
	return AppPasswordInfo{ID: p.ID, Name: p.Name, Created: p.Created, Used: when(p.Used), Address: p.Address}
}

// CreateAppPassword makes an app password for the signed-in user, named
// for the app or device it is for, and returns it: it is shown once.
func (s *Server) CreateAppPassword(ctx context.Context, token, name string) (AppPasswordInfo, string, error) {
	u, err := s.me(ctx, token)
	if err != nil {
		return AppPasswordInfo{}, "", err
	}
	if err := notService(u); err != nil {
		return AppPasswordInfo{}, "", err
	}
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return AppPasswordInfo{}, "", invalid("name the app or device it is for, in up to 64 characters")
	}
	pw := randomCode(20, 5)
	p := systemstore.AppPassword{UserID: u.ID, Name: name, Hash: appHash(pw), Created: s.now()}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		list, err := tx.AppPasswords(u.ID)
		if err != nil {
			return err
		}
		if len(list) >= maxAppPasswords {
			return plainError{fmt.Sprintf("You have %d app passwords. Delete some you no longer use first.", len(list)), ErrConflict}
		}
		p.ID, err = tx.CreateAppPassword(p)
		return err
	})
	if err != nil {
		return AppPasswordInfo{}, "", err
	}
	s.log.Info("a user made an app password", "user", u.Name, "name", name)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "app-password.add", Text: "Made app password " + name + "."})
	return appPasswordInfo(p), pw, nil
}

// DeleteAppPassword deletes one of the signed-in user's app passwords; it
// stops working at once.
func (s *Server) DeleteAppPassword(ctx context.Context, token string, id int64) error {
	u, err := s.me(ctx, token)
	if err != nil {
		return err
	}
	name := ""
	err = s.update(ctx, func(tx systemstore.Tx) error {
		list, err := tx.AppPasswords(u.ID)
		if err != nil {
			return err
		}
		for _, p := range list {
			if p.ID == id {
				name = p.Name
			}
		}
		return tx.DeleteAppPassword(u.ID, id)
	})
	if err != nil {
		return err
	}
	s.forget(u.Name)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "app-password.delete", Text: "Deleted app password " + name + "."})
	return nil
}

// verifyShare checks a share sign-in's password: one of the user's app
// passwords, or their own password -- unless they have a second step,
// which WebDAV and SFTP can't ask for. app says it was an app password.
func (s *Server) verifyShare(ctx context.Context, name, password string) (id int64, app bool, err error) {
	var u systemstore.User
	var ap systemstore.AppPassword
	found := false
	err = s.view(ctx, func(tx systemstore.Tx) (err error) {
		if u, err = tx.UserByName(name); err != nil {
			return err
		}
		ap, err = tx.AppPasswordByHash(u.ID, appHash(password))
		if errors.Is(err, systemstore.ErrNotFound) {
			return nil
		}
		found = err == nil
		return err
	})
	switch {
	case err == nil && found:
		if now := s.now(); now.Sub(ap.Used) >= touchEvery {
			if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.TouchAppPassword(ap.ID, now, peerAddress(ctx)) }); err != nil {
				s.log.Warn("recording an app password's use", "user", name, "err", err)
			}
		}
		s.signedInFrom(ctx, u.ID)
		return u.ID, true, nil
	case err == nil && len(u.Second) > 0:
		// Spend the time a check would, so timing doesn't tell.
		checkDummy(password)
		s.wrongPassword(ctx, name, password)
		return 0, false, ErrDenied
	case err != nil && !errors.Is(err, systemstore.ErrNotFound):
		return 0, false, err
	}
	id, _, err = s.verify(ctx, name, password)
	return id, false, err
}
