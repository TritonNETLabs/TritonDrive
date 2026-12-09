package vfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// A Folder is a directory as one read found it, for one reader: its entries,
// each with its extended attributes and the rights the reader has on it. It
// answers the lookups and attribute reads that follow a listing as Stat,
// GetXattr and ListXattrs would have answered them then, without reading
// the volume again: Samba makes three or more of them for each file it
// lists (ADR-0039).
//
// A Folder does not change. Whoever keeps one must keep it for the reader
// who read it -- the same actor, through the same share -- and drop it at
// the first change that spoils it (Spoiled), as the volume tells of them
// (FS.Watch).
type Folder struct {
	id    int64
	path  string
	above []int64 // the directories above it, up to the volume's root
	list  []Entry
	names map[string]int
	ids   map[int64]int
	kids  []folderEntry
}

// folderEntry is what a Folder keeps of an entry beyond its Entry.
type folderEntry struct {
	xattrs  map[string][]byte
	granted acl.Mask // the reader's rights on it
	err     error    // why its rights are not known, if they are not
}

// ReadFolder reads the directory at p as List does, with what a Folder
// needs, in the same reads. It fails as List does. A snapshot's view has
// no folders: its entries never change, but its reads are not this
// volume's.
func (v *Volume) ReadFolder(ctx context.Context, p string) (*Folder, error) {
	if v.at != nil {
		return nil, pathErr("readdir", p, errors.ErrUnsupported)
	}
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
	var above []int64
	if n.ID != v.rec.Root {
		_, up, err := v.fs.meta.NamesUp(ctx, n.ID)
		if err != nil {
			return nil, pathErr("readdir", c, mapErr(err))
		}
		if len(up) == 0 {
			return nil, pathErr("readdir", c, fmt.Errorf("a directory with no name: %w", fs.ErrNotExist))
		}
		for _, nm := range up[0] {
			above = append(above, nm.Parent)
		}
	}
	kids, err := v.children(ctx, n.ID)
	if err != nil {
		return nil, pathErr("readdir", c, err)
	}
	f := &Folder{id: n.ID, path: c, above: above, list: make([]Entry, len(kids)), names: make(map[string]int, len(kids)),
		ids: make(map[int64]int, len(kids)), kids: make([]folderEntry, len(kids))}
	for i, k := range kids {
		f.list[i] = v.entry(ctx, k, k.Name)
		f.names[k.Name] = i
		f.ids[k.ID] = i
		g, err := v.granted(ctx, k)
		f.kids[i] = folderEntry{xattrs: k.Xattrs, granted: g, err: err}
	}
	return f, nil
}

// ID returns the directory's id.
func (f *Folder) ID() int64 { return f.id }

// Path returns the directory's path, as it was read.
func (f *Folder) Path() string { return f.path }

// Entries returns the directory's entries sorted by name, as List does.
func (f *Folder) Entries() []Entry { return slices.Clone(f.list) }

// Len returns how many entries the directory has.
func (f *Folder) Len() int { return len(f.list) }

// Holds reports whether entry id is in the directory.
func (f *Folder) Holds(id int64) bool {
	_, ok := f.ids[id]
	return ok
}

// Spoiled reports whether a change may make the folder's answers wrong: an
// entry made, removed or renamed in the directory, any change to one of its
// entries or to the directory itself, and any change to a directory above
// it -- renamed or removed, the directory goes with it.
func (f *Folder) Spoiled(c Change) bool {
	switch {
	case c.Dir == f.id, c.OldDir != 0 && c.OldDir == f.id:
		return true
	case c.Inode == 0:
		return false
	case c.Inode == f.id:
		return true
	}
	_, ok := f.ids[c.Inode]
	return ok || slices.Contains(f.above, c.Inode)
}

// Lookup returns the entry called name, as Stat of its path would have;
// false if there is none.
func (f *Folder) Lookup(name string) (Entry, bool) {
	i, ok := f.names[name]
	if !ok {
		return Entry{}, false
	}
	return f.list[i], true
}

// GetXattr returns entry id's extended attribute name, as GetXattr would
// have; false if id is not an entry of the directory.
func (f *Folder) GetXattr(id int64, name string) ([]byte, bool, error) {
	i, ok := f.ids[id]
	if !ok {
		return nil, false, nil
	}
	p := path.Join(f.path, f.list[i].Name)
	if err := checkXattrName(name); err != nil {
		return nil, true, pathErr("getxattr", p, err)
	}
	if err := f.allow(i, xattrRight(name, false)); err != nil {
		return nil, true, pathErr("getxattr", p, err)
	}
	val, ok := f.kids[i].xattrs[name]
	if !ok {
		return nil, true, pathErr("getxattr", p, ErrNoAttr)
	}
	return val, true, nil
}

// ListXattrs returns the names of entry id's extended attributes, sorted,
// as ListXattrs would have; false if id is not an entry of the directory.
func (f *Folder) ListXattrs(id int64) ([]string, bool, error) {
	i, ok := f.ids[id]
	if !ok {
		return nil, false, nil
	}
	if err := f.allow(i, xattrRight("", false)); err != nil {
		return nil, true, pathErr("listxattr", path.Join(f.path, f.list[i].Name), err)
	}
	names := make([]string, 0, len(f.kids[i].xattrs))
	for name := range f.kids[i].xattrs {
		if !strings.HasPrefix(name, reservedXattrs) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, true, nil
}

// allow checks the reader had every right in want on entry i, as
// Volume.allow does.
func (f *Folder) allow(i int, want acl.Mask) error {
	if err := f.kids[i].err; err != nil {
		return err
	}
	if f.kids[i].granted&want != want {
		return fs.ErrPermission
	}
	return nil
}
