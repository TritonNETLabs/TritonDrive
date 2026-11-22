package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os/exec"
	"testing"
	"time"
)

// Sign-in protection (ADR-0057). The runner signs in as if from other
// addresses: it is the proxy in front of TritonDrive, saying where each
// request comes from in X-Forwarded-For, which TritonDrive trusts from
// the bench's network (TD_TRUSTED_PROXIES in compose.yaml). Scenarios use
// the documentation addresses (RFC 5737), never the client's own, so a
// block can't stop the rest of the run.

// Firefox and Safari are the User-Agents of two browsers.
const (
	Firefox = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:140.0) Gecko/20100101 Firefox/140.0"
	Safari  = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Mobile/15E148 Safari/604.1"
)

// proxied says a request comes from addr, as a proxy in front of
// TritonDrive would, and names the browser that sent it.
type proxied struct {
	addr, agent string
	next        http.RoundTripper
}

func (p proxied) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if p.addr != "" {
		r.Header.Set("X-Forwarded-For", p.addr)
	}
	if p.agent != "" {
		r.Header.Set("User-Agent", p.agent)
	}
	next := p.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(r)
}

// Browser is a web browser at an address: cookies of its own, so
// TritonDrive knows it again by its td_browser cookie wherever it goes.
type Browser struct {
	Addr string
	b    *Bench
	jar  http.CookieJar
	ua   string
}

// Browser is a new browser at addr, named by agent.
func (b *Bench) Browser(addr, agent string) *Browser {
	jar, _ := cookiejar.New(nil)
	return &Browser{Addr: addr, b: b, jar: jar, ua: agent}
}

// At is the same browser at another address: its cookies go with it.
func (br *Browser) At(addr string) *Browser {
	return &Browser{Addr: addr, b: br.b, jar: br.jar, ua: br.ua}
}

func (br *Browser) client() *http.Client {
	return &http.Client{Jar: br.jar, Transport: proxied{br.Addr, br.ua, br.b.api.Transport}, Timeout: time.Minute}
}

// SignIn signs name in to the web app from the browser, as its sign-in
// page does.
func (br *Browser) SignIn(ctx context.Context, name, password string) (*User, error) {
	u := &User{Name: name, b: br.b, c: br.client()}
	if err := u.API(ctx, "POST", "/api/login", map[string]string{"username": name, "password": password}, nil); err != nil {
		return nil, err
	}
	return u, nil
}

// Known says whether TritonDrive gave the browser its td_browser cookie,
// which it knows the browser by.
func (br *Browser) Known() bool {
	u, _ := url.Parse(br.b.URL)
	for _, c := range br.jar.Cookies(u) {
		if c.Name == "td_browser" && c.Value != "" {
			return true
		}
	}
	return false
}

// DAV is TritonDrive's answer to a WebDAV client at the browser's address
// that lists a share's top folder with a user name and password, without
// cookies: the status, and how many seconds it says to wait, if any.
func (br *Browser) DAV(ctx context.Context, share, user, password string) (status int, retryAfter string, err error) {
	resp, err := davList(ctx, proxied{br.Addr, "", br.b.api.Transport}, br.b.URL, share, user, password)
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, resp.Header.Get("Retry-After"), nil
}

// davList lists a share's top folder over WebDAV, the body read and closed.
func davList(ctx context.Context, rt http.RoundTripper, base, share, user, password string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", base+"/dav/"+url.PathEscape(share)+"/", nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(user, password)
	req.Header.Set("Depth", "0")
	resp, err := (&http.Client{Transport: rt, Timeout: time.Minute}).Do(req) // no cookies
	if err != nil {
		return nil, err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp, nil
}

// ErrSFTPRefused is OpenSSH's sftp refused at sign-in: a wrong password,
// or one TritonDrive doesn't check while it refuses the address.
var ErrSFTPRefused = errors.New("sftp: sign-in refused")

// SFTPSignIn signs in over SFTP from the client's own address, as OpenSSH's
// sftp, and lists the top folder: ErrSFTPRefused if it can't sign in. It
// offers the password once: sshpass stops at ssh's second prompt.
func (b *Bench) SFTPSignIn(ctx context.Context, t *testing.T, user, password string) error {
	file := private(t, fmt.Sprintf("batch-%d", time.Now().UnixNano()), "pwd\n")
	cmd := b.command(ctx, []string{"SSHPASS=" + password}, "sshpass", "-e", "sftp", "-q", "-oBatchMode=no", "-oStrictHostKeyChecking=no",
		"-oUserKnownHostsFile=/dev/null", "-oLogLevel=ERROR", "-oPreferredAuthentications=password",
		"-P", "2222", "-b", file, user+"@"+b.Host)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.ExitCode() == 5: // sshpass: the password was refused
		return ErrSFTPRefused
	}
	return fmt.Errorf("sftp as %s: %w\n%s", user, err, b.Redact(string(out)))
}

// SignInProtection is what sign-in protection refuses, as administrators
// see it in Settings.
type SignInProtection struct {
	Blocked   []BlockedAddress   `json:"blocked"`
	Protected []ProtectedAccount `json:"protected"`
	Recent    []WrongPassword    `json:"recent"`
	Proxies   struct {
		Trusted   []string `json:"trusted"`
		Untrusted string   `json:"untrusted"`
	} `json:"proxies"`
}

// BlockedAddress is an address refused after many wrong passwords.
type BlockedAddress struct {
	Address  string    `json:"address"`
	Until    time.Time `json:"until"`
	Tries    int       `json:"tries"`
	Name     string    `json:"name"` // the last name tried
	Protocol string    `json:"protocol"`
}

// ProtectedAccount is an account refusing sign-ins from new places.
type ProtectedAccount struct {
	Name  string    `json:"name"`
	Until time.Time `json:"until"`
	Tries int       `json:"tries"`
}

// WrongPassword is one of the latest sign-ins that went wrong: a wrong
// password, or one refused before it was checked.
type WrongPassword struct {
	Name     string `json:"name"`
	Address  string `json:"address"`
	Protocol string `json:"protocol"`
	Refused  bool   `json:"refused"`
}

// Blocks is the block on an address, if there is one.
func (p SignInProtection) Blocks(address string) (BlockedAddress, bool) {
	for _, b := range p.Blocked {
		if b.Address == address {
			return b, true
		}
	}
	return BlockedAddress{}, false
}

// Protects says whether an account refuses sign-ins from new places.
func (p SignInProtection) Protects(name string) bool {
	for _, a := range p.Protected {
		if a.Name == name {
			return true
		}
	}
	return false
}

// SignInProtection is what sign-in protection refuses now.
func (b *Bench) SignInProtection(ctx context.Context) (SignInProtection, error) {
	var p SignInProtection
	err := b.API(ctx, "GET", "/api/sign-in-protection", nil, &p)
	return p, err
}

// Unblock lets an address sign in again, as an administrator does in
// Settings.
func (b *Bench) Unblock(ctx context.Context, address string) error {
	return b.API(ctx, "POST", "/api/sign-in-protection/unblock", map[string]string{"address": address}, nil)
}

// LiftProtection lets an account take sign-ins from anywhere again.
func (b *Bench) LiftProtection(ctx context.Context, name string) error {
	return b.API(ctx, "POST", "/api/sign-in-protection/unblock", map[string]string{"name": name}, nil)
}
