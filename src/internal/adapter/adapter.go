// Package adapter holds Layer 3b: protocol front ends that serve file shares.
//
// Every adapter translates one wire protocol into vfs.Volume calls and does
// nothing else. No adapter owns state, consistency rules or storage policy;
// that all belongs to the VFS beneath them. Who may see which share is the
// control plane's business, asked through Directory on every request, so a
// changed password or access list applies at once.
//
// Most of the work is done by existing libraries:
//
//	webdav   golang.org/x/net/webdav   implement webdav.FileSystem
//	sftp     pkg/sftp + x/crypto/ssh   implement its request handlers
//	httpapi  -- ours --                the web application's JSON API
//
// SMB and NFS come later through a FUSE mount (ADR-0011); S3 needs SigV4
// and object semantics of its own.
package adapter

import (
	"context"
	"errors"
	"path"

	"github.com/TritonNET/TritonDrive/src/internal/vfs"
)

// ErrDenied is returned by Directory.Authenticate for bad credentials.
var ErrDenied = errors.New("adapter: access denied")

// Grant is one share a user may access.
type Grant struct {
	// Share is the share's name: the first path element clients see.
	Share string
	// Volume and Root are the folder the share exposes.
	Volume *vfs.Volume
	Root   string
	// Writable is false for read-only access.
	Writable bool
}

// Path maps a path inside the share to a path in the volume. However many
// ".." elements p holds, the result stays inside Root.
func (g Grant) Path(p string) string { return path.Join("/", g.Root, path.Clean("/"+p)) }

// IsRoot reports whether p names the share's root folder.
func (g Grant) IsRoot(p string) bool { return path.Clean("/"+p) == "/" }

// Directory is what adapters ask about users and shares.
type Directory interface {
	// Authenticate checks a share user's password, returning ErrDenied if
	// it is wrong or the user does not exist.
	Authenticate(ctx context.Context, user, password string) error
	// Grants lists the shares the user may access.
	Grants(ctx context.Context, user string) ([]Grant, error)
}

// Find returns the grant for a share.
func Find(grants []Grant, share string) (Grant, bool) {
	for _, g := range grants {
		if g.Share == share {
			return g, true
		}
	}
	return Grant{}, false
}
