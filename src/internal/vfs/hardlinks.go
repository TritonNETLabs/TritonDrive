package vfs

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/TritonNET/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/meta"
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
		_, err = v.fs.meta.Link(ctx, v.rec.ID, src.ID, dir.ID, name)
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

// PathIn returns a path of the entry with the given id inside the folder
// root -- root itself, or below it -- the first in order if it has several
// there. It fails with fs.ErrNotExist if the entry has none there: a share
// reaches a file through any of its names inside the share's folder.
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
		if p == r || r == "/" || strings.HasPrefix(p, r+"/") {
			return p, nil
		}
	}
	return "", pathErr("lookup", fmt.Sprintf("#%d", id), fmt.Errorf("not inside %s: %w", r, fs.ErrNotExist))
}
