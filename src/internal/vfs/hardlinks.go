package vfs

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Hard links (ADR-0025): a file can have several names. Its content,
// attributes and id are one file's, whichever name reached it; it goes with
// its last name. Directories have one name.

// Link gives the entry at oldPath another name, newPath. Neither is
// followed if it is a symbolic link: like link(2), a link to a symbolic
// link names the link. Directories cannot be linked (fs.ErrPermission).
func (v *Volume) Link(ctx context.Context, oldPath, newPath string) error {
	oc, err := clean(oldPath)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("link", oldPath, err)
	}
	nc, err := clean(newPath)
	if err != nil {
		return pathErr("link", newPath, err)
	}
	src, err := v.lookup(ctx, oc)
	if err != nil {
		return pathErr("link", oc, err)
	}
	if src.Kind == meta.Dir {
		return pathErr("link", oc, fs.ErrPermission)
	}
	if err := v.allow(ctx, src, acl.WriteAttributes); err != nil {
		return pathErr("link", oc, err)
	}
	dir, name, err := v.parent(ctx, nc)
	if err == nil {
		err = v.allow(ctx, dir, acl.AddFile)
	}
	if err == nil {
		err = v.fs.guarded(ctx, func() error {
			_, err := v.fs.meta.Link(ctx, v.rec.ID, src.ID, dir.ID, name)
			return err
		}, src.ID, dir.ID)
	}
	if err == nil {
		v.fs.tell(ctx, Change{Dir: dir.ID, Name: name, Inode: src.ID})
	}
	return pathErr("link", nc, err)
}

// names lists an inode's names, live or as the snapshot saw them.
func (v *Volume) names(ctx context.Context, id int64) ([]meta.Name, error) {
	if v.at != nil {
		return v.fs.meta.NamesAt(ctx, *v.at, id)
	}
	return v.fs.meta.Names(ctx, id)
}

// PathsOf returns every path of the entry with the given id, sorted: one
// for each of a file's names, "/" for the root. It fails with
// fs.ErrNotExist if there is no such entry in this volume.
func (v *Volume) PathsOf(ctx context.Context, id int64) ([]string, error) {
	if ps, ok, err := v.pathsUp(ctx, id, false); ok {
		if err != nil {
			return nil, pathErr("lookup", fmt.Sprintf("#%d", id), err)
		}
		slices.Sort(ps)
		return ps, nil
	}
	n, err := v.get(ctx, id)
	if err == nil && n.Volume != v.rec.ID {
		err = fs.ErrNotExist
	}
	if err != nil {
		return nil, pathErr("lookup", fmt.Sprintf("#%d", id), err)
	}
	if id == v.rec.Root {
		return []string{"/"}, nil
	}
	names, err := v.names(ctx, id)
	if err != nil {
		return nil, pathErr("lookup", fmt.Sprintf("#%d", id), err)
	}
	out := make([]string, 0, len(names))
	for _, nm := range names {
		dir, err := v.PathOf(ctx, nm.Parent)
		if err != nil {
			return nil, err
		}
		out = append(out, path.Join(dir, nm.Name))
	}
	slices.Sort(out)
	return out, nil
}

// pathsUp finds a live entry's paths in one read of the store, from the
// names on the way up from each of its names (meta.Store.NamesUp), where
// walking up reads each folder in turn: one path for each name, in the
// order of the names, or only the first name's. Every SMB and NFS request
// finds its file's path again. ok is false when the names do not settle
// it -- a snapshot's view, the view's root, an entry without names, or a
// name the view's root is not above -- and walking up says why.
func (v *Volume) pathsUp(ctx context.Context, id int64, first bool) (paths []string, ok bool, err error) {
	if v.at != nil || id == v.rec.Root {
		return nil, false, nil
	}
	volume, up, err := v.fs.meta.NamesUp(ctx, id)
	if err != nil {
		return nil, true, err
	}
	if len(up) == 0 {
		return nil, false, nil
	}
	if volume != v.rec.ID {
		return nil, true, fs.ErrNotExist
	}
	if first {
		up = up[:1]
	}
	for _, names := range up {
		p, found := v.joinUp(names)
		if !found {
			return nil, false, nil
		}
		paths = append(paths, p)
	}
	return paths, true, nil
}

// joinUp makes a path of names going up, from the one in the view's root;
// false if none is.
func (v *Volume) joinUp(names []meta.Name) (string, bool) {
	for i, nm := range names {
		if nm.Parent == v.rec.Root {
			parts := make([]string, 0, i+1)
			for j := i; j >= 0; j-- {
				parts = append(parts, names[j].Name)
			}
			return "/" + strings.Join(parts, "/"), true
		}
	}
	return "", false
}

// PathIn returns a path of the entry with the given id inside the folder
// root -- root itself, or below it -- the first in order if it has several
// there. It fails with fs.ErrNotExist if the entry has none there: a share
// reaches a file through any of its names inside the share's folder, and
// never through a hidden area (UploadArea, DiskArea).
func (v *Volume) PathIn(ctx context.Context, id int64, root string) (string, error) {
	r, err := clean(root)
	if err != nil {
		return "", pathErr("lookup", root, err)
	}
	ps, err := v.PathsOf(ctx, id)
	if err != nil {
		return "", err
	}
	for _, p := range ps {
		if v.inArea(p) {
			continue
		}
		if p == r || r == "/" || strings.HasPrefix(p, r+"/") {
			return p, nil
		}
	}
	return "", pathErr("lookup", fmt.Sprintf("#%d", id), fmt.Errorf("not inside %s: %w", r, fs.ErrNotExist))
}
