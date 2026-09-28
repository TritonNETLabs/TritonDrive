package runner

import (
	"context"
	"fmt"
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
