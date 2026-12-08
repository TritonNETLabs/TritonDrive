package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"time"
)

// Public links (ADR-0061): an administrator turns them on, a share's
// user or an administrator makes one, and someone with no account opens
// it.

// Link is a public link as its maker, or an administrator, sees it.
type Link struct {
	ID        int64      `json:"id"`
	URL       string     `json:"url"`
	By        string     `json:"by"`
	Share     string     `json:"share"`
	Volume    string     `json:"volume"`
	Path      string     `json:"path"`
	Name      string     `json:"name"`
	Dir       bool       `json:"dir"`
	Password  bool       `json:"password"`
	Expires   time.Time  `json:"expires"`
	Downloads int64      `json:"downloads"`
	LastUsed  *time.Time `json:"last_used"`
	State     string     `json:"state"`
}

// Code is the code at the end of the link's address.
func (l Link) Code() string { return path.Base(l.URL) }

// SetLinksOn turns public links on or off for the node.
func (b *Bench) SetLinksOn(ctx context.Context, on bool) error {
	return b.API(ctx, "PUT", "/api/settings/links", map[string]bool{"on": on}, nil)
}

// MakeLink makes a link as the administrator: req names a volume or share,
// and a path in it, and may give a password, an expiry, or never.
func (b *Bench) MakeLink(ctx context.Context, req map[string]any) (Link, error) {
	var l Link
	err := b.API(ctx, "POST", "/api/me/links", req, &l)
	return l, err
}

// AllLinks are every link, as an administrator's Public links page lists them.
func (b *Bench) AllLinks(ctx context.Context) ([]Link, error) {
	var ls []Link
	err := b.API(ctx, "GET", "/api/links", nil, &ls)
	return ls, err
}

// MakeLink makes a link as the user, in one of their shares.
func (u *User) MakeLink(ctx context.Context, req map[string]any) (Link, error) {
	var l Link
	err := u.API(ctx, "POST", "/api/me/links", req, &l)
	return l, err
}

// Links are the user's own links.
func (u *User) Links(ctx context.Context) ([]Link, error) {
	var ls []Link
	err := u.API(ctx, "GET", "/api/me/links", nil, &ls)
	return ls, err
}

// ChangeLink changes one of the user's links: its password ("" for
// none), its expiry, or never.
func (u *User) ChangeLink(ctx context.Context, id int64, req map[string]any) (Link, error) {
	var l Link
	err := u.API(ctx, "PATCH", fmt.Sprintf("/api/me/links/%d", id), req, &l)
	return l, err
}

// RemoveLink removes one of the user's links.
func (u *User) RemoveLink(ctx context.Context, id int64) error {
	return u.API(ctx, "DELETE", fmt.Sprintf("/api/me/links/%d", id), nil, nil)
}

// Visitor is someone with a link and no account: a browser of their own,
// which keeps the cookie a link's password gives.
type Visitor struct {
	b *Bench
	c *http.Client
}

// Visitor is a new visitor, with no cookies.
func (b *Bench) Visitor() *Visitor {
	jar, _ := cookiejar.New(nil)
	return &Visitor{b: b, c: &http.Client{Jar: jar, Transport: b.api.Transport, Timeout: b.api.Timeout}}
}

// Reply is what TritonDrive answered a visitor.
type Reply struct {
	Status int
	Header http.Header
	Body   []byte
}

// Code is an error reply's code, such as link_gone.
func (r Reply) Code() string {
	var e struct {
		Code string `json:"code"`
	}
	json.Unmarshal(r.Body, &e)
	return e.Code
}

// Get gets a path of the node, such as /api/l/{code}/content?path=%2F, with
// rng as its Range header if set.
func (v *Visitor) Get(ctx context.Context, p, rng string) (Reply, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", v.b.URL+p, nil)
	if err != nil {
		return Reply{}, err
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	return v.do(req)
}

// Send sends a request with a JSON body, as the link's page does.
func (v *Visitor) Send(ctx context.Context, method, p string, body any) (Reply, error) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, method, v.b.URL+p, bytes.NewReader(raw))
	if err != nil {
		return Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TritonDrive", "1")
	return v.do(req)
}

func (v *Visitor) do(req *http.Request) (Reply, error) {
	resp, err := v.c.Do(req)
	if err != nil {
		return Reply{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return Reply{Status: resp.StatusCode, Header: resp.Header, Body: data}, err
}

// LinkPath is the API path of what a link opens: "" for the link
// itself, or "/files", "/content", "/zip" or "/thumbnail" with a path in
// it.
func LinkPath(code, what, p string) string {
	out := "/api/l/" + url.PathEscape(code) + what
	if what != "" {
		out += "?path=" + url.QueryEscape(p)
	}
	return out
}
