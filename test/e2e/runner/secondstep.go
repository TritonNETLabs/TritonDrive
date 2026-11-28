package runner

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// A second sign-in step (ADR-0058). The runner is the person's
// authenticator app: it reads the secret TritonDrive gives, and makes the
// codes an app shows (RFC 6238: HMAC-SHA1, 6 digits, every 30 seconds).
// test/e2e is a module of its own, so it can't use TritonDrive's code for
// this; a few lines do.

// App is an authenticator app holding one secret.
type App struct {
	secret []byte
	last   int64 // the latest step a code was taken for
}

// NewApp adds a secret to an app, as typed in: base32, without padding.
func NewApp(secret string) (*App, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		return nil, fmt.Errorf("the secret isn't base32: %w", err)
	}
	return &App{secret: key}, nil
}

const appPeriod = 30 // seconds

func appCode(secret []byte, step int64) string {
	m := hmac.New(sha1.New, secret)
	binary.Write(m, binary.BigEndian, uint64(step))
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[off:]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1_000_000)
}

// Next is a code TritonDrive hasn't taken yet. TritonDrive takes the code
// shown now and those one step either side, each once: Next gives the one
// shown now or the next step's, and waits for a later step when both were
// used.
func (a *App) Next(ctx context.Context) (string, error) {
	for {
		now := time.Now().Unix() / appPeriod
		step := max(now, a.last+1)
		if step <= now+1 {
			a.last = step
			return appCode(a.secret, step), nil
		}
		wait := time.Until(time.Unix((now+1)*appPeriod, 0)) + 100*time.Millisecond
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Wrong is a code the app doesn't show near now.
func (a *App) Wrong() string {
	now := time.Now().Unix() / appPeriod
	near := map[string]bool{}
	for s := now - 2; s <= now+2; s++ {
		near[appCode(a.secret, s)] = true
	}
	for i := 0; ; i++ {
		if c := fmt.Sprintf("%06d", i); !near[c] {
			return c
		}
	}
}

// SecondStepSetup is what an app adds, as TritonDrive gives it.
type SecondStepSetup struct {
	Secret string `json:"secret"`
	URI    string `json:"uri"`
	QR     string `json:"qr"` // a PNG data URL
}

// NextStep is the web app's answer to a password: "code" or "setup" when
// a second step's code is still needed, "" once signed in.
type NextStep struct {
	Next    string `json:"next"`
	Pending string `json:"pending"`
}

// StartSignIn signs name in from the browser with their password, as the
// sign-in page does, and says what comes next. The user is signed in once
// Next is "", or after FinishSignIn.
func (br *Browser) StartSignIn(ctx context.Context, name, password string) (*User, NextStep, error) {
	u := &User{Name: name, b: br.b, c: br.client()}
	var step NextStep
	err := u.API(ctx, "POST", "/api/login", map[string]string{"username": name, "password": password}, &step)
	return u, step, err
}

// FinishSignIn finishes a sign-in with a code from the app, or a recovery
// code; it returns the recovery codes when the step was just added.
func (u *User) FinishSignIn(ctx context.Context, pending, code string) ([]string, error) {
	var out struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	err := u.API(ctx, "POST", "/api/login/code", map[string]string{"pending": pending, "code": code}, &out)
	return out.RecoveryCodes, err
}

// TurnOnSecondStep adds an app as Settings does: the user's password, then
// the app's first code. It returns the app and the recovery codes.
func (u *User) TurnOnSecondStep(ctx context.Context, password string) (*App, SecondStepSetup, []string, error) {
	var setup SecondStepSetup
	if err := u.API(ctx, "POST", "/api/me/second-step/start", map[string]string{"password": password}, &setup); err != nil {
		return nil, setup, nil, err
	}
	app, err := NewApp(setup.Secret)
	if err != nil {
		return nil, setup, nil, err
	}
	code, err := app.Next(ctx)
	if err != nil {
		return nil, setup, nil, err
	}
	var out struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	err = u.API(ctx, "POST", "/api/me/second-step/confirm", map[string]string{"code": code}, &out)
	return app, setup, out.RecoveryCodes, err
}

// SetSecondStepRequired sets who must use a second step -- "off",
// "admins" or "everyone" -- as an administrator does in Settings.
func (b *Bench) SetSecondStepRequired(ctx context.Context, who string) error {
	return b.API(ctx, "PUT", "/api/settings/second-step", map[string]string{"required": who, "password": b.Creds.AdminPassword}, nil)
}

// TurnOffSecondStepFor turns a user's second step off, as an administrator
// does for someone who lost their phone.
func (b *Bench) TurnOffSecondStepFor(ctx context.Context, name string) error {
	return b.API(ctx, "POST", "/api/users/"+url.PathEscape(name)+"/second-step/off", map[string]string{"password": b.Creds.AdminPassword}, nil)
}

// AppPassword is one of a user's app passwords, for WebDAV and SFTP.
type AppPassword struct {
	ID       int64      `json:"id"`
	Name     string     `json:"name"`
	Used     *time.Time `json:"used"`
	Address  string     `json:"address"`
	Password string     `json:"password"` // only when just made
}
