package vfs

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Symbolic links and extended attributes (ADR-0024).

const (
	// MaxLinkTarget is the longest symbolic link target, in bytes: Linux's
	// PATH_MAX without its terminating NUL.
	MaxLinkTarget = 4095
	// MaxLinks is how many symbolic links Resolve follows for one path,
	// as Linux does.
	MaxLinks = 40
	// XattrSpace is how much room one entry's extended attributes may
	// take: every name and value, plus a byte each.
	XattrSpace = meta.XattrSpace
	// MaxXattrName is the longest extended attribute name, as on Linux.
	MaxXattrName = 255
	// XattrPrefix is the namespace extended attributes must be in.
	XattrPrefix = "user."
)

// XattrHow says what SetXattr may do: XattrAny creates or replaces,
// XattrCreate fails with fs.ErrExist if the attribute exists, XattrReplace
// with ErrNoAttr if it does not.
type XattrHow = meta.XattrHow

const (
	XattrAny     = meta.XattrAny
	XattrCreate  = meta.XattrCreate
	XattrReplace = meta.XattrReplace
)

// Symlink creates a symbolic link at p to target, which is stored as given
// and never checked: like a POSIX link, it may name nothing.
func (v *Volume) Symlink(ctx context.Context, target, p string) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err == nil && (target == "" || len(target) > MaxLinkTarget || strings.IndexByte(target, 0) >= 0) {
		err = fs.ErrInvalid
	}
	if err != nil {
		return pathErr("symlink", p, err)
	}
	dir, name, err := v.parent(ctx, c)
	var nw meta.New
	if err == nil {
		nw, err = v.newInode(ctx, dir, meta.Symlink, 0o777)
	}
	if err == nil {
		nw.Target = target
		err = v.fs.guarded(ctx, func() error {
			_, err := v.fs.meta.CreateNew(ctx, v.rec.ID, dir.ID, name, nw)
			return err
		}, dir.ID)
	}
	if err == nil {
		v.fs.tell(ctx, Change{Dir: dir.ID, Name: name})
	}
	return pathErr("symlink", c, err)
}

// Readlink returns the target of the symbolic link at p; fs.ErrInvalid if
// p is not a link.
func (v *Volume) Readlink(ctx context.Context, p string) (string, error) {
	c, err := clean(p)
	if err != nil {
		return "", pathErr("readlink", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil && n.Kind != meta.Symlink {
		err = fs.ErrInvalid
	}
	if err != nil {
		return "", pathErr("readlink", c, err)
	}
	return n.Target, nil
}

// elem is one element of a path being resolved; link marks those that came
// from a link's target.
type elem struct {
	name string
	link bool
}

func elems(p string, link bool) []elem {
	var out []elem
	for _, name := range strings.Split(p, "/") {
		if name != "" && name != "." {
			out = append(out, elem{name, link})
		}
	}
	return out
}

// Resolve returns the path of the volume that p names below the folder
// root ("/" for the whole volume), following symbolic links as a POSIX
// system would, but never out of root: ".." in p itself stops at root, as
// it does in a share, while a link whose target is absolute, or climbs
// above root, is not followed and fails with ErrLinkOutside. A link as the
// last element of p is followed only if followLast. More than MaxLinks
// links fail with ErrLoop.
//
// The last element need not exist -- Resolve then returns where it would
// be, so a file can be created through a linked directory -- but every
// other element must be a directory, or a link to one.
func (v *Volume) Resolve(ctx context.Context, root, p string, followLast bool) (string, error) {
	r, err := clean(root)
	if err == nil && strings.IndexByte(p, 0) >= 0 {
		err = fs.ErrInvalid
	}
	if err != nil {
		return "", pathErr("resolve", p, err)
	}
	top, err := v.lookup(ctx, r)
	if err == nil && top.Kind != meta.Dir {
		err = ErrNotDir
	}
	if err != nil {
		return "", pathErr("resolve", r, err)
	}
	type step struct {
		name string
		id   int64
	}
	var at []step // the directories below root walked into, then the last element
	dir := func() int64 {
		if len(at) == 0 {
			return top.ID
		}
		return at[len(at)-1].id
	}
	where := func(extra ...string) string {
		names := []string{r}
		for _, s := range at {
			names = append(names, s.name)
		}
		return path.Join(append(names, extra...)...)
	}
	pending, links := elems(p, false), 0
	for len(pending) > 0 {
		e := pending[0]
		pending = pending[1:]
		if e.name == ".." {
			switch {
			case len(at) > 0:
				at = at[:len(at)-1]
			case e.link:
				return "", pathErr("resolve", p, ErrLinkOutside)
			}
			continue
		}
		last := len(pending) == 0
		n, err := v.child(ctx, dir(), e.name)
		if errors.Is(err, fs.ErrNotExist) && last {
			return where(e.name), nil
		}
		if err != nil {
			return "", pathErr("resolve", where(e.name), err)
		}
		if n.Kind == meta.Symlink && (followLast || !last) {
			if links++; links > MaxLinks {
				return "", pathErr("resolve", p, ErrLoop)
			}
			if path.IsAbs(n.Target) {
				return "", pathErr("resolve", where(e.name), ErrLinkOutside)
			}
			pending = append(elems(n.Target, true), pending...)
			continue
		}
		if !last && n.Kind != meta.Dir {
			return "", pathErr("resolve", where(e.name), ErrNotDir)
		}
		at = append(at, step{e.name, n.ID})
	}
	return where(), nil
}

// ---- Extended attributes ----------------------------------------------------------

// reservedXattrs starts the names of attributes no volume stores: the
// FUSE mount answers user.tritondrive.acl from ACLs (ADR-0026).
const reservedXattrs = "user.tritondrive."

// checkXattrName fails unless name is an attribute this package stores.
func checkXattrName(name string) error {
	switch {
	case !strings.HasPrefix(name, XattrPrefix):
		return ErrAttrNotSupported
	case len(name) == len(XattrPrefix) || len(name) > MaxXattrName || strings.IndexByte(name, 0) >= 0:
		return fs.ErrInvalid
	case strings.HasPrefix(name, reservedXattrs):
		return fs.ErrPermission
	}
	return nil
}

// attrTarget finds the entry at p for an attribute operation.
func (v *Volume) attrTarget(ctx context.Context, p, name string, write bool) (meta.Inode, string, error) {
	c, err := clean(p)
	if err == nil && write {
		err = v.writable()
	}
	if err == nil && name != "" {
		err = checkXattrName(name)
	}
	if err != nil {
		return meta.Inode{}, p, err
	}
	n, err := v.lookup(ctx, c)
	if err == nil {
		err = v.allow(ctx, n, xattrRight(name, write))
	}
	return n, c, err
}

// GetXattr returns the value of p's extended attribute name; ErrNoAttr if
// it has none of that name.
func (v *Volume) GetXattr(ctx context.Context, p, name string) ([]byte, error) {
	n, c, err := v.attrTarget(ctx, p, name, false)
	if err != nil {
		return nil, pathErr("getxattr", c, err)
	}
	val, ok := n.Xattrs[name]
	if !ok {
		return nil, pathErr("getxattr", c, ErrNoAttr)
	}
	return val, nil
}

// ListXattrs returns the names of p's extended attributes, sorted.
func (v *Volume) ListXattrs(ctx context.Context, p string) ([]string, error) {
	n, c, err := v.attrTarget(ctx, p, "", false)
	if err != nil {
		return nil, pathErr("listxattr", c, err)
	}
	names := make([]string, 0, len(n.Xattrs))
	for name := range n.Xattrs {
		if !strings.HasPrefix(name, reservedXattrs) { // the server's notes
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// SetXattr sets p's extended attribute name to value, as how allows. Only
// user.* attributes are stored (ErrAttrNotSupported for others), and not on
// symbolic links (fs.ErrPermission), as on Linux. They take no quota, but
// one entry's may take at most XattrSpace (ErrAttrSpace).
func (v *Volume) SetXattr(ctx context.Context, p, name string, value []byte, how XattrHow) error {
	n, c, err := v.attrTarget(ctx, p, name, true)
	if err == nil && n.Kind == meta.Symlink {
		err = fs.ErrPermission
	}
	if err == nil {
		err = v.fs.guarded(ctx, func() error { return v.fs.meta.SetXattr(ctx, n.ID, name, value, how) }, n.ID)
	}
	if err == nil {
		v.fs.tell(ctx, Change{Inode: n.ID})
	}
	return pathErr("setxattr", c, err)
}

// RemoveXattr removes p's extended attribute name; ErrNoAttr if it has none
// of that name.
func (v *Volume) RemoveXattr(ctx context.Context, p, name string) error {
	n, c, err := v.attrTarget(ctx, p, name, true)
	if err == nil && n.Kind == meta.Symlink {
		err = fs.ErrPermission
	}
	if err == nil {
		err = v.fs.guarded(ctx, func() error { return v.fs.meta.RemoveXattr(ctx, n.ID, name) }, n.ID)
	}
	if err == nil {
		v.fs.tell(ctx, Change{Inode: n.ID})
	}
	return pathErr("removexattr", c, err)
}
