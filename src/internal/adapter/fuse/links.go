//go:build linux

package fuse

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"
	"syscall"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Symbolic links and extended attributes (ADR-0024). The kernel resolves
// links itself, a name at a time, so the mount only stores and reads them;
// Samba refuses those that lead out of a share. Attributes are checked
// against the grants like everything else: reading them needs what looking
// a name up needs, changing them a writable grant.

var (
	_ gofs.NodeSymlinker     = (*node)(nil)
	_ gofs.NodeReadlinker    = (*node)(nil)
	_ gofs.NodeGetxattrer    = (*node)(nil)
	_ gofs.NodeListxattrer   = (*node)(nil)
	_ gofs.NodeSetxattrer    = (*node)(nil)
	_ gofs.NodeRemovexattrer = (*node)(nil)

	_ gofs.NodeReadlinker    = (*snapNode)(nil)
	_ gofs.NodeGetxattrer    = (*snapNode)(nil)
	_ gofs.NodeListxattrer   = (*snapNode)(nil)
	_ gofs.NodeSetxattrer    = (*snapNode)(nil)
	_ gofs.NodeRemovexattrer = (*snapNode)(nil)
)

// setxattr(2) flags.
const (
	xattrCreate  = 1
	xattrReplace = 2
)

func (n *node) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	if a, ok := n.c.replaying(ctx, n, name); ok && a.made != nil {
		return n.child(ctx, *a.made, out), 0
	}
	g, p, err := n.resolve(ctx, write)
	if err != 0 {
		return nil, n.request("symlink", err)
	}
	child := path.Join(p, name)
	if err := errno(g.Volume.Symlink(g.Context(ctx), target, child)); err != 0 {
		return nil, n.request("symlink", err)
	}
	e, serr := g.Volume.Stat(g.Context(ctx), child)
	if serr != nil {
		return nil, n.request("symlink", errno(serr))
	}
	n.request("symlink", 0)
	return n.child(ctx, e, out), 0
}

func (n *node) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	g, p, err := n.resolve(ctx, meta)
	if err != 0 {
		return nil, err
	}
	return readlink(g.Context(ctx), g.Volume, p)
}

func (n *snapNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	g, view, p, err := n.resolve(ctx, meta)
	if err != 0 {
		return nil, err
	}
	return readlink(g.Context(ctx), view, p)
}

func readlink(ctx context.Context, v *vfs.Volume, p string) ([]byte, syscall.Errno) {
	t, err := v.Readlink(ctx, p)
	if err != nil {
		return nil, errno(err)
	}
	return []byte(t), 0
}

// stored reports whether an attribute name is one the volume can hold. The
// kernel asks for security.capability before writes, and Samba for ACLs:
// those are answered here, without a request to the volume.
func stored(attr string) bool { return strings.HasPrefix(attr, vfs.XattrPrefix) }

// realNameAttr is how Samba's glusterfs_fuse module asks a folder for a
// name whatever its case (ADR-0033): the attribute's name carries the name
// a client typed, its value is the name as stored. Without an answer Samba
// reads the whole folder for every name it does not find as typed -- for
// every file it creates.
const realNameAttr = "glusterfs.get_real_filename:"

// realName answers realNameAttr. The value ends with a NUL, as Gluster's
// does: Samba copies it as a C string without ending it itself. No match is
// ENODATA, which Samba takes for "no such file"; EOPNOTSUPP, where the
// volume cannot answer, makes Samba read the folder itself.
func realName(ctx context.Context, v *vfs.Volume, dir, name string, dest []byte) (uint32, syscall.Errno) {
	real, err := v.RealName(ctx, dir, name)
	val := real + "\x00"
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		return 0, syscall.EOPNOTSUPP
	case errors.Is(err, fs.ErrNotExist):
		return 0, syscall.ENODATA
	case err != nil:
		return 0, errno(err)
	case len(dest) < len(val):
		return uint32(len(val)), syscall.ERANGE
	}
	return uint32(copy(dest, val)), 0
}

func (n *node) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	if typed, ok := strings.CutPrefix(attr, realNameAttr); ok {
		g, p, err := n.resolve(ctx, meta)
		if err != 0 {
			return 0, n.request("real_name", err)
		}
		size, err := realName(g.Context(ctx), g.Volume, p, typed, dest)
		if err == syscall.ERANGE {
			n.request("real_name", 0) // asked for the size first
		} else {
			n.request("real_name", err)
		}
		return size, err
	}
	if !stored(attr) {
		return 0, syscall.ENODATA
	}
	g, err := n.granted(ctx, meta)
	if err != 0 {
		return 0, err
	}
	if f := n.c.folders.holding(readerOf(g), n.id); f != nil && !isACLAttr(attr) {
		val, _, verr := f.GetXattr(n.id, attr)
		return attrValue(val, verr, dest)
	}
	p, err := n.place(ctx, g)
	if err != 0 {
		return 0, err
	}
	if isACLAttr(attr) {
		return getACL(ctx, g.Volume, p, dest)
	}
	return getxattr(g.Context(ctx), g.Volume, p, attr, dest)
}

func (n *snapNode) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	if strings.HasPrefix(attr, realNameAttr) {
		return 0, syscall.EOPNOTSUPP // a snapshot's view: Samba reads the folder
	}
	if !stored(attr) {
		return 0, syscall.ENODATA
	}
	g, view, p, err := n.resolve(ctx, meta)
	if err != 0 {
		return 0, err
	}
	if isACLAttr(attr) {
		return getACL(ctx, view, p, dest)
	}
	return getxattr(g.Context(ctx), view, p, attr, dest)
}

// getxattr copies an attribute's value into dest; if dest is too small --
// empty, when the caller asks for the size -- it returns the size and
// ERANGE, as go-fuse expects.
func getxattr(ctx context.Context, v *vfs.Volume, p, attr string, dest []byte) (uint32, syscall.Errno) {
	val, err := v.GetXattr(ctx, p, attr)
	return attrValue(val, err, dest)
}

// attrValue copies an attribute's value, or the error reading it, as
// getxattr does.
func attrValue(val []byte, err error, dest []byte) (uint32, syscall.Errno) {
	if err != nil {
		return 0, errno(err)
	}
	if len(dest) < len(val) {
		return uint32(len(val)), syscall.ERANGE
	}
	return uint32(copy(dest, val)), 0
}

func (n *node) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	g, err := n.granted(ctx, meta)
	if err != 0 {
		return 0, err
	}
	if f := n.c.folders.holding(readerOf(g), n.id); f != nil {
		names, _, lerr := f.ListXattrs(n.id)
		return attrNames(names, lerr, dest)
	}
	p, err := n.place(ctx, g)
	if err != 0 {
		return 0, err
	}
	return listxattr(g.Context(ctx), g.Volume, p, dest)
}

func (n *snapNode) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	g, view, p, err := n.resolve(ctx, meta)
	if err != 0 {
		return 0, err
	}
	return listxattr(g.Context(ctx), view, p, dest)
}

// listxattr writes the attributes' names into dest, each ending in a NUL.
func listxattr(ctx context.Context, v *vfs.Volume, p string, dest []byte) (uint32, syscall.Errno) {
	names, err := v.ListXattrs(ctx, p)
	return attrNames(names, err, dest)
}

// attrNames writes attribute names, or the error listing them, as listxattr
// does.
func attrNames(names []string, err error, dest []byte) (uint32, syscall.Errno) {
	if err != nil {
		return 0, errno(err)
	}
	var b []byte
	for _, name := range names {
		if !isACLAttr(name) {
			b = append(append(b, name...), 0)
		}
	}
	if len(dest) < len(b) {
		return uint32(len(b)), syscall.ERANGE
	}
	return uint32(copy(dest, b)), 0
}

func (n *node) Setxattr(ctx context.Context, attr string, data []byte, flags uint32) syscall.Errno {
	how := vfs.XattrAny
	switch flags {
	case 0:
	case xattrCreate:
		how = vfs.XattrCreate
	case xattrReplace:
		how = vfs.XattrReplace
	default:
		return syscall.EINVAL
	}
	if !stored(attr) {
		return syscall.EOPNOTSUPP
	}
	g, p, err := n.resolve(ctx, write)
	if err != 0 {
		return n.request("setxattr", err)
	}
	if isACLAttr(attr) {
		if data == nil {
			data = []byte{}
		}
		return n.request("setacl", setACL(ctx, g, p, data))
	}
	return n.request("setxattr", errno(g.Volume.SetXattr(g.Context(ctx), p, attr, data, how)))
}

func (n *node) Removexattr(ctx context.Context, attr string) syscall.Errno {
	if !stored(attr) {
		return syscall.EOPNOTSUPP
	}
	g, p, err := n.resolve(ctx, write)
	if err != 0 {
		return n.request("removexattr", err)
	}
	if isACLAttr(attr) {
		return n.request("setacl", setACL(ctx, g, p, nil))
	}
	return n.request("removexattr", errno(g.Volume.RemoveXattr(g.Context(ctx), p, attr)))
}

func (n *snapNode) Setxattr(context.Context, string, []byte, uint32) syscall.Errno {
	return n.request("setxattr", syscall.EROFS)
}

func (n *snapNode) Removexattr(context.Context, string) syscall.Errno {
	return n.request("removexattr", syscall.EROFS)
}

var (
	_ gofs.NodeLinker = (*node)(nil)
	_ gofs.NodeLinker = (*snapNode)(nil)
)

// Link gives a file another name in the same share (a hard link,
// ADR-0025). The kernel then holds one node for both names: both have the
// inode's number.
func (n *node) Link(ctx context.Context, target gofs.InodeEmbedder, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	src, ok := target.(*node)
	if !ok || src.shareID != n.shareID {
		return nil, n.request("link", syscall.EXDEV)
	}
	g, dir, err := n.resolve(ctx, write)
	if err != 0 {
		return nil, n.request("link", err)
	}
	_, from, err := src.resolve(ctx, write)
	if err != 0 {
		return nil, n.request("link", err)
	}
	child := path.Join(dir, name)
	if err := errno(g.Volume.Link(g.Context(ctx), from, child)); err != 0 {
		return nil, n.request("link", err)
	}
	e, serr := g.Volume.Stat(g.Context(ctx), child)
	if serr != nil {
		return nil, n.request("link", errno(serr))
	}
	n.request("link", 0)
	return n.child(ctx, e, out), 0
}

func (n *snapNode) Link(context.Context, gofs.InodeEmbedder, string, *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	return nil, n.request("link", syscall.EROFS)
}
