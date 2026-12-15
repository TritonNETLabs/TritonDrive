package vfs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// The trash (ADR-0060): what the web app deletes waits in a hidden area of
// its volume until it is restored, deleted for good, or swept 30 days on.
// It stays the volume's, so it counts towards its quota and moves with the
// pool.

// TrashArea names the hidden folder at the top of every volume that holds
// what was deleted into the trash. Like the upload area, no path reaches
// it: Trash, TrashItems, Untrash and DeleteTrashed are the only ways in.
const TrashArea = ".tritondrive-trash"

// noteXattr is what the server notes on an entry of a hidden area: where
// a trashed entry was, or what an upload is for. user.tritondrive.* is
// reserved, so no client reads or sets it.
const noteXattr = reservedXattrs + "note"

// TrashItem is an entry in the trash.
type TrashItem struct {
	// ID is its name in the trash.
	ID string
	// Path is where it was.
	Path string
	Dir  bool
	// Size is a file's length; a folder's is that of the files below it.
	Size    int64
	Deleted time.Time
	// By is who deleted it, as the caller named them.
	By string
}

type trashNote struct {
	Path    string    `json:"path"`
	By      string    `json:"by"`
	Deleted time.Time `json:"deleted"`
}

// trashIDs are the names Trash gives: when, then chance.
var trashIDs = regexp.MustCompile(`^t[0-9]{19}-[0-9a-f]{16}$`)

// ErrNotTrashed is an id that names nothing in the trash.
var ErrNotTrashed = fmt.Errorf("not in the trash: %w", fs.ErrNotExist)

// newHiddenID names something new in a hidden area: kind, the time, then
// chance, so names sort by when they were made.
func newHiddenID(kind string, now time.Time) string {
	var b [8]byte
	rand.Read(b[:])
	return fmt.Sprintf("%s%019d-%s", kind, now.UnixNano(), hex.EncodeToString(b[:]))
}

// trash returns the volume's trash as a view of its own, made on first
// use. A snapshot's view has none.
func (v *Volume) trash(ctx context.Context) (*Volume, error) { return v.areaView(ctx, TrashArea) }

// Trash moves the entry at p, with everything below it, to the trash, and
// notes that by deleted it. It takes the rights deleting it takes, and
// other protocols' locks bind it (ADR-0028), as for RemoveAll.
func (v *Volume) Trash(ctx context.Context, p, by string) (TrashItem, error) {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err == nil && c == "/" {
		err = fs.ErrInvalid
	}
	if err != nil {
		return TrashItem{}, pathErr("trash", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil {
		err = v.mayDeleteName(ctx, n)
	}
	if err == nil {
		err = v.mayChange(n)
	}
	if err == nil && n.Kind == meta.Dir {
		err = v.mayDeleteTree(ctx, n)
	}
	if err == nil {
		err = v.mayRemove(ctx, n, c)
	}
	if err != nil {
		return TrashItem{}, pathErr("trash", c, err)
	}
	area, err := v.trash(ctx)
	if err != nil {
		return TrashItem{}, pathErr("trash", c, err)
	}
	now := v.fs.opts.Now().UTC()
	id := newHiddenID("t", now)
	note, _ := json.Marshal(trashNote{Path: c, By: by, Deleted: now})
	ch := meta.Change{Volume: v.rec.ID, Rename: &meta.RenameUpdate{Inode: n.ID, OldParent: n.Parent, OldName: n.Name, NewParent: area.rec.Root, NewName: id}}
	err = v.fs.guarded(ctx, func() error {
		if err := v.fs.meta.SetXattr(ctx, n.ID, noteXattr, note, meta.XattrAny); err != nil {
			return err
		}
		if err := v.fs.meta.Apply(ctx, ch); err != nil {
			v.fs.meta.RemoveXattr(ctx, n.ID, noteXattr)
			return err
		}
		return nil
	}, n.ID, n.Parent, area.rec.Root)
	if err != nil {
		return TrashItem{}, pathErr("trash", c, err)
	}
	v.fs.tell(ctx, Change{Dir: area.rec.Root, Name: id, Inode: n.ID, OldDir: n.Parent, OldName: n.Name})
	item := TrashItem{ID: id, Path: c, Dir: n.Kind == meta.Dir, Size: n.Size, Deleted: now, By: by}
	if item.Dir {
		item.Size = area.treeSize(ctx, n)
	}
	return item, nil
}

// treeSize adds up the files below the folder n.
func (v *Volume) treeSize(ctx context.Context, n meta.Inode) int64 {
	var size int64
	queue := []meta.Inode{n}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		kids, err := v.children(ctx, d.ID)
		if err != nil {
			continue
		}
		for _, k := range kids {
			switch k.Kind {
			case meta.Dir:
				queue = append(queue, k)
			case meta.File:
				size += k.Size
			}
		}
	}
	return size
}

// TrashItems lists the trash, the latest deleted first.
func (v *Volume) TrashItems(ctx context.Context) ([]TrashItem, error) {
	area, err := v.madeArea(ctx, TrashArea)
	if err != nil || area == nil {
		return nil, pathErr("trash", "/", err)
	}
	kids, err := area.children(ctx, area.rec.Root)
	if err != nil {
		return nil, pathErr("trash", "/", err)
	}
	out := make([]TrashItem, 0, len(kids))
	for _, k := range kids {
		it := trashItem(k)
		if it.Dir {
			it.Size = area.treeSize(ctx, k)
		}
		out = append(out, it)
	}
	slices.SortFunc(out, func(a, b TrashItem) int { return b.Deleted.Compare(a.Deleted) })
	return out, nil
}

// trashItem reads an entry of the trash. One without a note -- put there
// some other way -- shows by its name, deleted when it last changed.
func trashItem(k meta.Inode) TrashItem {
	it := TrashItem{ID: k.Name, Path: "/" + k.Name, Dir: k.Kind == meta.Dir, Size: k.Size, Deleted: k.CTime}
	var note trashNote
	if json.Unmarshal(k.Xattrs[noteXattr], &note) == nil && note.Path != "" {
		it.Path, it.By, it.Deleted = note.Path, note.By, note.Deleted
	}
	return it
}

// trashed finds an entry of the trash by id.
func (v *Volume) trashed(ctx context.Context, id string) (*Volume, meta.Inode, error) {
	if !trashIDs.MatchString(id) {
		return nil, meta.Inode{}, ErrNotTrashed
	}
	area, err := v.madeArea(ctx, TrashArea)
	if err != nil {
		return nil, meta.Inode{}, err
	}
	if area == nil {
		return nil, meta.Inode{}, ErrNotTrashed
	}
	n, err := area.child(ctx, area.rec.Root, id)
	if errors.Is(err, fs.ErrNotExist) {
		err = ErrNotTrashed
	}
	return area, n, err
}

// TrashedItem describes an entry of the trash.
func (v *Volume) TrashedItem(ctx context.Context, id string) (TrashItem, error) {
	area, n, err := v.trashed(ctx, id)
	if err != nil {
		return TrashItem{}, pathErr("trash", id, err)
	}
	it := trashItem(n)
	if it.Dir {
		it.Size = area.treeSize(ctx, n)
	}
	return it, nil
}

// Untrash puts an entry of the trash back where it was, making the
// folders it was in if they are gone, and returns its path. If something
// has its name now, it goes beside it, as "report (2).pdf". It takes the
// rights adding it to that folder takes.
func (v *Volume) Untrash(ctx context.Context, id string) (string, error) {
	if err := v.writable(); err != nil {
		return "", pathErr("untrash", id, err)
	}
	area, n, err := v.trashed(ctx, id)
	if err != nil {
		return "", pathErr("untrash", id, err)
	}
	was := trashItem(n).Path
	if err := v.MkdirAll(ctx, path.Dir(was), 0o755); err != nil {
		return "", err
	}
	for i := 1; i <= 1000; i++ {
		to := was
		if i > 1 {
			to = numbered(was, i)
		}
		dir, name, err := v.parent(ctx, to)
		if err != nil {
			return "", pathErr("untrash", to, err)
		}
		if err := v.allow(ctx, dir, adding(n.Kind)); err != nil {
			return "", pathErr("untrash", to, err)
		}
		if _, err := v.fs.meta.Lookup(ctx, dir.ID, name); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", pathErr("untrash", to, err)
		}
		ch := meta.Change{Volume: v.rec.ID, Rename: &meta.RenameUpdate{Inode: n.ID, OldParent: n.Parent, OldName: n.Name, NewParent: dir.ID, NewName: name}}
		err = v.fs.guarded(ctx, func() error { return v.fs.meta.Apply(ctx, ch) }, n.ID, n.Parent, dir.ID)
		if errors.Is(err, fs.ErrExist) { // taken meanwhile
			continue
		}
		if err != nil {
			return "", pathErr("untrash", to, err)
		}
		v.fs.meta.RemoveXattr(ctx, n.ID, noteXattr)
		v.fs.tell(ctx, Change{Dir: dir.ID, Name: name, Inode: n.ID, OldDir: area.rec.Root, OldName: n.Name})
		return to, nil
	}
	return "", pathErr("untrash", was, fs.ErrExist)
}

// DeleteTrashed deletes an entry of the trash for good. It takes the
// rights deleting it where it was took: Delete on it, or DeleteChild on
// the folder it was in, if that is still there, and for a folder the
// rights to delete everything below. Other protocols' locks on what it
// holds bind it.
func (v *Volume) DeleteTrashed(ctx context.Context, id string) error {
	if err := v.writable(); err != nil {
		return pathErr("delete", id, err)
	}
	area, n, err := v.trashed(ctx, id)
	if err == nil && !ActorOf(ctx).System {
		err = v.mayDeleteTrashed(ctx, area, n)
	}
	if err != nil {
		return pathErr("delete", id, err)
	}
	return area.RemoveAll(WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol}), "/"+id)
}

// mayDeleteTrashed checks ctx's actor may delete n, in the trash, for
// good.
func (v *Volume) mayDeleteTrashed(ctx context.Context, area *Volume, n meta.Inode) error {
	if err := v.allow(ctx, n, acl.Delete); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			return err
		}
		dir, derr := v.lookup(ctx, path.Dir(trashItem(n).Path))
		if derr != nil || dir.Kind != meta.Dir {
			return err
		}
		if err := v.allow(ctx, dir, acl.DeleteChild); err != nil {
			return err
		}
	}
	if n.Kind == meta.Dir {
		return area.mayDeleteTree(ctx, n)
	}
	return nil
}

// EmptyTrash deletes for good what was deleted into the trash before
// before -- all of it if before is zero -- and says how many entries went.
func (v *Volume) EmptyTrash(ctx context.Context, before time.Time) (int, error) {
	items, err := v.TrashItems(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, it := range items {
		if before.IsZero() || it.Deleted.Before(before) {
			if err := v.DeleteTrashed(ctx, it.ID); err != nil {
				errs = append(errs, err)
				continue
			}
			n++
		}
	}
	return n, errors.Join(errs...)
}

// numbered names the i-th entry beside p: "/a/report (2).pdf", or
// "/a/photos (2)" for a name without an extension. A double extension such
// as .tar.gz stays whole.
func numbered(p string, i int) string {
	dir, name := path.Split(p)
	base, ext := name, ""
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		base, ext = name[:dot], name[dot:]
		if strings.HasSuffix(base, ".tar") && len(base) > len(".tar") {
			base, ext = base[:len(base)-len(".tar")], ".tar"+ext
		}
	}
	return dir + base + " (" + strconv.Itoa(i) + ")" + ext
}
