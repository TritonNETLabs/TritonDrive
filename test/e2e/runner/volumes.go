package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Changing a volume after it's made (ADR-0052): its protection, its name,
// and making it private.

// Volume makes a volume of a profile, and a share of the same name of its
// folder /files that the share user may write, and NFS clients on the bench
// network too, as acting for that user. It returns the bench as that
// share's clients see it, as PrivateVolume does.
func (b *Bench) Volume(ctx context.Context, name, profile string) (*Bench, error) {
	err := b.runSteps(ctx, []setupStep{
		{what: "make the volume", method: "POST", path: "/api/volumes", body: map[string]any{"name": name, "profile": profile}},
		{what: "make its share", method: "POST", path: "/api/shares", body: map[string]any{"name": name, "volume": name, "path": "/files", "smb_no_caching": true,
			"access":      []map[string]any{{"user": b.Creds.User, "writable": true}},
			"nfs_clients": []map[string]any{{"network": b.Subnet, "writable": true, "user": b.Creds.User}}}},
	})
	if err != nil {
		return nil, err
	}
	c := *b
	c.Creds.Volume, c.Creds.Share, c.Creds.Folder = name, name, "/files"
	return &c, nil
}

// OnVolume is the bench with its web app on another volume, such as the
// one it had renamed: its share clients are as they were.
func (b *Bench) OnVolume(name string) *Bench {
	c := *b
	c.Creds.Volume = name
	return &c
}

// DropVolume deletes a volume and the shares of it.
func (b *Bench) DropVolume(ctx context.Context, name string) error {
	var shares []struct {
		Name   string `json:"name"`
		Volume string `json:"volume"`
	}
	if err := b.API(ctx, "GET", "/api/shares", nil, &shares); err != nil {
		return err
	}
	for _, s := range shares {
		if s.Volume == name {
			if err := b.API(ctx, "DELETE", "/api/shares/"+url.PathEscape(s.Name), nil, nil); err != nil {
				return err
			}
		}
	}
	return b.API(ctx, "DELETE", "/api/volumes/"+url.PathEscape(name), nil, nil)
}

// VolumeState is a volume as the Volumes page shows it.
type VolumeState struct {
	Name    string  `json:"name"`
	Profile string  `json:"profile"`
	Used    int64   `json:"used"`
	Private bool    `json:"private"`
	Locked  bool    `json:"locked"`
	Moving  *Moving `json:"moving"`
}

// Moving is a volume's blocks moving to its new protection, as its card
// shows it: Done and Total are bytes, Total 0 until it has looked; Paused
// says why it waits ("limits", "unreachable", "space", "error").
type Moving struct {
	From        string     `json:"from"`
	To          string     `json:"to"`
	Started     time.Time  `json:"started"`
	Done        int64      `json:"done"`
	Total       int64      `json:"total"`
	Paused      string     `json:"paused"`
	PausedUntil *time.Time `json:"paused_until"`
	Error       string     `json:"error"`
}

func (m *Moving) String() string {
	if m == nil {
		return "not moving"
	}
	s := fmt.Sprintf("moving %s to %s: %d of %d bytes", m.From, m.To, m.Done, m.Total)
	if m.Paused != "" {
		s += ", paused: " + m.Paused
		if m.PausedUntil != nil {
			s += " until " + m.PausedUntil.Format(time.RFC3339)
		}
		if m.Error != "" {
			s += " (" + m.Error + ")"
		}
	}
	return s
}

// Volumes are the volumes as the Volumes page shows them.
func (b *Bench) Volumes(ctx context.Context) ([]VolumeState, error) {
	var out []VolumeState
	err := b.API(ctx, "GET", "/api/volumes", nil, &out)
	return out, err
}

// VolumeState is one volume as the Volumes page shows it.
func (b *Bench) VolumeState(ctx context.Context, name string) (VolumeState, error) {
	vs, err := b.Volumes(ctx)
	if err != nil {
		return VolumeState{}, err
	}
	for _, v := range vs {
		if v.Name == name {
			return v, nil
		}
	}
	return VolumeState{}, fmt.Errorf("no volume %s", name)
}

// WaitVolume waits until a volume is as ok says, checking every second.
func (b *Bench) WaitVolume(ctx context.Context, name string, within time.Duration, ok func(VolumeState) bool) (VolumeState, error) {
	deadline := time.Now().Add(within)
	for {
		v, err := b.VolumeState(ctx, name)
		if err == nil && ok(v) {
			return v, nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = fmt.Errorf("after %s volume %s is %s", within, name, v.Moving)
			}
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// ChangeProtection changes a volume's protection, as its card's Change
// protection does.
func (b *Bench) ChangeProtection(ctx context.Context, name, profile string) error {
	return b.API(ctx, "PATCH", "/api/volumes/"+url.PathEscape(name), map[string]string{"profile": profile}, nil)
}

// RenameVolume gives a volume another name, as its card's Rename does.
func (b *Bench) RenameVolume(ctx context.Context, name, to string) error {
	return b.API(ctx, "PATCH", "/api/volumes/"+url.PathEscape(name), map[string]string{"name": to}, nil)
}

// FastSaves turns a volume's faster saves on or off, as its card's How it
// saves does (ADR-0067).
func (b *Bench) FastSaves(ctx context.Context, name string, on bool) error {
	return b.API(ctx, "PATCH", "/api/volumes/"+url.PathEscape(name), map[string]bool{"fast_saves": on}, nil)
}

// MakePrivate makes a volume private, as its card's Make private does.
func (b *Bench) MakePrivate(ctx context.Context, name string) (VolumeState, error) {
	var out VolumeState
	err := b.API(ctx, "POST", "/api/volumes/"+url.PathEscape(name)+"/private", nil, &out)
	return out, err
}

// WebDAV as a client holding a lock: the share user's, on the bench's
// share.

const davLockBody = `<?xml version="1.0" encoding="utf-8"?>
<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype>
<D:owner>e2e</D:owner></D:lockinfo>`

// dav makes a WebDAV request for a file of the share, as the share user:
// the status and a header's value.
func (b *Bench) dav(ctx context.Context, method, p string, body []byte, want string, hdr ...string) (int, string, error) {
	status, h, _, err := b.davCall(ctx, method, p, body, hdr...)
	return status, h.Get(want), err
}

// davURL is the address of a file of the share over WebDAV.
func (b *Bench) davURL(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return b.URL + "/dav/" + url.PathEscape(b.Creds.Share) + "/" + strings.Join(parts, "/")
}

// davCall is dav with the whole answer: its headers and its body.
func (b *Bench) davCall(ctx context.Context, method, p string, body []byte, hdr ...string) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.davURL(p), bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.SetBasicAuth(b.Creds.User, b.Creds.Password)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	c := &http.Client{Transport: b.api.Transport, Timeout: time.Minute} // no cookies
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, got, err
}

// DAVLock takes a WebDAV lock on a file of the share for ten minutes: its
// token.
func (b *Bench) DAVLock(ctx context.Context, p string) (string, error) {
	status, tok, err := b.dav(ctx, "LOCK", p, []byte(davLockBody), "Lock-Token", "Timeout", "Second-600", "Depth", "0",
		"Content-Type", "application/xml")
	if err != nil {
		return "", err
	}
	tok = strings.Trim(tok, "<>")
	if status/100 != 2 || tok == "" {
		return "", fmt.Errorf("LOCK %s: %d, token %q", p, status, tok)
	}
	return tok, nil
}

// DAVPut writes a file of the share over WebDAV, with a lock's token if
// one is given: the status.
func (b *Bench) DAVPut(ctx context.Context, p string, data []byte, token string) (int, error) {
	var hdr []string
	if token != "" {
		hdr = []string{"If", "(<" + token + ">)"}
	}
	status, _, err := b.dav(ctx, "PUT", p, data, "", hdr...)
	return status, err
}

// DAVUnlock releases a WebDAV lock: the status.
func (b *Bench) DAVUnlock(ctx context.Context, p, token string) (int, error) {
	status, _, err := b.dav(ctx, "UNLOCK", p, nil, "", "Lock-Token", "<"+token+">")
	return status, err
}
