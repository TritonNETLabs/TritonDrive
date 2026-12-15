package vfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// UploadArea names the hidden folder at the top of every volume where files
// are written until they are complete, then put in place with Place: S3's
// uploads (ADR-0032). No path reaches it, over any protocol. The volume
// leaves it out of listings and lookups and refuses the name for anything
// new, so no adapter has to filter it; Uploads is the only way in.
const UploadArea = ".tritondrive-uploads"

// areas are the hidden folders at the top of every volume: uploads, the
// disks (ADR-0056, disks.go), the trash (ADR-0060, trash.go), the
// thumbnails (ADR-0062, thumbs.go) and S3's kept versions (ADR-0073,
// versions.go). Each is reached only through the method that returns its
// view.
var areas = []string{UploadArea, DiskArea, TrashArea, ThumbArea, VersionArea}

// areaOf returns the hidden area the path p is, or is in; "" if none.
func areaOf(p string) string {
	for _, a := range areas {
		if p == "/"+a || strings.HasPrefix(p, "/"+a+"/") {
			return a
		}
	}
	return ""
}

// InArea reports whether p, a path in a volume, is one of its hidden
// areas or in one: the trash, uploads, disks, thumbnails or versions.
func InArea(p string) bool { return areaOf(path.Clean("/"+p)) != "" }

// hides reports whether name in the directory parent is a hidden area,
// which this view does not show.
func (v *Volume) hides(parent int64, name string) bool {
	return v.area == "" && parent == v.rec.Root && slices.Contains(areas, name)
}

// inArea reports whether the path p is a hidden area or in one, which this
// view does not show.
func (v *Volume) inArea(p string) bool {
	return v.area == "" && areaOf(p) != ""
}

// withoutArea leaves the hidden areas out of the entries of parent.
func (v *Volume) withoutArea(parent int64, kids []meta.Inode) []meta.Inode {
	if v.area != "" || parent != v.rec.Root {
		return kids
	}
	return slices.DeleteFunc(kids, func(k meta.Inode) bool { return slices.Contains(areas, k.Name) })
}

// Uploads returns the volume's upload area as a volume of its own, whose
// root is the area, made on first use. The area is the server's: act in it
// as the System actor, with the user as the owner of what is made. Files
// leave it with Place. A snapshot's view has none.
func (v *Volume) Uploads(ctx context.Context) (*Volume, error) { return v.areaView(ctx, UploadArea) }

// areaView returns the hidden area name as a volume of its own, whose root
// is the area, made on first use.
func (v *Volume) areaView(ctx context.Context, name string) (*Volume, error) {
	return v.openArea(ctx, name, true)
}

// madeArea is areaView for looking: nil if the area was never made.
func (v *Volume) madeArea(ctx context.Context, name string) (*Volume, error) {
	return v.openArea(ctx, name, false)
}

func (v *Volume) openArea(ctx context.Context, name string, create bool) (*Volume, error) {
	if err := v.writable(); err != nil {
		return nil, err
	}
	switch v.area {
	case name:
		return v, nil
	case "":
	default:
		return nil, fmt.Errorf("vfs: %s is not in %s: %w", name, v.area, fs.ErrInvalid)
	}
	n, err := v.fs.meta.Lookup(ctx, v.rec.Root, name)
	if errors.Is(err, fs.ErrNotExist) && !create {
		return nil, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		n, err = v.fs.meta.CreateNew(ctx, v.rec.ID, v.rec.Root, name, meta.New{Kind: meta.Dir, Mode: 0o700})
		if errors.Is(err, fs.ErrExist) { // made concurrently
			n, err = v.fs.meta.Lookup(ctx, v.rec.Root, name)
		}
	}
	if err != nil {
		return nil, mapErr(err)
	}
	if n.Kind != meta.Dir {
		return nil, fmt.Errorf("vfs: %s of volume %s is not a folder", name, v.Name())
	}
	u := *v
	u.rec.Root, u.area = n.ID, name
	return &u, nil
}

// Place moves the file at upload -- a path in the upload area, as Uploads
// shows it -- to p, replacing a file there, in one step: readers see the
// old file or the new one. The file is placed as if ctx's actor made it at
// p: owned by them, with the group and the ACL a new file in p's folder
// takes. It needs the rights making a file in that folder needs, and, to
// replace one, the rights deleting it needs, with other protocols' locks on
// it binding (ADR-0028). With exclusive, a file already at p fails it with
// fs.ErrExist.
func (v *Volume) Place(ctx context.Context, upload, p string, exclusive bool) error {
	return v.placeFrom(ctx, UploadArea, upload, p, exclusive)
}

// placeFrom is Place from the hidden area named from.
func (v *Volume) placeFrom(ctx context.Context, from, upload, p string, exclusive bool) error {
	uc, err := clean(upload)
	if err != nil {
		return pathErr("place", upload, err)
	}
	nc, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err == nil && (nc == "/" || uc == "/") {
		err = fs.ErrInvalid
	}
	if err != nil {
		return pathErr("place", p, err)
	}
	area, err := v.areaView(ctx, from)
	if err != nil {
		return pathErr("place", nc, err)
	}
	src, err := area.lookup(ctx, uc)
	if err == nil && src.Kind != meta.File {
		err = ErrIsDir
	}
	if err != nil {
		return pathErr("place", uc, err)
	}
	dir, name, err := v.parent(ctx, nc)
	if err != nil {
		return pathErr("place", nc, err)
	}
	made, err := v.newInode(ctx, dir, meta.File, src.Mode)
	if err != nil {
		return pathErr("place", nc, err)
	}
	ch := meta.Change{Volume: v.rec.ID, Rename: &meta.RenameUpdate{Inode: src.ID, OldParent: src.Parent, OldName: src.Name, NewParent: dir.ID, NewName: name}}
	dst, err := v.fs.meta.Lookup(ctx, dir.ID, name)
	switch {
	case err == nil && exclusive:
		return pathErr("place", nc, fs.ErrExist)
	case err == nil && dst.Kind == meta.Dir:
		return pathErr("place", nc, ErrIsDir)
	case err == nil:
		ch.Unlink, ch.RequireEmpty = []meta.Name{nameOf(dst)}, true
		if err := v.mayDelete(ctx, dir, dst); err != nil {
			return pathErr("place", nc, err)
		}
		if err := v.mayReplace(ctx, dst); err != nil {
			return pathErr("place", nc, err)
		}
		if err := v.mayRemove(ctx, dst, nc); err != nil {
			return pathErr("place", nc, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return pathErr("place", nc, err)
	}
	ids := []int64{src.ID, src.Parent, dir.ID}
	if ch.Unlink != nil {
		ids = append(ids, dst.ID)
	}
	done, err := v.fs.guard(ctx, ids...)
	if err != nil {
		return pathErr("place", nc, err)
	}
	defer done()
	// A kept version put back keeps its owner and ACL (ADR-0073); an
	// upload is as if ctx's actor made it there.
	if from != VersionArea {
		if err := v.fs.meta.SetOwner(ctx, src.ID, made.Owner, made.Group); err != nil {
			return pathErr("place", nc, err)
		}
		if _, err := v.fs.meta.SetACL(ctx, src.ID, made.ACL); err != nil {
			return pathErr("place", nc, err)
		}
	}
	if err := v.fs.meta.Apply(ctx, ch); err != nil {
		return pathErr("place", nc, err)
	}
	if _, ok := src.Xattrs[noteXattr]; ok { // what the upload was for
		v.fs.meta.RemoveXattr(ctx, src.ID, noteXattr)
	}
	v.fs.tell(ctx, Change{Dir: dir.ID, Name: name, Inode: src.ID, OldDir: src.Parent, OldName: src.Name})
	return nil
}
