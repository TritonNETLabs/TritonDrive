package nfs

import (
	"context"
	"errors"
	"hash/fnv"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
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
//
// A snapshot's copy of the share (ADR-0029) is a shareFS of its own: snap
// is the snapshot, and g read-only, with the snapshot's view as its volume.
// The snapshots folder, which holds one folder per snapshot, is another:
// folder is set. The live share shows the folder at its top, by name only.
type shareFS struct {
	h      *handler
	ctx    context.Context
	g      adapter.Grant
	cred   nfsv3.UnixCred
	snap   int64
	folder bool
	// ids are the entries the request found, by path: what its handles
	// name, and the names it looked up in their folders. Only where each
	// is: their attributes are read again, by id, so changes show. Dropped
	// when the request changes names (ADR-0039).
	ids map[string]int64
}

func (s *shareFS) key(id int64) fileKey { return fileKey{s.g.ID, s.snap, id} }

// relKey is rel as ids keeps it.
func relKey(rel string) string { return strings.Trim(path.Clean("/"+rel), "/") }

// know records that the entry at rel is the one with the given id.
func (s *shareFS) know(rel string, id int64) {
	if s.ids == nil {
		s.ids = map[string]int64{}
	}
	s.ids[relKey(rel)] = id
}

// forget drops what the request found by path, which a change of names
// may have moved.
func (s *shareFS) forget() { s.ids = nil }

// find reads the entry at rel: by its id if the request found it, as a name
// in its folder if the request found the folder, and by its path otherwise
// -- one read of the store, where a path takes one a folder.
func (s *shareFS) find(rel string) (vfs.Entry, error) {
	k := relKey(rel)
	p := s.g.Path(k)
	if id, ok := s.ids[k]; ok {
		return s.g.Volume.StatID(s.ctx, id, path.Base(p))
	}
	var e vfs.Entry
	var err error
	if dir, ok := s.ids[path.Dir("/" + k)[1:]]; ok && k != "" {
		e, err = s.g.Volume.StatAt(s.ctx, dir, path.Base(k))
	} else {
		e, err = s.g.Volume.Stat(s.ctx, p)
	}
	if err == nil {
		s.know(k, e.ID)
	}
	return e, err
}

// virtual reports whether name is the snapshots folder, in the live share.
func (s *shareFS) virtual(name string) bool {
	return s.snap == 0 && !s.folder && strings.Trim(path.Clean("/"+name), "/") == adapter.SnapshotDir
}

// fileid numbers an entry for clients: a live one by its inode id; one in
// a snapshot by the snapshot and the inode together, above every live id,
// so a snapshot's copy is never taken for a hard link of the live file.
// The snapshots folder is snapshot -1.
func fileid(snap, id int64) uint64 {
	if snap == 0 {
		return uint64(id)
	}
	h := fnv.New64a()
	var b [16]byte
	for i := range 8 {
		b[i], b[8+i] = byte(snap>>(8*i)), byte(id>>(8*i))
	}
	h.Write(b[:])
	return 1<<62 | h.Sum64()>>2
}

// snapshotFolder is the folder of the snapshot named name, in the
// snapshots folder.
func (s *shareFS) snapshotFolder(name string) (adapter.SnapshotFolder, bool) {
	view, sn, err := s.g.SnapshotView(s.ctx, name)
	if err != nil {
		return adapter.SnapshotFolder{}, false
	}
	e, err := view.Stat(s.ctx, s.g.Root)
	if err != nil {
		return adapter.SnapshotFolder{}, false
	}
	return adapter.SnapshotFolder{Snapshot: sn, View: view, Entry: adapter.ReadOnly(e, name)}, true
}

// statSnapshots describes the snapshots folder, and in it each snapshot's
// folder; ok reports name is one of them.
func (s *shareFS) statSnapshots(name string) (fi os.FileInfo, ok bool, err error) {
	rel := strings.Trim(path.Clean("/"+name), "/")
	switch {
	case s.folder && rel == "", s.virtual(rel):
		folders, err := s.g.SnapshotFolders(s.ctx)
		if err != nil {
			return nil, true, fsErr(err)
		}
		return s.infoID(adapter.SnapshotsEntry(folders), adapter.SnapshotDir, fileid(-1, 0)), true, nil
	case s.folder:
		f, found := s.snapshotFolder(rel)
		if !found {
			return nil, true, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
		}
		return s.infoID(f.Entry, f.Entry.Name, fileid(f.Snapshot.ID, f.Entry.ID)), true, nil
	}
	return nil, false, nil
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
	e, err := s.find(rel)
	if err != nil || e.IsDir {
		return e, err
	}
	if of := s.h.lookup(s.key(e.ID)); of != nil {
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
	if s.snap != 0 {
		e.Mode &^= 0o222 // a snapshot's: read-only (ADR-0029)
	}
	return s.infoID(e, name, fileid(s.snap, e.ID))
}

func (s *shareFS) infoID(e vfs.Entry, name string, id uint64) os.FileInfo {
	uid, gid := s.cred.UID, s.cred.GID
	if e.Owner > 0 {
		uid = uint32(e.Owner)
	}
	if e.Group > 0 {
		gid = uint32(e.Group)
	}
	return fileInfo{e: e, name: name, sys: &nfsv3.FileInfo{Nlink: uint32(max(e.Links, 1)), UID: uid, GID: gid, Fileid: id}}
}

func (s *shareFS) writable() error {
	if !s.g.Writable || s.folder {
		return fs.ErrPermission
	}
	return nil
}

// writableAt is writable, and refuses the snapshots folder's name too.
func (s *shareFS) writableAt(names ...string) error {
	for _, n := range names {
		if s.virtual(n) {
			return fs.ErrPermission
		}
	}
	return s.writable()
}

// release closes an open handle of the file at rel, if there is one, before
// the file is changed some other way.
func (s *shareFS) release(rel string, abort bool) error {
	e, err := s.find(rel)
	if err != nil || e.IsDir {
		return nil
	}
	return s.h.release(s.ctx, s.key(e.ID), abort)
}

// SameFS implements nfsv3.SameFS: renames stay inside a share, and out of
// its snapshots.
func (s *shareFS) SameFS(other billy.Filesystem) bool {
	o, ok := other.(*shareFS)
	return ok && o.g.ID == s.g.ID && o.snap == s.snap && o.folder == s.folder
}

// SupportsLinks tells FSINFO there are symbolic links (ADR-0024) and hard
// ones (ADR-0025).
func (s *shareFS) SupportsLinks() (hard, symbolic bool) { return true, true }

// Link implements nfsv3.Linker: another name for a file, in the same share.
func (s *shareFS) Link(oldname, newname string) error {
	if err := s.writableAt(newname); err != nil {
		return err
	}
	defer s.forget()
	return fsErr(s.g.Volume.Link(s.ctx, s.g.Path(oldname), s.g.Path(newname)))
}

// Capabilities implements billy.Capable.
func (s *shareFS) Capabilities() billy.Capability {
	if s.g.Writable && !s.folder {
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
	if s.folder || s.virtual(name) {
		if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
			return nil, fs.ErrPermission
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: vfs.ErrIsDir}
	}
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		if err := s.writable(); err != nil {
			return nil, err
		}
		if err := s.release(name, false); err != nil {
			return nil, fsErr(err)
		}
	}
	if flag&os.O_CREATE != 0 {
		defer s.forget()
	}
	f, err := s.g.Volume.OpenFile(s.ctx, s.g.Path(name), flag, perm)
	if err != nil {
		return nil, fsErr(err)
	}
	return &file{f: f, ctx: s.ctx, name: path.Clean(name)}, nil
}

// Stat implements billy.Basic.
func (s *shareFS) Stat(name string) (os.FileInfo, error) {
	if fi, ok, err := s.statSnapshots(name); ok {
		return fi, err
	}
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
	if err := s.writableAt(from, to); err != nil {
		return err
	}
	if err := s.release(to, true); err != nil {
		return fsErr(err)
	}
	defer s.forget()
	return fsErr(s.g.Volume.Rename(s.ctx, s.g.Path(from), s.g.Path(to)))
}

// Remove implements billy.Basic.
func (s *shareFS) Remove(name string) error {
	if err := s.writableAt(name); err != nil {
		return err
	}
	if err := s.release(name, true); err != nil {
		return fsErr(err)
	}
	defer s.forget()
	return fsErr(s.g.Volume.Remove(s.ctx, s.g.Path(name)))
}

// Join implements billy.Basic.
func (s *shareFS) Join(elem ...string) string { return path.Join(elem...) }

// TempFile implements billy.TempFile; NFS never asks for one.
func (s *shareFS) TempFile(string, string) (billy.File, error) { return nil, errors.ErrUnsupported }

// ReadDir implements billy.Dir.
func (s *shareFS) ReadDir(name string) ([]os.FileInfo, error) {
	if s.folder || s.virtual(name) {
		if s.folder && strings.Trim(path.Clean("/"+name), "/") != "" {
			return nil, fsErr(&fs.PathError{Op: "readdir", Path: name, Err: vfs.ErrNotDir})
		}
		folders, err := s.g.SnapshotFolders(s.ctx)
		if err != nil {
			return nil, fsErr(err)
		}
		out := make([]os.FileInfo, len(folders))
		for i, f := range folders {
			out[i] = s.infoID(f.Entry, f.Entry.Name, fileid(f.Snapshot.ID, f.Entry.ID))
		}
		return out, nil
	}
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
	if err := s.writableAt(name); err != nil {
		return err
	}
	defer s.forget()
	return fsErr(s.g.Volume.MkdirAll(s.ctx, s.g.Path(name), perm))
}

// Symlink implements billy.Symlink: the target is stored as the client
// sent it, for clients to follow (ADR-0024).
func (s *shareFS) Symlink(target, link string) error {
	if err := s.writableAt(link); err != nil {
		return err
	}
	defer s.forget()
	return fsErr(s.g.Volume.Symlink(s.ctx, target, s.g.Path(link)))
}

// Readlink implements billy.Symlink.
func (s *shareFS) Readlink(link string) (string, error) {
	if s.folder || s.virtual(link) {
		return "", fsErr(&fs.PathError{Op: "readlink", Path: link, Err: fs.ErrInvalid})
	}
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
	e, err := s.find(name)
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
	if s.folder || s.virtual(name) {
		return mask & (nfsv3.AccessRead | nfsv3.AccessLookup | nfsv3.AccessExecute)
	}
	e, err := s.find(name)
	if err != nil {
		return 0
	}
	m, err := s.g.Volume.AccessID(s.ctx, e.ID)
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
