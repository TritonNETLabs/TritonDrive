package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"testing"
	"time"
)

// User is someone who is not an administrator, signed in to the web app
// with their own password (ADR-0051).
type User struct {
	Name string
	b    *Bench
	c    *http.Client
}

// SignIn signs a user in to the web app with their password, as its
// sign-in page does: a session of their own, apart from the
// administrator's.
func (b *Bench) SignIn(ctx context.Context, name, password string) (*User, error) {
	jar, _ := cookiejar.New(nil)
	u := &User{Name: name, b: b, c: &http.Client{Jar: jar, Transport: b.api.Transport, Timeout: b.api.Timeout}}
	if err := u.API(ctx, "POST", "/api/login", map[string]string{"username": name, "password": password}, nil); err != nil {
		return nil, err
	}
	return u, nil
}

// API calls the web app's API as the user, with a JSON body if body is
// set, decoding a JSON reply into out if it is set.
func (u *User) API(ctx context.Context, method, path string, body, out any) error {
	return call(ctx, u.c, u.b.URL, method, path, body, out, true)
}

// Files is one of the user's shares as the web app's file browser shows
// it to them: "webapp user".
func (u *User) Files(share string) Client {
	return u.b.webApp("user", u.c, "/api/me/files/"+url.PathEscape(share), "/")
}

// WebAppUser is the web app's file browser as the share user uses it,
// signed in with their own password: the bench's share (ADR-0051).
func (b *Bench) WebAppUser(t *testing.T) Client {
	t.Helper()
	u, err := b.SignIn(context.Background(), b.Creds.User, b.Creds.Password)
	if err != nil {
		t.Fatalf("signing %s in to the web app: %s", b.Creds.User, b.Redact(err.Error()))
	}
	return u.Files(b.Creds.Share)
}

// DAVStatus is TritonDrive's answer to a WebDAV client that lists a
// share's top folder with a user name and password: 207 when they sign
// in, 401 when they don't.
func (b *Bench) DAVStatus(ctx context.Context, share, user, password string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", b.URL+"/dav/"+url.PathEscape(share)+"/", nil)
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(user, password)
	req.Header.Set("Depth", "0")
	c := &http.Client{Transport: b.api.Transport, Timeout: time.Minute} // no cookies
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, nil
}

// NewPassword makes a password for a scenario's own user. Scenarios keep
// it out of what they log: it isn't one of the run's credentials, which
// Redact takes out.
func NewPassword() string { return secret() }
