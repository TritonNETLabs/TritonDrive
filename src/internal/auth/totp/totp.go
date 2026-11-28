// Package totp makes and checks the codes of an authenticator app: RFC
// 6238's time-based one-time passwords, six digits from an HMAC-SHA1 of
// the 30-second time step, which every common app makes (ADR-0058).
package totp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	// Digits is how long a code is.
	Digits = 6
	// Period is how long each code lasts.
	Period = 30 * time.Second
	// Skew is how many steps either side of now a code is taken for: a
	// phone's clock a little off, or a code typed as it changed.
	Skew = 1
	// SecretSize is a new secret's size: 160 bits, as RFC 4226 advises.
	SecretSize = 20
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewSecret returns a new random secret.
func NewSecret() []byte {
	b := make([]byte, SecretSize)
	rand.Read(b)
	return b
}

// Encode returns a secret as people type it into an app: base32, without
// padding.
func Encode(secret []byte) string { return b32.EncodeToString(secret) }

// URI returns the otpauth link a QR code carries, which an app reads to
// add the account: issuer names the service, account the person.
func URI(issuer, account string, secret []byte) string {
	q := url.Values{}
	q.Set("secret", Encode(secret))
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(Digits))
	q.Set("period", fmt.Sprint(int(Period/time.Second)))
	return "otpauth://totp/" + url.PathEscape(issuer+":"+account) + "?" + q.Encode()
}

// Step returns the time step t is in.
func Step(t time.Time) int64 { return t.Unix() / int64(Period/time.Second) }

// Code returns the code of a time step (RFC 4226's dynamic truncation).
func Code(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:]) & 0x7fffffff
	return fmt.Sprintf("%0*d", Digits, v%1_000_000)
}

// Normal returns code as typed, without spaces or dashes, and whether it
// looks like a code at all.
func Normal(code string) (string, bool) {
	code = strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, code)
	if len(code) != Digits {
		return "", false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return code, true
}

// Check finds the time step whose code code is, within Skew steps of t
// and later than last: a code is taken once, so an app's code seen over a
// shoulder doesn't work again. ok is false if none.
func Check(secret []byte, code string, t time.Time, last int64) (step int64, ok bool) {
	code, ok = Normal(code)
	if !ok {
		return 0, false
	}
	now := Step(t)
	for s := now - Skew; s <= now+Skew; s++ {
		if s <= last {
			continue
		}
		if hmac.Equal([]byte(Code(secret, s)), []byte(code)) {
			return s, true
		}
	}
	return 0, false
}
