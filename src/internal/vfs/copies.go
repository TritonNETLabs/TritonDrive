package vfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Copies in a volume share its blocks (ADR-0062): a copy is new inodes
// over the same stored blocks, as a snapshot restore's are, so nothing is
// read, encrypted again or uploaded.

// Copy copies the file, folder or link at from, everything below it
// included, into the folder into, and returns where the copy went. The
// copy keeps from's name, or gets a number -- "report (2).pdf" -- if the
// name is taken: a copy never replaces anything. A folder cannot be copied
// into itself.
//
// In the live volume, copying needs the right to read every entry copied
// and to add to into. The copies belong to ctx's actor, with into's group
// and the ACL it passes down, as entries they made there would, and keep
// their modes, times, links and extended attributes, but not a retention
// or legal hold (ADR-0074): a copy is a new file. v may be a snapshot's
// view: the System actor's restore into a folder of its choice, whose
// copies keep the snapshot's owners and ACLs. Either way the copies count
// towards the quota.
func (v *Volume) Copy(ctx context.Context, from, into string) (string, error) {
	fc, err := clean(from)
	if err != nil {
		return "", pathErr("copy", from, err)
	}
	ic, err := clean(into)
	if err != nil {
		return "", pathErr("copy", into, err)
	}
	if fc == "/" {
		return "", pathErr("copy", fc, fs.ErrInvalid)
	}
	live := v
	if v.at != nil {
		if !ActorOf(ctx).System {
			return "", pathErr("copy", fc, fs.ErrPermission) // administrators restore
		}
		live = &Volume{fs: v.fs, rec: v.rec, area: v.area, wait: v.wait}
	} else if err := v.fs.settle(ctx, v.rec.ID); err != nil {
		// What the write log holds goes into blocks first, as for a
		// snapshot (ADR-0054).
		return "", pathErr("copy", fc, err)
	}
	src, err := v.lookup(ctx, fc)
	if err != nil {
		return "", pathErr("copy", fc, err)
	}
	dir, err := live.lookup(ctx, ic)
	if err == nil && dir.Kind != meta.Dir {
		err = ErrNotDir
	}
	if err != nil {
		return "", pathErr("copy", ic, err)
	}
	r := &meta.RestoreUpdate{From: meta.Live(v.rec.ID), Sources: []meta.Name{nameOf(src)}, Into: dir.ID, Drop: retentionDropped}
	if v.at != nil {
		r.From = *v.at
	} else {
		if err := v.allow(ctx, dir, adding(src.Kind)); err != nil {
			return "", pathErr("copy", ic, err)
		}
		if err := v.mayCopy(ctx, src); err != nil {
			return "", pathErr("copy", fc, err)
		}
		r.As = &meta.Ownership{Owner: ActorOf(ctx).User, Inherit: inheritACL}
	}
	for i := 1; ; i++ {
		name := src.Name
		if i > 1 {
			name = path.Base(numbered("/"+src.Name, i))
		}
		if !validName(name) {
			return "", pathErr("copy", path.Join(ic, src.Name), fs.ErrExist)
		}
		// A name in use is passed over without a try.
		if _, err := live.child(ctx, dir.ID, name); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", pathErr("copy", path.Join(ic, name), err)
		}
		r.Name = name
		err := v.fs.guarded(ctx, func() error {
			return v.fs.meta.Apply(ctx, meta.Change{Volume: v.rec.ID, Restore: r})
		}, dir.ID)
		if errors.Is(err, fs.ErrExist) && i < 1000 {
			continue // taken meanwhile, or by a name differing in case
		}
		if err != nil {
			return "", pathErr("copy", fc, err)
		}
		v.fs.tell(ctx, Change{Dir: dir.ID, Name: name})
		return path.Join(ic, name), nil
	}
}

// mayCopy checks ctx's actor may read n, and everything below it if it is
// a folder, and that no other protocol's lock keeps a file of it from
// being read.
func (v *Volume) mayCopy(ctx context.Context, n meta.Inode) error {
	queue := []meta.Inode{n}
	for len(queue) > 0 {
		e := queue[0]
		queue = queue[1:]
		if err := v.allow(ctx, e, acl.ReadData); err != nil {
			return err
		}
		switch e.Kind {
		case meta.File:
			if e.Size > 0 {
				if err := v.CheckLocks(ctx, e.ID, 0, e.Size-1, false); err != nil {
					return err
				}
			}
		case meta.Dir:
			kids, err := v.children(ctx, e.ID)
			if err != nil {
				return err
			}
			queue = append(queue, kids...)
		}
	}
	return nil
}

// inheritACL is the ACL a copy gets from its new folder's, as newInode
// gives a new entry.
func inheritACL(parent []byte, dir bool, owner, group int64) ([]byte, error) {
	var p *acl.ACL
	if parent != nil {
		var err error
		if p, err = acl.Decode(parent); err != nil {
			return nil, err
		}
	}
	return acl.Encode(acl.Inherit(p, dir, owner, group)), nil
}

// Adopt makes the file a copy of src by sharing src's stored blocks:
// nothing is read, encrypted again or uploaded (ADR-0062). It makes
// WebDAV's COPY and S3's CopyObject instant within a volume.
//
// It applies only when the handle has written nothing since the file was
// emptied -- a new file, or one opened with O_TRUNC -- at offset 0, and
// src is a file of the same volume, live or a snapshot's view, read from
// offset 0 and not changed through its own handle. Otherwise it reports
// false, changes nothing, and the caller copies the bytes. What is copied
// is what src committed, its logged writes merged first (ADR-0054); both
// handles end up past the end, as after copying every byte.
func (f *File) Adopt(ctx context.Context, src *File) (n int64, done bool, err error) {
	if f == src || !f.write || f.v.fs != src.v.fs || f.v.rec.ID != src.v.rec.ID || f.v.at != nil {
		return 0, false, nil
	}
	src.pos.Lock()
	start := src.off
	src.pos.Unlock()
	src.mu.RLock()
	plain := !src.changed && !src.closed && src.read
	src.mu.RUnlock()
	if !plain || start != 0 {
		return 0, false, nil
	}
	fsys := f.v.fs

	// The source's latest committed version.
	var in meta.Inode
	if src.v.at != nil {
		in, err = fsys.meta.GetAt(ctx, *src.v.at, src.ino)
	} else if err = fsys.settleFile(ctx, src.ino); err == nil {
		in, err = fsys.meta.Get(ctx, src.ino)
	}
	if err != nil {
		return 0, true, src.err("read", mapErr(err))
	}
	if in.Content == nil {
		return 0, false, nil // empty: nothing to share
	}
	if src.checked && in.Size > 0 {
		if err := fsys.filelocks.check(src.ino, src.protocol, 0, in.Size-1, false); err != nil {
			return 0, true, src.err("read", err)
		}
	}
	var m crypto.FileMeta
	if err := m.UnmarshalBinary(in.Content); err != nil {
		return 0, true, src.err("read", err)
	}

	f.pos.Lock()
	defer f.pos.Unlock()
	gdone, err := fsys.guard(ctx, f.ino)
	if err != nil {
		return 0, true, f.err("write", err)
	}
	defer gdone()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.closed:
		return 0, true, f.err("write", fs.ErrClosed)
	case f.off != 0 || f.size != 0 || len(f.dirty) > 0 || len(f.small) > 0:
		return 0, false, nil
	}
	if err := f.v.unlocked(); err != nil {
		return 0, true, f.err("write", err)
	}
	if f.checked && m.Size > 0 {
		if err := fsys.filelocks.check(f.ino, f.protocol, 0, m.Size-1, true); err != nil {
			return 0, true, f.err("write", err)
		}
	}
	unlock := fsys.locks.Lock(f.ino)
	defer unlock()
	if f.node != nil {
		if err := fsys.mergeLocked(ctx, f.node); err != nil {
			return 0, true, f.err("write", err)
		}
	}
	cur, err := fsys.meta.Get(ctx, f.ino)
	if err != nil {
		return 0, true, f.err("write", mapErr(err))
	}
	var removed []blockstore.BlockID
	if cur.Content != nil {
		if removed, err = blocksOf(cur.Content); err != nil {
			return 0, true, f.err("write", err)
		}
	}
	// The file key goes out wrapped by the current master key, or the
	// private volume's, as a commit's does (ADR-0044, ADR-0045).
	mtime := fsys.opts.Now()
	fsys.keyGate.RLock()
	if err = f.v.unlocked(); err == nil {
		m.Key, err = fsys.engine.Rewrap(fsys.keyCtx(ctx, f.v.rec.ID), m.Key)
	}
	var content []byte
	if err == nil {
		content, err = m.MarshalBinary()
	}
	if err == nil {
		err = fsys.meta.Apply(ctx, meta.Change{
			Volume:  f.v.rec.ID,
			Content: &meta.ContentUpdate{Inode: f.ino, Old: cur.Content, Size: m.Size, Content: content, MTime: mtime},
			Added:   m.BlockIDs(), Removed: removed,
		})
	}
	fsys.keyGate.RUnlock()
	if err != nil {
		return 0, true, f.err("write", mapErr(err))
	}

	f.dirty, f.filled, f.halves, f.rewrites = map[int64][]byte{}, map[int64]spans{}, map[int64]spans{}, map[int64]bool{}
	f.truncTo, f.changed, f.mtime = -1, false, mtime
	if nd := f.node; nd != nil {
		nd.mu.Lock()
		nd.ver++
		f.pver = nd.ver
		nd.mu.Unlock()
	}
	fsys.tell(f.ctx, Change{Inode: f.ino, Content: true})
	if err := f.setBase(ctx, content); err != nil {
		return 0, true, err
	}
	f.off = m.Size
	src.pos.Lock()
	src.off = max(src.off, in.Size)
	src.pos.Unlock()
	return m.Size, true, nil
}

// ---- Copies to another volume ---------------------------------------------------

// CopyProgress counts how far a copy to another volume got. Its fields may
// be read while the copy runs.
type CopyProgress struct {
	// TotalFiles and TotalBytes are what there is to copy, once counted.
	TotalFiles, TotalBytes atomic.Int64
	// Files and Bytes are what was copied.
	Files, Bytes atomic.Int64
}

// copyChunk is how much a copy to another volume reads and writes at a
// time.
const copyChunk = 1 << 20

// CopyTo copies the file, folder or link at from, everything below it
// included, into the folder into of the volume dst, and returns where the
// copy went. Unlike Copy, it reads the files and writes them again, under
// dst's keys (ADR-0062). v may be a snapshot's view.
//
// It is for the System actor. The copies belong to its user, with the
// ACL into passes down; they keep their modes, modification times and
// extended attributes, symbolic links are copied as links, and hard links
// become files of their own. The copy keeps from's name, or is numbered if
// the name is taken. Into the same volume it is Copy.
//
// p, if not nil, counts the progress. When ctx ends the copy stops: what
// was copied stays, and the file it was writing is removed.
func (v *Volume) CopyTo(ctx context.Context, from string, dst *Volume, into string, p *CopyProgress) (string, error) {
	if !ActorOf(ctx).System {
		return "", pathErr("copy", from, fs.ErrPermission)
	}
	if dst.fs == v.fs && dst.rec.ID == v.rec.ID && dst.area == v.area {
		return v.Copy(ctx, from, into)
	}
	fc, err := clean(from)
	if err == nil && fc == "/" {
		err = fs.ErrInvalid
	}
	if err != nil {
		return "", pathErr("copy", from, err)
	}
	ic, err := clean(into)
	if err == nil {
		err = dst.writable()
	}
	if err != nil {
		return "", pathErr("copy", into, err)
	}
	src, err := v.lookup(ctx, fc)
	if err != nil {
		return "", pathErr("copy", fc, err)
	}
	dir, err := dst.lookup(ctx, ic)
	if err == nil && dir.Kind != meta.Dir {
		err = ErrNotDir
	}
	if err != nil {
		return "", pathErr("copy", ic, err)
	}
	if p == nil {
		p = &CopyProgress{}
	}
	if err := v.countCopy(ctx, src, p); err != nil {
		return "", pathErr("copy", fc, err)
	}
	name := src.Name
	for i := 2; ; i++ {
		if _, err := dst.child(ctx, dir.ID, name); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			return "", pathErr("copy", path.Join(ic, name), err)
		}
		if name = path.Base(numbered("/"+src.Name, i)); !validName(name) || i > 1000 {
			return "", pathErr("copy", path.Join(ic, src.Name), fs.ErrExist)
		}
	}
	to := path.Join(ic, name)
	return to, v.copyAcross(ctx, src, fc, dst, to, p)
}

// countCopy counts the files below n, and their bytes, into p's totals.
func (v *Volume) countCopy(ctx context.Context, n meta.Inode, p *CopyProgress) error {
	queue := []meta.Inode{n}
	for len(queue) > 0 {
		e := queue[0]
		queue = queue[1:]
		switch e.Kind {
		case meta.File:
			p.TotalFiles.Add(1)
			p.TotalBytes.Add(e.Size)
		case meta.Dir:
			kids, err := v.children(ctx, e.ID)
			if err != nil {
				return err
			}
			queue = append(queue, kids...)
		}
	}
	return nil
}

// copyAcross copies n, at sp in v, to dp in dst, and what is below it.
func (v *Volume) copyAcross(ctx context.Context, n meta.Inode, sp string, dst *Volume, dp string, p *CopyProgress) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mode := fs.FileMode(n.Mode) & fs.ModePerm
	switch n.Kind {
	case meta.Symlink:
		if err := dst.Symlink(ctx, n.Target, dp); err != nil {
			return err
		}
	case meta.File:
		if err := v.copyFileAcross(ctx, sp, dst, dp, mode, n.MTime, p); err != nil {
			return err
		}
	case meta.Dir:
		if err := dst.Mkdir(ctx, dp, mode); err != nil {
			return err
		}
		kids, err := v.children(ctx, n.ID)
		if err != nil {
			return err
		}
		for _, k := range kids {
			if err := v.copyAcross(ctx, k, path.Join(sp, k.Name), dst, path.Join(dp, k.Name), p); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	for name, value := range n.Xattrs {
		if strings.HasPrefix(name, reservedXattrs) {
			continue // the server's notes, of no use elsewhere
		}
		if err := dst.SetXattr(ctx, dp, name, value, XattrAny); err != nil {
			return err
		}
	}
	if n.Kind == meta.Dir {
		return dst.Chtimes(ctx, dp, n.MTime)
	}
	return nil
}

// copyFileAcross copies the file at sp in v to a new file at dp in dst.
// If it fails, or ctx ends, the new file is removed.
func (v *Volume) copyFileAcross(ctx context.Context, sp string, dst *Volume, dp string, mode fs.FileMode, mtime time.Time, p *CopyProgress) (err error) {
	in, err := v.OpenFile(ctx, sp, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := dst.OpenFile(ctx, dp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			out.Abort()
			dst.Remove(context.WithoutCancel(ctx), dp)
		}
	}()
	buf := make([]byte, copyChunk)
	for off := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := in.ReadAtContext(ctx, buf, off)
		if n > 0 {
			if _, err := out.WriteAtContext(ctx, buf[:n], off); err != nil {
				return err
			}
			off += int64(n)
			p.Bytes.Add(int64(n))
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	// The last commit takes the time; a file with nothing written has none.
	pending := out.SetModTime(mtime)
	if err := out.CloseContext(ctx); err != nil {
		return err
	}
	if !pending {
		if err := dst.Chtimes(ctx, dp, mtime); err != nil {
			return err
		}
	}
	p.Files.Add(1)
	return nil
}
