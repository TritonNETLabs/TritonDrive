package nfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"time"

	billy "github.com/go-git/go-billy/v5"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/adapter/nfs/nfsv3"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/acl"
)

// shareFS is one share as the NFS code sees it during one request: paths
// are relative to the share's folder, and the request's context and
// credential ride along.
type shareFS struct {
	h    *handler
	ctx  context.Context
	g    adapter.Grant
	cred nfsv3.UnixCred
}

var (
	_ billy.Filesystem = (*shareFS)(nil)
	_ billy.Change     = (*shareFS)(nil)
	_ billy.Capable    = (*shareFS)(nil)
	_ nfsv3.SameFS     = (*shareFS)(nil)
	_ nfsv3.Linker     = (*shareFS)(nil)
)

// stat describes rel. A file with writes not yet committed is described as
// its open handle sees it, so the client sees its own unstable writes.
func (s *shareFS) stat(rel string) (vfs.Entry, error) {
	e, err := s.g.Volume.Stat(s.ctx, s.g.Path(rel))
	if err != nil || e.IsDir {
		return e, err
	}
	if of := s.h.lookup(fileKey{s.g.ID, e.ID}); of != nil {
		if of.dirty {
			if fi, err := of.f.Stat(); err == nil {
				e.Size, e.ModTime = fi.Size(), fi.ModTime()
			}
		}
		of.mu.Unlock()
	}
	return e, nil
}

// info describes an entry. One with an owner or a group shows it
// (ADR-0026); one without shows the client's own user and group, as
// everything did before owners, so tools that check they own a folder
// (git, ssh) keep working on it.
func (s *shareFS) info(e vfs.Entry, name string) os.FileInfo {
	uid, gid := s.cred.UID, s.cred.GID
	if e.Owner > 0 {
		uid = uint32(e.Owner)
	}
	if e.Group > 0 {
		gid = uint32(e.Group)
	}
	return fileInfo{e: e, name: name, sys: &nfsv3.FileInfo{Nlink: uint32(max(e.Links, 1)), UID: uid, GID: gid, Fileid: uint64(e.ID)}}
}

func (s *shareFS) writable() error {
	if !s.g.Writable {
		return fs.ErrPermission
	}
	return nil
}

// release closes an open handle of the file at rel, if there is one, before
// the file is changed some other way.
func (s *shareFS) release(rel string, abort bool) error {
	e, err := s.g.Volume.Stat(s.ctx, s.g.Path(rel))
	if err != nil || e.IsDir {
		return nil
	}
	return s.h.release(s.ctx, fileKey{s.g.ID, e.ID}, abort)
}

// SameFS implements nfsv3.SameFS: renames stay inside a share.
func (s *shareFS) SameFS(other billy.Filesystem) bool {
	o, ok := other.(*shareFS)
	return ok && o.g.ID == s.g.ID
}

// SupportsLinks tells FSINFO there are symbolic links (ADR-0024) and hard
// ones (ADR-0025).
func (s *shareFS) SupportsLinks() (hard, symbolic bool) { return true, true }

// Link implements nfsv3.Linker: another name for a file, in the same share.
func (s *shareFS) Link(oldname, newname string) error {
	if err := s.writable(); err != nil {
		return err
	}
	return fsErr(s.g.Volume.Link(s.ctx, s.g.Path(oldname), s.g.Path(newname)))
}

// Capabilities implements billy.Capable.
func (s *shareFS) Capabilities() billy.Capability {
	if s.g.Writable {
		return billy.ReadCapability | billy.WriteCapability | billy.ReadAndWriteCapability | billy.SeekCapability | billy.TruncateCapability
	}
	return billy.ReadCapability | billy.SeekCapability
}

// Create implements billy.Basic.
func (s *shareFS) Create(name string) (billy.File, error) {
	return s.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
}

// Open implements billy.Basic.
func (s *shareFS) Open(name string) (billy.File, error) { return s.OpenFile(name, os.O_RDONLY, 0) }

// OpenFile implements billy.Basic.
func (s *shareFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		if err := s.writable(); err != nil {
			return nil, err
		}
		if err := s.release(name, false); err != nil {
			return nil, fsErr(err)
		}
	}
	f, err := s.g.Volume.OpenFile(s.ctx, s.g.Path(name), flag, perm)
	if err != nil {
		return nil, fsErr(err)
	}
	return &file{f: f, ctx: s.ctx, name: path.Clean(name)}, nil
}

// Stat implements billy.Basic.
func (s *shareFS) Stat(name string) (os.FileInfo, error) {
	e, err := s.stat(name)
	if err != nil {
		return nil, fsErr(err)
	}
	return s.info(e, path.Base(path.Clean("/"+name))), nil
}

// Lstat implements billy.Symlink. NFS clients follow links themselves, so
// Stat never follows them either.
func (s *shareFS) Lstat(name string) (os.FileInfo, error) { return s.Stat(name) }

// Rename implements billy.Basic. A file it replaces loses its writes not
// yet committed.
func (s *shareFS) Rename(from, to string) error {
	if err := s.writable(); err != nil {
		return err
	}
	if err := s.release(to, true); err != nil {
		return fsErr(err)
	}
	return fsErr(s.g.Volume.Rename(s.ctx, s.g.Path(from), s.g.Path(to)))
}

// Remove implements billy.Basic.
func (s *shareFS) Remove(name string) error {
	if err := s.writable(); err != nil {
		return err
	}
	if err := s.release(name, true); err != nil {
		return fsErr(err)
	}
	return fsErr(s.g.Volume.Remove(s.ctx, s.g.Path(name)))
}

// Join implements billy.Basic.
func (s *shareFS) Join(elem ...string) string { return path.Join(elem...) }

// TempFile implements billy.TempFile; NFS never asks for one.
func (s *shareFS) TempFile(string, string) (billy.File, error) { return nil, errors.ErrUnsupported }

// ReadDir implements billy.Dir.
func (s *shareFS) ReadDir(name string) ([]os.FileInfo, error) {
	list, err := s.g.Volume.List(s.ctx, s.g.Path(name))
	if err != nil {
		return nil, fsErr(err)
	}
	out := make([]os.FileInfo, len(list))
	for i, e := range list {
		out[i] = s.info(e, e.Name)
	}
	return out, nil
}

// MkdirAll implements billy.Dir.
func (s *shareFS) MkdirAll(name string, perm os.FileMode) error {
	if err := s.writable(); err != nil {
		return err
	}
	return fsErr(s.g.Volume.MkdirAll(s.ctx, s.g.Path(name), perm))
}

// Symlink implements billy.Symlink: the target is stored as the client
// sent it, for clients to follow (ADR-0024).
func (s *shareFS) Symlink(target, link string) error {
	if err := s.writable(); err != nil {
		return err
	}
	return fsErr(s.g.Volume.Symlink(s.ctx, target, s.g.Path(link)))
}

// Readlink implements billy.Symlink.
func (s *shareFS) Readlink(link string) (string, error) {
	t, err := s.g.Volume.Readlink(s.ctx, s.g.Path(link))
	return t, fsErr(err)
}

// Chroot implements billy.Chroot; NFS never asks for it.
func (s *shareFS) Chroot(string) (billy.Filesystem, error) { return nil, errors.ErrUnsupported }

// Root implements billy.Chroot.
func (s *shareFS) Root() string { return "/" }

// Chmod implements billy.Change. Writes not yet committed are committed
// first, so they cannot undo the change.
func (s *shareFS) Chmod(name string, mode os.FileMode) error {
	if err := s.writable(); err != nil {
		return err
	}
	if err := s.release(name, false); err != nil {
		return fsErr(err)
	}
	return fsErr(s.g.Volume.Chmod(s.ctx, s.g.Path(name), mode))
}

// Lchown implements billy.Change. The clients act as one user, whatever
// ids they send (ADR-0026): making that user the owner, or a group of
// theirs the group, is a change, with the volume's rules; any other id --
// cp -p and rsync send the client's own -- succeeds and changes nothing,
// as before owners.
func (s *shareFS) Lchown(name string, uid, gid int) error {
	if err := s.writable(); err != nil {
		return err
	}
	p := s.g.Path(name)
	e, err := s.g.Volume.Stat(s.ctx, p)
	if err != nil {
		return fsErr(err)
	}
	a, owner, group := s.g.Actor, e.Owner, e.Group
	if a.User != 0 && int64(uid) == a.User {
		owner = a.User
	}
	if slices.Contains(a.Groups, int64(gid)) {
		group = int64(gid)
	}
	return fsErr(s.g.Volume.Chown(s.ctx, p, owner, group))
}

// Chown implements billy.Change, as Lchown.
func (s *shareFS) Chown(name string, uid, gid int) error { return s.Lchown(name, uid, gid) }

// Access implements nfsv3.Accesser: what the clients' user may do with an
// entry, as ACCESS asks, from its ACL (ADR-0026). Looking names up is never
// refused, as passing through folders is not.
func (s *shareFS) Access(name string, mask uint32) uint32 {
	p := s.g.Path(name)
	e, err := s.g.Volume.Stat(s.ctx, p)
	if err != nil {
		return 0
	}
	m, err := s.g.Volume.Access(s.ctx, p)
	if err != nil {
		return 0
	}
	has := func(r acl.Mask) bool { return m&r == r }
	allowed := uint32(nfsv3.AccessLookup)
	if has(acl.ReadData) {
		allowed |= nfsv3.AccessRead
	}
	if e.IsDir {
		allowed |= nfsv3.AccessExecute // meaningless for a folder; clients ask
		if has(acl.AddFile) || has(acl.AddSubdirectory) {
			allowed |= nfsv3.AccessModify | nfsv3.AccessExtend
		}
		if has(acl.DeleteChild) {
			allowed |= nfsv3.AccessDelete
		}
	} else {
		if has(acl.WriteData) {
			allowed |= nfsv3.AccessModify | nfsv3.AccessExtend
		} else if has(acl.AppendData) {
			allowed |= nfsv3.AccessExtend
		}
		if has(acl.Execute) {
			allowed |= nfsv3.AccessExecute
		}
	}
	return mask & allowed
}

// Chtimes implements billy.Change; only the modification time is kept.
func (s *shareFS) Chtimes(name string, _ time.Time, mtime time.Time) error {
	if err := s.writable(); err != nil {
		return err
	}
	if err := s.release(name, false); err != nil {
		return fsErr(err)
	}
	return fsErr(s.g.Volume.Chtimes(s.ctx, s.g.Path(name), mtime))
}

// fileInfo is a vfs.Entry with the attributes NFS wants besides.
type fileInfo struct {
	e    vfs.Entry
	name string
	sys  *nfsv3.FileInfo
}

func (i fileInfo) Name() string       { return i.name }
func (i fileInfo) Size() int64        { return i.e.Size }
func (i fileInfo) Mode() fs.FileMode  { return i.e.Mode }
func (i fileInfo) ModTime() time.Time { return i.e.ModTime }
func (i fileInfo) IsDir() bool        { return i.e.IsDir }
func (i fileInfo) Sys() any           { return i.sys }

// file is a billy.File over a VFS handle, for the requests that open files
// themselves: CREATE and SETATTR's truncate.
type file struct {
	f    *vfs.File
	ctx  context.Context
	name string
}

func (f *file) Name() string                              { return f.name }
func (f *file) Write(p []byte) (int, error)               { n, err := f.f.Write(p); return n, fsErr(err) }
func (f *file) Read(p []byte) (int, error)                { return f.f.Read(p) }
func (f *file) ReadAt(p []byte, off int64) (int, error)   { return f.f.ReadAtContext(f.ctx, p, off) }
func (f *file) Seek(off int64, whence int) (int64, error) { return f.f.Seek(off, whence) }
func (f *file) Close() error                              { return fsErr(f.f.CloseContext(f.ctx)) }
func (f *file) Lock() error                               { return nil }
func (f *file) Unlock() error                             { return nil }
func (f *file) Truncate(size int64) error                 { return fsErr(f.f.Truncate(size)) }
