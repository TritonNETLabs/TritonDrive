package vfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// ---- Retention (ADR-0074) ---------------------------------------------------------

// The retention modes, as S3's Object Lock names them. In governance mode
// an administrator may shorten or lift a retention; in compliance mode
// nobody may.
const (
	Governance = "GOVERNANCE"
	Compliance = "COMPLIANCE"
)

// retentionXattr holds a file's retention. It is the server's own, so no
// protocol sees or sets it, and copies across volumes leave it behind.
const retentionXattr = reservedXattrs + "retention"

// Retention is what keeps a file unchanged (ADR-0074): until Until, in
// Mode, and while Hold, a legal hold, is on. Its data, size and
// modification time can't change then, and it can't be renamed, moved or
// deleted, whichever protocol asks; its permissions and other attributes
// can. A folder holding such files can't be deleted, but can be renamed.
// A copy of the file, or one restored from a snapshot, isn't kept so.
type Retention struct {
	Mode  string    `json:"mode,omitempty"`
	Until time.Time `json:"until,omitzero"`
	Hold  bool      `json:"hold,omitempty"`
}

// Active reports whether r keeps its file unchanged at now.
func (r Retention) Active(now time.Time) bool {
	return r.Hold || r.Mode != "" && r.Until.After(now)
}

// ErrRetained fails a change a file's retention or legal hold forbids.
var ErrRetained = fmt.Errorf("vfs: the file is kept unchanged by a retention or a legal hold: %w", fs.ErrPermission)

// retentionOf returns n's retention. One that can't be read keeps the file,
// to be safe.
func retentionOf(n meta.Inode) Retention {
	raw, ok := n.Xattrs[retentionXattr]
	if !ok {
		return Retention{}
	}
	var r Retention
	if json.Unmarshal(raw, &r) != nil {
		return Retention{Hold: true}
	}
	return r
}

type retentionKey int

const (
	versionKeptKey retentionKey = iota
	bypassKey
)

// WithVersionKept lets ctx's changes replace or delete a retained file
// whose data the caller has just kept, retention and all, as a version
// (KeepVersion): what S3 does in a bucket that keeps versions.
func WithVersionKept(ctx context.Context) context.Context {
	return context.WithValue(ctx, versionKeptKey, true)
}

// WithGovernanceBypass lets ctx shorten or lift a retention in governance
// mode: an administrator's (ADR-0074).
func WithGovernanceBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassKey, true)
}

// keepsFiles reports whether the view's files may be retained: the volume
// and its versions area. The upload area's are no one's yet; the other
// areas never hold one.
func (v *Volume) keepsFiles() bool { return v.area == "" || v.area == VersionArea }

// retains reports whether the view keeps n unchanged now.
func (v *Volume) retains(n meta.Inode) bool {
	if n.Kind != meta.File || !v.keepsFiles() {
		return false
	}
	if _, ok := n.Xattrs[retentionXattr]; !ok {
		return false
	}
	return retentionOf(n).Active(v.fs.opts.Now())
}

// mayChange fails with ErrRetained if n is kept unchanged.
func (v *Volume) mayChange(n meta.Inode) error {
	if v.retains(n) {
		return ErrRetained
	}
	return nil
}

// mayReplace is mayChange for deleting n or putting another file in its
// place, which an S3 change that kept n as a version may do.
func (v *Volume) mayReplace(ctx context.Context, n meta.Inode) error {
	if ctx.Value(versionKeptKey) != nil {
		return nil
	}
	return v.mayChange(n)
}

// retainedBelow fails with ErrRetained if a file below the directory n is
// kept unchanged.
func (v *Volume) retainedBelow(ctx context.Context, n meta.Inode) error {
	if !v.keepsFiles() {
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

// mayRetire checks n may leave its place, deleted, trashed or replaced:
// not if it, or a file below it, is kept unchanged.
func (v *Volume) mayRetire(ctx context.Context, n meta.Inode) error {
	if n.Kind == meta.Dir {
		return v.retainedBelow(ctx, n)
	}
	return v.mayReplace(ctx, n)
}

// SetRetention keeps the file at p unchanged until until, in mode
// (Governance or Compliance); mode "" ends the retention. A retention in
// compliance mode can only be lengthened; one in governance mode can be
// shortened, ended or put in the other mode only by a context from
// WithGovernanceBypass. ctx's actor needs the right to write the file's
// data.
func (v *Volume) SetRetention(ctx context.Context, p, mode string, until time.Time) error {
	if mode != "" && mode != Governance && mode != Compliance {
		return pathErr("set retention", p, fs.ErrInvalid)
	}
	return v.retain(ctx, "set retention", p, func(r *Retention) error {
		now := v.fs.opts.Now()
		if r.Mode != "" && r.Until.After(now) && (mode != r.Mode || until.Before(r.Until)) {
			if r.Mode == Compliance || ctx.Value(bypassKey) == nil {
				return ErrRetained
			}
		}
		r.Mode, r.Until = mode, until.UTC()
		if mode == "" {
			r.Until = time.Time{}
		}
		return nil
	})
}

// SetLegalHold puts a legal hold on the file at p, or takes it off. ctx's
// actor needs the right to write the file's data.
func (v *Volume) SetLegalHold(ctx context.Context, p string, on bool) error {
	return v.retain(ctx, "set legal hold", p, func(r *Retention) error {
		r.Hold = on
		return nil
	})
}

// retain changes the retention of the file at p with change.
func (v *Volume) retain(ctx context.Context, op, p string, change func(*Retention) error) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr(op, p, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil && n.Kind != meta.File {
		err = fs.ErrInvalid // folders and links hold no data to keep
	}
	if err == nil {
		err = v.allow(ctx, n, acl.WriteData)
	}
	if err != nil {
		return pathErr(op, c, err)
	}
	_, err = v.retainInode(ctx, n.ID, change)
	return pathErr(op, c, err)
}

// retainInode changes the retention of the file n with change, under the
// file's lock. It reports whether it changed it.
func (v *Volume) retainInode(ctx context.Context, id int64, change func(*Retention) error) (bool, error) {
	done, err := v.fs.guard(ctx, id)
	if err != nil {
		return false, err
	}
	defer done()
	unlock := v.fs.locks.Lock(id)
	defer unlock()
	n, err := v.fs.meta.Get(ctx, id)
	if err != nil {
		return false, mapErr(err)
	}
	was := retentionOf(n)
	r := was
	if err := change(&r); err != nil || r == was {
		return false, err
	}
	// Writes logged before go in first: the retention keeps the file as
	// they left it. A handle open since can write no more (logSmall,
	// commit).
	if node := v.fs.nodes.get(n.ID); node != nil {
		if err := v.fs.mergeLocked(ctx, node); err != nil {
			return false, err
		}
		node.mu.Lock()
		node.retention = r
		node.mu.Unlock()
	}
	if r == (Retention{}) {
		err = v.fs.meta.RemoveXattr(ctx, n.ID, retentionXattr)
		if errors.Is(err, ErrNoAttr) {
			err = nil
		}
	} else {
		raw, _ := json.Marshal(r)
		err = v.fs.meta.SetXattr(ctx, n.ID, retentionXattr, raw, meta.XattrAny)
	}
	if err != nil {
		return false, mapErr(err)
	}
	v.fs.tell(ctx, Change{Inode: n.ID})
	return true, nil
}

// EndGovernance ends the retentions in governance mode of the files at
// and below p, and of their versions kept below it: an administrator
// lifting them (ADR-0074). Legal holds and compliance stay. It returns
// how many it ended. The caller checks ctx's actor may.
func (v *Volume) EndGovernance(ctx context.Context, p string) (int, error) {
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	ended := 0
	end := func(view *Volume, n meta.Inode) error {
		now := v.fs.opts.Now()
		if r := retentionOf(n); r.Mode != Governance || !r.Until.After(now) {
			return nil
		}
		changed, err := view.retainInode(sys, n.ID, func(r *Retention) error {
			if r.Mode == Governance && r.Until.After(now) {
				r.Mode, r.Until = "", time.Time{}
			}
			return nil
		})
		if changed {
			ended++
		}
		return err
	}
	err := v.eachFile(sys, p, end)
	return ended, err
}

// UndoKeep deletes the version KeepVersion just kept of the file at p --
// version is its path in the versions area -- whatever its retention, if
// the file still holds the same data: the write it was kept for failed, so
// nothing is lost. Otherwise it is RemoveVersion's to delete, if it may.
func (v *Volume) UndoKeep(ctx context.Context, version, p string) error {
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	area, err := v.Versions(sys)
	if err != nil {
		return pathErr("undo keep", version, err)
	}
	vc, err := clean(version)
	if err == nil && vc == "/" {
		err = fs.ErrInvalid
	}
	if err != nil {
		return pathErr("undo keep", version, err)
	}
	kept, err := area.lookup(sys, vc)
	if err != nil {
		return pathErr("undo keep", vc, err)
	}
	if c, err := clean(p); err == nil {
		if live, err := v.lookup(sys, c); err == nil && live.Kind == meta.File && bytes.Equal(live.Content, kept.Content) {
			sys = WithVersionKept(sys)
		}
	}
	if err := area.Remove(sys, vc); err != nil {
		return err
	}
	v.pruneVersions(ctx, vc)
	return nil
}

// RetainedUntil returns until when the files at and below p, and their
// versions kept below it (ADR-0073), are kept in compliance mode: the zero
// time if none is. Each file is looked at: for the rare change that must
// not lose one, deleting a share or a volume.
func (v *Volume) RetainedUntil(ctx context.Context, p string) (time.Time, error) {
	var last time.Time
	now := v.fs.opts.Now()
	err := v.eachFile(ctx, p, func(_ *Volume, n meta.Inode) error {
		if r := retentionOf(n); r.Mode == Compliance && r.Until.After(now) && r.Until.After(last) {
			last = r.Until
		}
		return nil
	})
	return last, err
}

// eachFile calls fn with each file at or below p, and each version kept of
// one below it, and the view it is in, as the System actor. It reads a
// locked private volume's too: their names and attributes aren't sealed
// (ADR-0045), so it may be deleted.
func (v *Volume) eachFile(ctx context.Context, p string, fn func(view *Volume, n meta.Inode) error) error {
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	c, err := clean(p)
	if err != nil {
		return pathErr("walk", p, err)
	}
	walk := func(view *Volume, at string) error {
		n, err := view.peek(sys, at)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if n.Kind == meta.File {
			return fn(view, n)
		}
		queue := []int64{n.ID}
		for n.Kind == meta.Dir && len(queue) > 0 {
			kids, err := view.fs.meta.Children(sys, queue[0])
			if err != nil {
				return mapErr(err)
			}
			kids = view.withoutArea(queue[0], kids)
			queue = queue[1:]
			for _, k := range kids {
				switch k.Kind {
				case meta.Dir:
					queue = append(queue, k.ID)
				case meta.File:
					if err := fn(view, k); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := walk(v, c); err != nil {
		return pathErr("walk", c, err)
	}
	area, err := v.madeArea(sys, VersionArea)
	if err != nil || area == nil {
		return err
	}
	if err := walk(area, VersionsUnder(c)); err != nil {
		return pathErr("walk", c, err)
	}
	return nil
}

// peek is lookup for reading the namespace alone, which a locked private
// volume's allows.
func (v *Volume) peek(ctx context.Context, p string) (meta.Inode, error) {
	n, err := v.fs.meta.Get(ctx, v.rec.Root)
	if err != nil || p == "/" {
		return n, mapErr(err)
	}
	for _, name := range strings.Split(p[1:], "/") {
		switch {
		case n.Kind != meta.Dir:
			return meta.Inode{}, ErrNotDir
		case v.hides(n.ID, name):
			return meta.Inode{}, fs.ErrNotExist
		}
		if n, err = v.fs.meta.Lookup(ctx, n.ID, name); err != nil {
			return meta.Inode{}, mapErr(err)
		}
	}
	return n, nil
}

// retentionDropped is what copies leave behind (RestoreUpdate.Drop).
var retentionDropped = []string{retentionXattr}
