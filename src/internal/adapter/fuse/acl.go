//go:build linux

package fuse

import (
	"context"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// Owners and ACLs (ADR-0026). Samba's nfs4acl_xattr module reads and writes
// each file's ACL as the extended attribute acl.SambaAttr; the mount
// answers it from the volume's ACL, so Samba's ACLs and the volume's are
// one. Samba checks who may read an ACL itself, and reads them for its own
// access checks, so reading needs no right here; writing is checked by the
// volume, as the user Samba acts for.

// isACLAttr reports whether an attribute is the ACL Samba keeps.
func isACLAttr(attr string) bool { return attr == acl.SambaAttr }

// asServer reads as the server: Samba's reads of ACLs.
func asServer(ctx context.Context) context.Context { return vfs.WithActor(ctx, vfs.System) }

// getACL copies p's ACL, in Samba's encoding, into dest; ENODATA for none,
// which Samba shows as everyone with full control -- what no ACL means.
func getACL(ctx context.Context, v *vfs.Volume, p string, dest []byte) (uint32, syscall.Errno) {
	perm, err := v.Permissions(asServer(ctx), p)
	if err != nil {
		return 0, errno(err)
	}
	if perm.ACL == nil {
		return 0, syscall.ENODATA
	}
	b := acl.Samba(perm.ACL)
	if len(dest) < len(b) {
		return uint32(len(b)), syscall.ERANGE
	}
	return uint32(copy(dest, b)), 0
}

// setACL sets p's ACL from Samba's encoding; nil data removes it. After
// making a file Samba writes the ACL it inherits, worked out itself
// without the marks of what was inherited: the volume made the file with
// that ACL, marks and all, which such a write leaves as it is.
func setACL(ctx context.Context, g adapter.Grant, p string, data []byte) syscall.Errno {
	var next *acl.ACL
	if data != nil {
		var err error
		if next, err = acl.FromSamba(data); err != nil {
			return syscall.EINVAL
		}
		cur, err := g.Volume.Permissions(asServer(ctx), p)
		if err != nil {
			return errno(err)
		}
		if acl.DropsOnlyInherited(cur.ACL, acl.Normalize(next, cur.Owner, cur.Group)) {
			return 0
		}
	}
	return errno(g.Volume.SetACL(g.Context(ctx), p, next))
}

// chown applies a SETATTR's owner and group. Samba sets a new file's group
// to the caller's own Unix group, which TritonDrive does not use: that
// changes nothing.
func chown(ctx context.Context, g adapter.Grant, p string, in *fuse.SetAttrIn) syscall.Errno {
	uid, uok := in.GetUID()
	gid, gok := in.GetGID()
	if !uok && !gok {
		return 0
	}
	e, err := g.Volume.Stat(g.Context(ctx), p)
	if err != nil {
		return errno(err)
	}
	owner, group := e.Owner, e.Group
	if uok && uid != nobodyID {
		owner = int64(uid)
	}
	if ca, ok := fuse.FromContext(ctx); gok && gid != nobodyID && (!ok || gid != ca.Gid) {
		group = int64(gid)
	}
	return errno(g.Volume.Chown(g.Context(ctx), p, owner, group))
}

// nobodyID is the user and group an entry without an owner or group shows.
const nobodyID = 65534

// ids returns the user and group ids an entry shows.
func ids(e vfs.Entry) (uint32, uint32) {
	uid, gid := uint32(nobodyID), uint32(nobodyID)
	if e.Owner > 0 {
		uid = uint32(e.Owner)
	}
	if e.Group > 0 {
		gid = uint32(e.Group)
	}
	return uid, gid
}
