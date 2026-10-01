package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// PrivateVolume makes a private volume (ADR-0045) of a profile, and a share
// of the same name of its folder /files that the share user may write, and
// NFS clients on the bench network too, as acting for that user. It returns
// the bench as that share's clients see it: clients made from it use the
// share, and the web app the volume.
func (b *Bench) PrivateVolume(ctx context.Context, name, profile string) (*Bench, error) {
	err := b.runSteps(ctx, []setupStep{
		{what: "make the private volume", method: "POST", path: "/api/volumes", body: map[string]any{"name": name, "profile": profile, "private": true}},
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

// ServiceVolume makes a service account (ADR-0046) and a private volume of
// a profile, with a share of the same name of its folder /files: the share
// user may write it, and NFS clients on the bench network act as the
// service account and wait while the volume is locked, as a Kubernetes
// cluster's would. It returns the bench as that share's clients see it,
// with the account's token, which stays in memory.
func (b *Bench) ServiceVolume(ctx context.Context, name, profile, account string) (*Bench, error) {
	var made struct {
		Token string `json:"token"`
	}
	if err := b.API(ctx, "POST", "/api/service-accounts", map[string]string{"name": account}, &made); err != nil {
		return nil, fmt.Errorf("make the service account: %w", err)
	}
	err := b.runSteps(ctx, []setupStep{
		{what: "make the private volume", method: "POST", path: "/api/volumes", body: map[string]any{"name": name, "profile": profile, "private": true}},
		{what: "make its share", method: "POST", path: "/api/shares", body: map[string]any{"name": name, "volume": name, "path": "/files", "smb_no_caching": true,
			"access":      []map[string]any{{"user": b.Creds.User, "writable": true}},
			"nfs_clients": []map[string]any{{"network": b.Subnet, "writable": true, "user": account}},
			"nfs_wait":    true}},
	})
	if err != nil {
		return nil, err
	}
	c := *b
	c.Creds.Volume, c.Creds.Share, c.Creds.Folder = name, name, "/files"
	c.ServiceToken = made.Token
	return &c, nil
}

// ServiceShare is a share of the service account's, as its token sees it.
type ServiceShare struct {
	Share   string `json:"share"`
	Volume  string `json:"volume"`
	Private bool   `json:"private"`
	Locked  bool   `json:"locked"`
}

// ServiceOpen opens the share's private volume with the service account's
// token, as the CSI driver does: a bearer token, no session.
func (b *Bench) ServiceOpen(ctx context.Context) ([]ServiceShare, error) {
	c := &http.Client{Transport: b.api.Transport, Timeout: b.api.Timeout} // no cookies
	var out []ServiceShare
	req, err := http.NewRequestWithContext(ctx, "POST", b.URL+"/api/service/open", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.ServiceToken)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST /api/service/open: %s", resp.Status)
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// VolumeLocked says whether a private volume is locked, as the Volumes
// page shows it.
func (b *Bench) VolumeLocked(ctx context.Context, name string) (bool, error) {
	var vols []struct {
		Name    string `json:"name"`
		Private bool   `json:"private"`
		Locked  bool   `json:"locked"`
	}
	if err := b.API(ctx, "GET", "/api/volumes", nil, &vols); err != nil {
		return false, err
	}
	for _, v := range vols {
		if v.Name == name {
			if !v.Private {
				return false, fmt.Errorf("volume %s is not private", name)
			}
			return v.Locked, nil
		}
	}
	return false, fmt.Errorf("no volume %s", name)
}

// LockVolume locks a private volume, as its card's Lock does.
func (b *Bench) LockVolume(ctx context.Context, name string) error {
	return b.API(ctx, "POST", "/api/volumes/"+url.PathEscape(name)+"/lock", nil, nil)
}

// OpenVolume opens a private volume with the administrator's password, as
// its card's Open does.
func (b *Bench) OpenVolume(ctx context.Context, name string) error {
	return b.API(ctx, "POST", "/api/volumes/"+url.PathEscape(name)+"/open", map[string]string{"password": b.Creds.AdminPassword}, nil)
}
