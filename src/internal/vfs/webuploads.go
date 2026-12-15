package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// The web app's uploads (ADR-0060): a file is written in the upload area,
// in one go or in pieces that may stop and go on, and put where it goes
// only once it is whole. Until then no one sees it.

// Upload is a file being uploaded.
type Upload struct {
	ID string
	// Path is where it goes once it is whole.
	Path string
	// Size is its whole length; Have, the bytes the node has of it.
	Size, Have int64
	// By is who started it, as the caller named them.
	By      string
	Started time.Time
	// Changed is when a piece last came.
	Changed time.Time
}

type uploadNote struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	By      string    `json:"by"`
	Started time.Time `json:"started"`
}

// uploadIDs are the names StartUpload gives; S3's are "mp-" folders.
var uploadIDs = regexp.MustCompile(`^w[0-9]{19}-[0-9a-f]{16}$`)

var (
	// ErrNoUpload is an id that names no upload.
	ErrNoUpload = fmt.Errorf("no such upload: %w", fs.ErrNotExist)
	// ErrUploadOffset is a piece that does not start where the upload is.
	ErrUploadOffset = errors.New("vfs: the piece does not start where the upload is")
	// ErrUploadSize is more than the upload's size.
	ErrUploadSize = errors.New("vfs: more than the upload's size")
	// ErrUploadIncomplete is finishing an upload the node does not have
	// all of.
	ErrUploadIncomplete = errors.New("vfs: the upload is not complete")
)

// Exists says what putting a file where one is does.
type Exists int

const (
	// ExistsFail fails with fs.ErrExist.
	ExistsFail Exists = iota
	// ExistsReplace replaces the file, which goes to the trash.
	ExistsReplace
	// ExistsKeepBoth puts the new file beside it, as "report (2).pdf".
	ExistsKeepBoth
)

// StartUpload starts uploading a file of size bytes to p, whose folder
// must be there, and returns it. It takes the rights making a file there
// takes; nothing is checked of a file already at p until it is finished.
func (v *Volume) StartUpload(ctx context.Context, p string, size int64, by string) (Upload, error) {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err == nil && (c == "/" || size < 0) {
		err = fs.ErrInvalid
	}
	if err != nil {
		return Upload{}, pathErr("upload", p, err)
	}
	dir, _, err := v.parent(ctx, c)
	if err == nil {
		err = v.allow(ctx, dir, acl.AddFile)
	}
	if err != nil {
		return Upload{}, pathErr("upload", c, err)
	}
	area, err := v.Uploads(ctx)
	if err != nil {
		return Upload{}, pathErr("upload", c, err)
	}
	now := v.fs.opts.Now().UTC()
	u := Upload{ID: newHiddenID("w", now), Path: c, Size: size, By: by, Started: now, Changed: now}
	sys := WithActor(ctx, Actor{System: true, User: ActorOf(ctx).User, Protocol: ActorOf(ctx).Protocol})
	f, err := area.OpenFile(sys, "/"+u.ID, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Upload{}, pathErr("upload", c, err)
	}
	if err := f.Close(); err != nil {
		area.Remove(sys, "/"+u.ID)
		return Upload{}, pathErr("upload", c, err)
	}
	n, err := area.lookup(ctx, "/"+u.ID)
	if err == nil {
		note, _ := json.Marshal(uploadNote{Path: c, Size: size, By: by, Started: now})
		err = v.fs.guarded(ctx, func() error { return v.fs.meta.SetXattr(ctx, n.ID, noteXattr, note, meta.XattrAny) }, n.ID)
	}
	if err != nil {
		area.Remove(sys, "/"+u.ID)
		return Upload{}, pathErr("upload", c, err)
	}
	return u, nil
}

// upload finds an upload by id.
func (v *Volume) upload(ctx context.Context, id string) (*Volume, Upload, error) {
	if !uploadIDs.MatchString(id) {
		return nil, Upload{}, ErrNoUpload
	}
	area, err := v.madeArea(ctx, UploadArea)
	if err != nil {
		return nil, Upload{}, err
	}
	if area == nil {
		return nil, Upload{}, ErrNoUpload
	}
	n, err := area.child(ctx, area.rec.Root, id)
	if errors.Is(err, fs.ErrNotExist) {
		err = ErrNoUpload
	}
	if err != nil {
		return nil, Upload{}, err
	}
	var note uploadNote
	if n.Kind != meta.File || json.Unmarshal(n.Xattrs[noteXattr], &note) != nil || note.Path == "" {
		return nil, Upload{}, ErrNoUpload
	}
	return area, Upload{ID: id, Path: note.Path, Size: note.Size, Have: n.Size, By: note.By, Started: note.Started, Changed: n.MTime}, nil
}

// Upload describes an upload.
func (v *Volume) Upload(ctx context.Context, id string) (Upload, error) {
	_, u, err := v.upload(ctx, id)
	if err != nil {
		return Upload{}, pathErr("upload", id, err)
	}
	return u, nil
}

// WriteUpload adds the piece r, which starts off bytes in, to an upload,
// and returns the upload as it is now. A piece must start where the
// upload is (ErrUploadOffset), and the upload may not grow past its size
// (ErrUploadSize). What came of a piece cut short is kept: ask Upload where
// to go on from.
func (v *Volume) WriteUpload(ctx context.Context, id string, off int64, r io.Reader) (Upload, error) {
	area, u, err := v.upload(ctx, id)
	if err != nil {
		return Upload{}, pathErr("upload", id, err)
	}
	if off != u.Have {
		return u, pathErr("upload", u.Path, ErrUploadOffset)
	}
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	f, err := area.OpenFile(sys, "/"+id, os.O_WRONLY, 0)
	if err != nil {
		return u, pathErr("upload", u.Path, err)
	}
	if f.Size() != off { // another piece came meanwhile
		f.Abort()
		return u, pathErr("upload", u.Path, ErrUploadOffset)
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		f.Abort()
		return u, pathErr("upload", u.Path, err)
	}
	n, err := io.Copy(f, io.LimitReader(r, u.Size-off))
	if err == nil && off+n == u.Size {
		var b [1]byte
		if m, _ := io.ReadFull(r, b[:]); m > 0 {
			err = ErrUploadSize
		}
	}
	// Not a save: FinishUpload saves the whole file once it is in place.
	if cerr := f.CloseUnsaved(sys); cerr != nil { // keeps what came, cut short or not
		err = errors.Join(err, cerr)
		n = 0
		if got, gerr := v.Upload(ctx, id); gerr == nil {
			n = got.Have - off
		}
	}
	u.Have, u.Changed = off+n, v.fs.opts.Now().UTC()
	return u, pathErr("upload", u.Path, err)
}

// FinishUpload puts a whole upload where it goes, as ctx's actor made it
// there, and returns its path: with ExistsKeepBoth, beside a file already
// there. by is who replaced a file the trash keeps. A folder where it
// goes fails it with ErrIsDir. Unless the volume has faster saves, it
// returns once the file, its data and its new name, is in the clouds
// (ADR-0067); if that takes too long, the file is in place but the error
// is ErrNotSaved.
func (v *Volume) FinishUpload(ctx context.Context, id string, exists Exists, by string) (string, error) {
	_, u, err := v.upload(ctx, id)
	if err != nil {
		return "", pathErr("upload", id, err)
	}
	if u.Have != u.Size {
		return "", pathErr("upload", u.Path, ErrUploadIncomplete)
	}
	to, err := v.put(ctx, "/"+id, u.Path, exists, by)
	if err != nil {
		return "", err
	}
	if err := v.SaveFile(ctx, to); err != nil {
		return "", pathErr("upload", to, err)
	}
	return to, nil
}

// put places the file at upload, in the upload area, at p, as exists says
// for a file already there.
func (v *Volume) put(ctx context.Context, upload, p string, exists Exists, by string) (string, error) {
	switch exists {
	case ExistsKeepBoth:
		for i := 1; i <= 1000; i++ {
			to := p
			if i > 1 {
				to = numbered(p, i)
			}
			err := v.Place(ctx, upload, to, true)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			if err != nil {
				return "", err
			}
			return to, nil
		}
		return "", pathErr("place", p, fs.ErrExist)
	case ExistsReplace:
		old, err := v.lookup(ctx, p)
		if errors.Is(err, fs.ErrNotExist) {
			return p, v.Place(ctx, upload, p, true)
		}
		if err == nil && old.Kind == meta.Dir {
			err = ErrIsDir
		}
		if err != nil {
			return "", pathErr("place", p, err)
		}
		undo, err := v.keepReplaced(ctx, old, p, by)
		if err != nil {
			return "", err
		}
		if err := v.Place(ctx, upload, p, false); err != nil {
			undo()
			return "", err
		}
		return p, nil
	}
	if n, err := v.lookup(ctx, p); err == nil && n.Kind == meta.Dir {
		return "", pathErr("place", p, ErrIsDir)
	}
	return p, v.Place(ctx, upload, p, true)
}

// keepReplaced gives the file n, at p and about to be replaced, a name in
// the trash, so it stays there once p is another file's; undo takes the
// name back. It needs the rights deleting n needs.
func (v *Volume) keepReplaced(ctx context.Context, n meta.Inode, p, by string) (undo func(), err error) {
	if err := v.mayDeleteName(ctx, n); err != nil {
		return nil, pathErr("place", p, err)
	}
	if err := v.mayChange(n); err != nil {
		return nil, pathErr("place", p, err)
	}
	if err := v.mayRemove(ctx, n, p); err != nil {
		return nil, pathErr("place", p, err)
	}
	area, err := v.trash(ctx)
	if err != nil {
		return nil, pathErr("place", p, err)
	}
	now := v.fs.opts.Now().UTC()
	id := newHiddenID("t", now)
	note, _ := json.Marshal(trashNote{Path: p, By: by, Deleted: now})
	err = v.fs.guarded(ctx, func() error {
		if err := v.fs.meta.SetXattr(ctx, n.ID, noteXattr, note, meta.XattrAny); err != nil {
			return err
		}
		if _, err := v.fs.meta.Link(ctx, v.rec.ID, n.ID, area.rec.Root, id); err != nil {
			v.fs.meta.RemoveXattr(ctx, n.ID, noteXattr)
			return err
		}
		return nil
	}, n.ID, area.rec.Root)
	if err != nil {
		return nil, pathErr("place", p, err)
	}
	v.fs.tell(ctx, Change{Dir: area.rec.Root, Name: id, Inode: n.ID})
	return func() {
		sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
		area.Remove(sys, "/"+id)
		v.fs.meta.RemoveXattr(ctx, n.ID, noteXattr)
	}, nil
}

// CancelUpload drops an upload and what came of it.
func (v *Volume) CancelUpload(ctx context.Context, id string) error {
	area, _, err := v.upload(ctx, id)
	if err != nil {
		return pathErr("upload", id, err)
	}
	return area.Remove(WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol}), "/"+id)
}

// SweepUploads drops the web app's uploads no piece came to since before,
// and says how many went. S3 sweeps its own (ADR-0032).
func (v *Volume) SweepUploads(ctx context.Context, before time.Time) (int, error) {
	area, err := v.madeArea(ctx, UploadArea)
	if err != nil || area == nil {
		return 0, err
	}
	kids, err := area.children(ctx, area.rec.Root)
	if err != nil {
		return 0, err
	}
	sys := WithActor(ctx, System)
	gone := 0
	var errs []error
	for _, k := range kids {
		if !uploadIDs.MatchString(k.Name) || !k.MTime.Before(before) {
			continue
		}
		if err := area.Remove(sys, "/"+k.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		gone++
	}
	return gone, errors.Join(errs...)
}
