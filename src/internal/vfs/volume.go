package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Entry describes one directory entry.
type Entry struct {
	Name string
	// Size is a file's length, or a symbolic link's target's.
	Size int64
	// Mode is the permission bits, plus fs.ModeDir for directories and
	// fs.ModeSymlink for symbolic links.
	Mode    fs.FileMode
	ModTime time.Time
	// ChangeTime is when the entry last changed in any way: its content,
	// mode, owner, ACL, extended attributes, links, or -- for a
	// directory -- its entries. NFSv4 clients judge their caches by it.
	ChangeTime time.Time
	IsDir      bool
	// ID identifies the file or directory for as long as it exists,
	// across renames; ids are never reused. PathOf finds it again.
	ID int64
	// Target is a symbolic link's target; "" for anything else.
	Target string
	// Links is how many names the entry has: more than 1 for a file with
	// hard links (ADR-0025), 1 otherwise.
	Links int
	// Owner and Group are the user and group ids the entry belongs to; 0
	// for none. HasACL reports an ACL; Mode's permission bits then are
	// what it amounts to (ADR-0026).
	Owner, Group int64
	HasACL       bool
	// Retention is a file's retention and legal hold (ADR-0074), active
	// or not; zero if it never had one.
	Retention Retention
}

// IsLink reports whether the entry is a symbolic link.
func (e Entry) IsLink() bool { return e.Mode&fs.ModeSymlink != 0 }

// FileInfo returns the entry as an fs.FileInfo.
func (e Entry) FileInfo() fs.FileInfo { return fileInfo{e} }

type fileInfo struct{ e Entry }

func (i fileInfo) Name() string       { return i.e.Name }
func (i fileInfo) Size() int64        { return i.e.Size }
func (i fileInfo) Mode() fs.FileMode  { return i.e.Mode }
func (i fileInfo) ModTime() time.Time { return i.e.ModTime }
func (i fileInfo) IsDir() bool        { return i.e.IsDir }
func (i fileInfo) Sys() any           { return nil }

// Uid and Gid are the owner's and group's ids, 0 for none: SFTP shows them
// (pkg/sftp's FileInfoUidGid).
func (i fileInfo) Uid() uint32 { return uint32(i.e.Owner) }
func (i fileInfo) Gid() uint32 { return uint32(i.e.Group) }

// entry describes an inode: with an ACL, its mode shows what the ACL
// amounts to.
func (v *Volume) entry(ctx context.Context, n meta.Inode, name string) Entry {
	e := entryOf(n, name)
	// Logged writes not merged yet changed the file (ADR-0054).
	if v.at == nil && n.Kind == meta.File && v.fs.wlog != nil {
		if t, ok := v.fs.nodes.loggedTime(n.ID); ok && t.After(e.ModTime) {
			e.ModTime = t
			if t.After(e.ChangeTime) {
				e.ChangeTime = t
			}
		}
	}
	if n.ACLID != 0 && n.Kind != meta.Symlink {
		if a, err := v.fs.acl(ctx, n.ACLID); err == nil {
			e.Mode = e.Mode&^fs.ModePerm | fs.FileMode(a.Mode(n.Owner, n.Group))
		}
	}
	return e
}

func entryOf(n meta.Inode, name string) Entry {
	e := Entry{Name: name, Size: n.Size, Mode: fs.FileMode(n.Mode) & fs.ModePerm, ModTime: n.MTime, ChangeTime: n.CTime, IsDir: n.Kind == meta.Dir, ID: n.ID, Links: max(n.Links, 1),
		Owner: n.Owner, Group: n.Group, HasACL: n.ACLID != 0}
	if _, ok := n.Xattrs[retentionXattr]; ok && n.Kind == meta.File {
		e.Retention = retentionOf(n)
	}
	switch n.Kind {
	case meta.Dir:
		e.Mode |= fs.ModeDir
		e.Size = 0
	case meta.Symlink:
		e.Mode = fs.ModeSymlink | 0o777
		e.Target = n.Target
	}
	return e
}

// Volume is one volume's namespace. Paths are slash-separated and relative
// to the volume's root; "", "/" and "." all name the root, and ".." cannot
// climb above it.
//
// Path operations never follow symbolic links: a link names itself, like
// os.Lstat sees it, and a link in the middle of a path is not a directory.
// Volume.Resolve follows them, for adapters whose clients do not.
//
// A Volume from Snapshot is that snapshot's read-only view: it reads
// entries as they were, ids included, and every change fails with
// ErrReadOnly.
type Volume struct {
	fs   *FS
	rec  meta.Volume
	at   *meta.View // nil: the live volume
	snap Snapshot
	// area names the hidden area this view is rooted at: UploadArea
	// (ADR-0032) or DiskArea (ADR-0056); "" for the volume itself.
	area string
	// wait marks a handle from WaitWhileLocked (ADR-0046).
	wait bool
}

// Name returns the volume's name: its current one, if it was renamed since
// v was looked up.
// ID is the volume's lasting identity: unlike its name, it never changes
// (ADR-0052). What protocols keep of a volume in memory goes by it.
func (v *Volume) ID() int64 { return v.rec.ID }

func (v *Volume) Name() string {
	name, _ := v.fs.changes.of(v.rec)
	return name
}

// VolumeIdent identifies what a Volume shows, comparably: the same for
// every Volume opened for the same volume -- or the same snapshot's view,
// or hidden area -- of the same filesystem. Grants open their volumes anew
// each time they are read, so the pointers differ.
type VolumeIdent struct {
	fs   *FS
	id   int64
	gen  int64 // the snapshot's generation; 0 for the live volume
	area string
}

// Ident returns what the Volume shows.
func (v *Volume) Ident() VolumeIdent {
	id := VolumeIdent{fs: v.fs, id: v.rec.ID, area: v.area}
	if v.at != nil {
		id.gen = v.at.Gen
	}
	return id
}

// ReadOnly reports whether this is a snapshot's view.
func (v *Volume) ReadOnly() bool { return v.at != nil }

// SnapshotInfo describes the snapshot a view shows; false for the live
// volume.
func (v *Volume) SnapshotInfo() (Snapshot, bool) { return v.snap, v.at != nil }

// get, child and children read the live namespace or the snapshot's view.
// child and children never show the hidden areas (uploads.go).
//
// A private volume that is locked refuses them all (ADR-0045), so every
// read and change of its files does.
func (v *Volume) get(ctx context.Context, id int64) (meta.Inode, error) {
	if err := v.unlocked(); err != nil {
		return meta.Inode{}, err
	}
	if v.at != nil {
		return v.fs.meta.GetAt(ctx, *v.at, id)
	}
	return v.fs.meta.Get(ctx, id)
}

func (v *Volume) child(ctx context.Context, parent int64, name string) (meta.Inode, error) {
	if err := v.unlocked(); err != nil {
		return meta.Inode{}, err
	}
	if v.hides(parent, name) {
		return meta.Inode{}, fs.ErrNotExist
	}
	if v.at != nil {
		return v.fs.meta.LookupAt(ctx, *v.at, parent, name)
	}
	return v.fs.meta.Lookup(ctx, parent, name)
}

func (v *Volume) children(ctx context.Context, parent int64) ([]meta.Inode, error) {
	if err := v.unlocked(); err != nil {
		return nil, err
	}
	var kids []meta.Inode
	var err error
	if v.at != nil {
		kids, err = v.fs.meta.ChildrenAt(ctx, *v.at, parent)
	} else {
		kids, err = v.fs.meta.Children(ctx, parent)
	}
	return v.withoutArea(parent, kids), err
}

// writable fails on a snapshot's view.
func (v *Volume) writable() error {
	if v.at != nil {
		return ErrReadOnly
	}
	return nil
}

// Profile returns the durability profile the volume's new blocks are
// stored under: its current one, if it changed since v was looked up.
func (v *Volume) Profile() string {
	_, profile := v.fs.changes.of(v.rec)
	return profile
}

// Info returns the volume's current usage and free space.
func (v *Volume) Info(ctx context.Context) (VolumeInfo, error) {
	rec, err := v.fs.meta.VolumeByID(ctx, v.rec.ID)
	if err != nil {
		return VolumeInfo{}, mapErr(err)
	}
	return v.fs.info(ctx, rec), nil
}

func pathErr(op, p string, err error) error {
	if err == nil {
		return nil
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return err
	}
	return &fs.PathError{Op: op, Path: p, Err: mapErr(err)}
}

// clean returns the canonical form of a path: absolute, without "." or ".."
// elements or trailing slashes.
func clean(p string) (string, error) {
	if strings.IndexByte(p, 0) >= 0 {
		return "", fs.ErrInvalid
	}
	return path.Clean("/" + p), nil
}

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 && !strings.ContainsAny(name, "/\x00")
}

// lookup resolves a cleaned path. The root's record is read only when
// asked for: below it, its id is all a lookup needs.
func (v *Volume) lookup(ctx context.Context, p string) (meta.Inode, error) {
	if p == "/" {
		return v.get(ctx, v.rec.Root)
	}
	n := meta.Inode{ID: v.rec.Root, Kind: meta.Dir}
	var err error
	for _, name := range strings.Split(p[1:], "/") {
		if n.Kind != meta.Dir {
			return meta.Inode{}, ErrNotDir
		}
		if n, err = v.child(ctx, n.ID, name); err != nil {
			return meta.Inode{}, err
		}
	}
	return n, nil
}

// parent resolves the directory holding a cleaned, non-root path.
func (v *Volume) parent(ctx context.Context, p string) (meta.Inode, string, error) {
	if p == "/" {
		return meta.Inode{}, "", fs.ErrInvalid
	}
	dir, name := path.Split(p)
	if !validName(name) {
		return meta.Inode{}, "", fs.ErrInvalid
	}
	n, err := v.lookup(ctx, path.Clean(dir))
	if err != nil {
		return meta.Inode{}, "", err
	}
	if n.Kind != meta.Dir {
		return meta.Inode{}, "", ErrNotDir
	}
	if v.hides(n.ID, name) {
		return meta.Inode{}, "", fs.ErrPermission
	}
	return n, name, nil
}

// Stat describes the entry at p, a symbolic link itself if p names one.
// The root's name is "/".
func (v *Volume) Stat(ctx context.Context, p string) (Entry, error) {
	c, err := clean(p)
	if err != nil {
		return Entry{}, pathErr("stat", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err != nil {
		return Entry{}, pathErr("stat", c, err)
	}
	return v.entry(ctx, n, path.Base(c)), nil
}

// StatID describes the entry with the given id (Entry.ID) as Stat describes
// it at a path whose last element is name, in one read where Stat reads
// each folder of the path: for a caller that found the entry's path
// already (PathIn) and reads the entry again. It fails with
// fs.ErrNotExist if there is no such entry in this volume.
func (v *Volume) StatID(ctx context.Context, id int64, name string) (Entry, error) {
	n, err := v.inode(ctx, id)
	if err != nil {
		return Entry{}, pathErr("stat", fmt.Sprintf("#%d", id), err)
	}
	return v.entry(ctx, n, name), nil
}

// StatAt describes the entry name in the directory with the given id, as
// Stat describes the directory's path joined with name, in one read. name
// is one element: not empty, ".", "..", nor holding a slash.
func (v *Volume) StatAt(ctx context.Context, dir int64, name string) (Entry, error) {
	where := fmt.Sprintf("#%d/%s", dir, name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return Entry{}, pathErr("stat", where, fs.ErrInvalid)
	}
	n, err := v.child(ctx, dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		// No such name, or no such directory: which, as Stat would say.
		if d, derr := v.inode(ctx, dir); derr != nil {
			err = derr
		} else if d.Kind != meta.Dir {
			err = ErrNotDir
		}
	}
	if err != nil {
		return Entry{}, pathErr("stat", where, err)
	}
	return v.entry(ctx, n, name), nil
}

// inode reads the entry with the given id, failing with fs.ErrNotExist if
// it is not in this volume.
func (v *Volume) inode(ctx context.Context, id int64) (meta.Inode, error) {
	n, err := v.get(ctx, id)
	if err == nil && n.Volume != v.rec.ID {
		err = fs.ErrNotExist
	}
	return n, err
}

// PathOf returns the current path of the file or directory with the given
// id (Entry.ID): "/" for the root, and for a file with hard links the path
// of its first name. It fails with fs.ErrNotExist if there is no such entry
// in this volume.
func (v *Volume) PathOf(ctx context.Context, id int64) (string, error) {
	if ps, ok, err := v.pathsUp(ctx, id, true); ok {
		if err != nil {
			return "", pathErr("lookup", fmt.Sprintf("#%d", id), err)
		}
		return ps[0], nil
	}
	var names []string
	for range meta.MaxDepth {
		n, err := v.get(ctx, id)
		if err == nil && n.Volume != v.rec.ID {
			err = fs.ErrNotExist
		}
		if err != nil {
			return "", pathErr("lookup", fmt.Sprintf("#%d", id), err)
		}
		if n.ID == v.rec.Root {
			slices.Reverse(names)
			return "/" + strings.Join(names, "/"), nil
		}
		if n.Parent == 0 {
			return "", pathErr("lookup", fmt.Sprintf("#%d", id), fs.ErrNotExist)
		}
		names, id = append(names, n.Name), n.Parent
	}
	return "", pathErr("lookup", fmt.Sprintf("#%d", id), errors.New("directory tree too deep"))
}

// List returns a directory's entries sorted by name.
func (v *Volume) List(ctx context.Context, p string) ([]Entry, error) {
	c, err := clean(p)
	if err != nil {
		return nil, pathErr("readdir", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err != nil {
		return nil, pathErr("readdir", c, err)
	}
	if n.Kind != meta.Dir {
		return nil, pathErr("readdir", c, ErrNotDir)
	}
	if err := v.allow(ctx, n, acl.ListDirectory); err != nil {
		return nil, pathErr("readdir", c, err)
	}
	kids, err := v.children(ctx, n.ID)
	if err != nil {
		return nil, pathErr("readdir", c, err)
	}
	out := make([]Entry, len(kids))
	for i, k := range kids {
		out[i] = v.entry(ctx, k, k.Name)
	}
	return out, nil
}

// Mkdir creates a directory; its parent must exist.
func (v *Volume) Mkdir(ctx context.Context, p string, perm fs.FileMode) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("mkdir", p, err)
	}
	dir, name, err := v.parent(ctx, c)
	var nw meta.New
	if err == nil {
		nw, err = v.newInode(ctx, dir, meta.Dir, uint32(perm&fs.ModePerm))
	}
	if err == nil {
		err = v.fs.guarded(ctx, func() error {
			_, err := v.fs.meta.CreateNew(ctx, v.rec.ID, dir.ID, name, nw)
			return err
		}, dir.ID)
	}
	if err == nil {
		v.fs.tell(ctx, Change{Dir: dir.ID, Name: name})
	}
	return pathErr("mkdir", c, err)
}

// MkdirAll creates a directory and any missing parents. It succeeds if the
// directory exists.
func (v *Volume) MkdirAll(ctx context.Context, p string, perm fs.FileMode) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("mkdir", p, err)
	}
	n, err := v.fs.meta.Get(ctx, v.rec.Root)
	if err != nil || c == "/" {
		return pathErr("mkdir", c, err)
	}
	for _, name := range strings.Split(c[1:], "/") {
		if !validName(name) {
			return pathErr("mkdir", c, fs.ErrInvalid)
		}
		if v.hides(n.ID, name) {
			return pathErr("mkdir", c, fs.ErrPermission)
		}
		next, err := v.fs.meta.Lookup(ctx, n.ID, name)
		if errors.Is(err, fs.ErrNotExist) {
			var nw meta.New
			if nw, err = v.newInode(ctx, n, meta.Dir, uint32(perm&fs.ModePerm)); err != nil {
				return pathErr("mkdir", c, err)
			}
			err = v.fs.guarded(ctx, func() error {
				var err error
				next, err = v.fs.meta.CreateNew(ctx, v.rec.ID, n.ID, name, nw)
				return err
			}, n.ID)
			if err == nil {
				v.fs.tell(ctx, Change{Dir: n.ID, Name: name})
			}
			if errors.Is(err, fs.ErrExist) { // created concurrently
				next, err = v.fs.meta.Lookup(ctx, n.ID, name)
			}
		}
		if err != nil {
			return pathErr("mkdir", c, err)
		}
		if next.Kind != meta.Dir {
			return pathErr("mkdir", c, ErrNotDir)
		}
		n = next
	}
	return nil
}

// Remove deletes a file or an empty directory.
func (v *Volume) Remove(ctx context.Context, p string) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("remove", p, err)
	}
	if c == "/" {
		return pathErr("remove", c, fs.ErrInvalid)
	}
	n, err := v.lookup(ctx, c)
	if err == nil {
		err = v.mayDeleteName(ctx, n)
	}
	if err == nil {
		err = v.mayReplace(ctx, n)
	}
	if err == nil {
		err = v.mayRemove(ctx, n, c)
	}
	if err == nil {
		err = v.fs.guarded(ctx, func() error {
			return v.fs.meta.Apply(ctx, meta.Change{Volume: v.rec.ID, Unlink: []meta.Name{nameOf(n)}, RequireEmpty: true})
		}, n.ID, n.Parent)
	}
	if err == nil {
		v.fs.tell(ctx, unlinked(n))
	}
	return pathErr("remove", c, err)
}

// nameOf is the name an inode was looked up by.
func nameOf(n meta.Inode) meta.Name { return meta.Name{Parent: n.Parent, Name: n.Name} }

// mayDeleteName checks ctx's actor may delete n, found by a name, from that
// name's directory.
func (v *Volume) mayDeleteName(ctx context.Context, n meta.Inode) error {
	if ActorOf(ctx).System || n.ACLID == 0 && n.Parent == 0 {
		return nil
	}
	dir, err := v.get(ctx, n.Parent)
	if err != nil {
		return err
	}
	return v.mayDelete(ctx, dir, n)
}

// mayDeleteTree checks ctx's actor may delete everything below the
// directory n, and that no file there is retained (ADR-0074), whoever
// asks.
func (v *Volume) mayDeleteTree(ctx context.Context, n meta.Inode) error {
	system := ActorOf(ctx).System
	if system && !v.keepsFiles() {
		return nil
	}
	queue := []meta.Inode{n}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		kids, err := v.children(ctx, d.ID)
		if err != nil {
			return err
		}
		for _, k := range kids {
			if !system {
				if err := v.mayDelete(ctx, d, k); err != nil {
					return err
				}
			}
			if err := v.mayChange(k); err != nil {
				return err
			}
			if k.Kind == meta.Dir {
				queue = append(queue, k)
			}
		}
	}
	return nil
}

// RemoveAll deletes p and everything below it. It succeeds if p does not
// exist. On the root it empties the volume.
func (v *Volume) RemoveAll(ctx context.Context, p string) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("removeall", p, err)
	}
	n, err := v.lookup(ctx, c)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return pathErr("removeall", c, err)
	}
	if c != "/" {
		err = v.mayDeleteName(ctx, n)
	}
	if err == nil {
		err = v.mayReplace(ctx, n)
	}
	if err == nil && n.Kind == meta.Dir {
		err = v.mayDeleteTree(ctx, n)
	}
	if err == nil {
		err = v.mayRemove(ctx, n, c)
	}
	if err != nil {
		return pathErr("removeall", c, err)
	}
	names, gone, ids := []meta.Name{nameOf(n)}, []meta.Inode{n}, []int64{n.ID, n.Parent}
	if c == "/" {
		kids, err := v.children(ctx, n.ID)
		if err != nil {
			return pathErr("removeall", c, err)
		}
		names, gone, ids = names[:0], kids, ids[:1]
		for _, k := range kids {
			names = append(names, nameOf(k))
			ids = append(ids, k.ID)
		}
		if len(names) == 0 {
			return nil
		}
	}
	// What was below a folder removed goes with its name: its files are
	// not guarded one by one.
	if err := v.fs.guarded(ctx, func() error {
		return v.fs.meta.Apply(ctx, meta.Change{Volume: v.rec.ID, Unlink: names})
	}, ids...); err != nil {
		return pathErr("removeall", c, err)
	}
	for _, k := range gone {
		v.fs.tell(ctx, unlinked(k))
	}
	return nil
}

// Rename moves oldPath to newPath atomically. An existing file at newPath is
// replaced by a file, an empty directory by a directory; a directory cannot
// move below itself.
func (v *Volume) Rename(ctx context.Context, oldPath, newPath string) error {
	oc, err := clean(oldPath)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("rename", oldPath, err)
	}
	nc, err := clean(newPath)
	if err != nil {
		return pathErr("rename", newPath, err)
	}
	if oc == "/" || nc == "/" {
		return pathErr("rename", oc, fs.ErrInvalid)
	}
	src, err := v.lookup(ctx, oc)
	if err != nil {
		return pathErr("rename", oc, err)
	}
	if oc == nc {
		return nil
	}
	dir, name, err := v.parent(ctx, nc)
	if err != nil {
		return pathErr("rename", nc, err)
	}
	ch := meta.Change{Volume: v.rec.ID, Rename: &meta.RenameUpdate{Inode: src.ID, OldParent: src.Parent, OldName: src.Name, NewParent: dir.ID, NewName: name}}
	dst, err := v.fs.meta.Lookup(ctx, dir.ID, name)
	switch {
	case err == nil && dst.ID == src.ID:
		return nil
	case err == nil && src.Kind == meta.Dir && dst.Kind != meta.Dir:
		return pathErr("rename", nc, ErrNotDir)
	case err == nil && src.Kind != meta.Dir && dst.Kind == meta.Dir:
		return pathErr("rename", nc, ErrIsDir)
	case err == nil:
		ch.Unlink, ch.RequireEmpty = []meta.Name{nameOf(dst)}, true
		if err := v.mayDelete(ctx, dir, dst); err != nil {
			return pathErr("rename", nc, err)
		}
		if err := v.mayChange(dst); err != nil {
			return pathErr("rename", nc, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return pathErr("rename", nc, err)
	}
	// Moving takes deleting the old name and adding to the new folder. A
	// retained file stays where it is; a folder holding some may move.
	if err := v.mayDeleteName(ctx, src); err != nil {
		return pathErr("rename", oc, err)
	}
	if err := v.mayChange(src); err != nil {
		return pathErr("rename", oc, err)
	}
	if err := v.allow(ctx, dir, adding(src.Kind)); err != nil {
		return pathErr("rename", nc, err)
	}
	if err := v.mayRemove(ctx, src, oc); err != nil {
		return pathErr("rename", oc, err)
	}
	ids := []int64{src.ID, src.Parent, dir.ID}
	if ch.Unlink != nil {
		if err := v.mayRemove(ctx, dst, nc); err != nil {
			return pathErr("rename", nc, err)
		}
		ids = append(ids, dst.ID)
	}
	if err := v.fs.guarded(ctx, func() error { return v.fs.meta.Apply(ctx, ch) }, ids...); err != nil {
		return pathErr("rename", nc, err)
	}
	v.fs.tell(ctx, Change{Dir: dir.ID, Name: name, Inode: src.ID, OldDir: src.Parent, OldName: src.Name})
	return nil
}

// Chmod changes the permission bits of p. A symbolic link keeps its
// permissions, as on Linux: they mean nothing.
func (v *Volume) Chmod(ctx context.Context, p string, mode fs.FileMode) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("chmod", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil {
		err = v.allow(ctx, n, acl.WriteAttributes)
	}
	// An entry with an ACL keeps its mode: the ACL decides (ADR-0026), and
	// cp -p, rsync -a and SFTP clients set modes as a matter of course.
	if err == nil && n.Kind != meta.Symlink && n.ACLID == 0 {
		if err = v.fs.guarded(ctx, func() error {
			return v.fs.meta.SetAttr(ctx, n.ID, uint32(mode&fs.ModePerm), n.MTime)
		}, n.ID); err == nil {
			v.fs.tell(ctx, Change{Inode: n.ID})
		}
	}
	return pathErr("chmod", c, err)
}

// Chtimes changes the modification time of p.
func (v *Volume) Chtimes(ctx context.Context, p string, mtime time.Time) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("chtimes", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil {
		err = v.allow(ctx, n, acl.WriteAttributes)
	}
	if err == nil {
		// S3 takes a file whose time changed for another version
		// (ADR-0073): a retained file keeps its time.
		err = v.mayChange(n)
	}
	if err == nil {
		// Logged writes are merged first: merging sets the time of the
		// last of them (ADR-0054).
		err = v.fs.settleFile(ctx, n.ID)
	}
	if err == nil {
		err = v.fs.guarded(ctx, func() error { return v.fs.meta.SetAttr(ctx, n.ID, n.Mode, mtime) }, n.ID)
	}
	if err == nil {
		v.fs.tell(ctx, Change{Inode: n.ID})
	}
	return pathErr("chtimes", c, err)
}

// Truncate changes the size of the file at p.
func (v *Volume) Truncate(ctx context.Context, p string, size int64) error {
	f, err := v.OpenFile(ctx, p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Abort()
		return err
	}
	return f.Close()
}

// Open opens a file for reading.
func (v *Volume) Open(ctx context.Context, p string) (*File, error) {
	return v.OpenFile(ctx, p, os.O_RDONLY, 0)
}

// Create creates or truncates a file for reading and writing.
func (v *Volume) Create(ctx context.Context, p string) (*File, error) {
	return v.OpenFile(ctx, p, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
}

// OpenFile opens a file with os.OpenFile flags: O_RDONLY, O_WRONLY or
// O_RDWR, with O_CREATE, O_EXCL, O_TRUNC and O_APPEND. Directories cannot be
// opened (use List), nor symbolic links (use Resolve first). The handle keeps ctx's values but not its cancellation:
// it outlives the request that opened it.
func (v *Volume) OpenFile(ctx context.Context, p string, flag int, perm fs.FileMode) (*File, error) {
	c, err := clean(p)
	if err == nil && flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		err = v.writable()
	}
	if err != nil {
		return nil, pathErr("open", p, err)
	}
	n, err := v.lookup(ctx, c)
	made := false
	switch {
	case err == nil && flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0:
		return nil, pathErr("open", c, fs.ErrExist)
	case errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE != 0:
		var dir meta.Inode
		var name string
		if dir, name, err = v.parent(ctx, c); err != nil {
			return nil, pathErr("open", c, err)
		}
		var nw meta.New
		if nw, err = v.newInode(ctx, dir, meta.File, uint32(perm&fs.ModePerm)); err != nil {
			return nil, pathErr("open", c, err)
		}
		err = v.fs.guarded(ctx, func() error {
			var err error
			n, err = v.fs.meta.CreateNew(ctx, v.rec.ID, dir.ID, name, nw)
			return err
		}, dir.ID)
		made = err == nil
		if made {
			v.fs.tell(ctx, Change{Dir: dir.ID, Name: name})
		}
		if errors.Is(err, fs.ErrExist) && flag&os.O_EXCL == 0 { // created concurrently
			n, err = v.fs.meta.Lookup(ctx, dir.ID, name)
		}
	}
	if err != nil {
		return nil, pathErr("open", c, err)
	}
	switch n.Kind {
	case meta.Dir:
		return nil, pathErr("open", c, ErrIsDir)
	case meta.Symlink:
		return nil, pathErr("open", c, ErrSymlink)
	}
	// Whoever makes a file may open it as they asked; anyone else needs the
	// rights, checked when the file is opened, as POSIX and Windows do.
	if !made {
		if err := v.allow(ctx, n, openRights(flag)); err != nil {
			return nil, pathErr("open", c, err)
		}
	}
	// A retained file opens for reading only (ADR-0074).
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_TRUNC|os.O_APPEND) != 0 {
		if err := v.mayChange(n); err != nil {
			return nil, pathErr("open", c, err)
		}
	}
	// Truncating on open writes over all of the file.
	if !made && flag&os.O_TRUNC != 0 && flag&(os.O_WRONLY|os.O_RDWR) != 0 && v.at == nil {
		if err := v.fs.filelocks.check(n.ID, ActorOf(ctx).Protocol, 0, n.Size-1, true); err != nil {
			return nil, pathErr("open", c, err)
		}
	}
	f, err := v.newFile(ctx, n, c, flag)
	if err != nil {
		return nil, pathErr("open", c, err)
	}
	return f, nil
}

// openRights are the rights opening a file with flag needs: appending
// alone needs AppendData, any other write WriteData.
func openRights(flag int) acl.Mask {
	var m acl.Mask
	if flag&(os.O_WRONLY|os.O_RDWR) != os.O_WRONLY {
		m |= acl.ReadData
	}
	switch {
	case flag&os.O_TRUNC != 0:
		m |= acl.WriteData
	case flag&(os.O_WRONLY|os.O_RDWR) != 0 && flag&os.O_APPEND != 0:
		m |= acl.AppendData
	case flag&(os.O_WRONLY|os.O_RDWR) != 0:
		m |= acl.WriteData
	}
	return m
}

// ReadFile returns the whole content of the file at p.
func (v *Volume) ReadFile(ctx context.Context, p string) ([]byte, error) {
	f, err := v.Open(ctx, p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, f.Size())
	if _, err := f.ReadAtContext(ctx, buf, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return buf, nil
}

// WriteFile creates or replaces the file at p with data.
func (v *Volume) WriteFile(ctx context.Context, p string, data []byte, perm fs.FileMode) error {
	f, err := v.OpenFile(ctx, p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.WriteAtContext(ctx, data, 0); err != nil {
		f.Abort()
		return err
	}
	return f.CloseContext(ctx)
}
