package sftp

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// handler serves one signed-in user's SFTP session. Grants are looked up on
// every request, so access changes apply to open sessions at once.
type handler struct {
	ctx  context.Context
	dir  adapter.Directory
	user string
	obs  adapter.Observer // nil when nobody is watching
}

var (
	_ sftp.LstatFileLister    = (*handler)(nil)
	_ sftp.ReadlinkFileLister = (*handler)(nil)
)

// report tells the observer about an operation on a share.
func (h *handler) report(t target, op string, err error) {
	if h.obs == nil || t.top || t.g.Share == "" {
		return
	}
	out := adapter.OutcomeOf(err)
	if errors.Is(err, sftp.ErrSSHFxPermissionDenied) {
		out = adapter.OutcomeDenied
	}
	h.obs.ShareRequest(t.g.Share, "sftp", op, out)
}

// counted reports the bytes read and written through a file handle when
// the client closes it.
type counted struct {
	*appendFile
	h           *handler
	share       string
	read, wrote adapter.ByteCounter
}

func (c *counted) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.appendFile.ReadAt(p, off)
	c.read.Add(n)
	return n, err
}

func (c *counted) WriteAt(p []byte, off int64) (int, error) {
	n, err := c.appendFile.WriteAt(p, off)
	c.wrote.Add(n)
	return n, err
}

func (c *counted) Close() error {
	err := c.appendFile.Close()
	if n := c.read.Take(); n > 0 {
		c.h.obs.ShareBytes(c.share, "sftp", "out", n)
	}
	if n := c.wrote.Take(); n > 0 {
		c.h.obs.ShareBytes(c.share, "sftp", "in", n)
	}
	return err
}

// wrap counts a handle's bytes when someone is watching.
func (h *handler) wrap(t target, f *appendFile) sftp.WriterAtReaderAt {
	if h.obs == nil {
		return f
	}
	return &counted{appendFile: f, h: h, share: t.g.Share}
}

func (h *handler) handlers() sftp.Handlers {
	return sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h}
}

// target is a resolved request path: the virtual top directory that lists
// the shares, or a path inside one share.
//
// Below a share's hidden snapshots folder (ADR-0029), g is the snapshot's
// read-only view and inner the path below the snapshot's folder; place
// says which, and name is the snapshot's.
type target struct {
	top   bool
	g     adapter.Grant
	inner string
	place adapter.Place
	name  string
}

func (t target) shareRoot() bool  { return !t.top && t.g.IsRoot(t.inner) }
func (t target) vol() *vfs.Volume { return t.g.Volume }

// at returns where t is in its volume. Symbolic links are followed as a
// POSIX system would -- the last element only if follow, as lstat, unlink
// and rename do not -- but never out of the share (ADR-0024).
func (h *handler) at(t target, follow bool) (string, error) {
	return t.vol().Resolve(t.g.Context(h.ctx), t.g.Root, t.inner, follow)
}

func (h *handler) resolve(p string) (target, error) {
	c := path.Clean("/" + p)
	if c == "/" {
		return target{top: true}, nil
	}
	share, rest, _ := strings.Cut(c[1:], "/")
	grants, err := h.dir.Grants(h.ctx, h.user)
	if err != nil {
		return target{}, err
	}
	g, ok := adapter.Find(adapter.Through(grants, "sftp"), share)
	if !ok {
		return target{}, &fs.PathError{Op: "open", Path: c, Err: fs.ErrNotExist}
	}
	r, err := g.Route(h.ctx, rest)
	if err != nil {
		return target{}, err
	}
	return target{g: r.Grant, inner: r.Path, place: r.Place, name: r.Name}, nil
}

// resolveNew resolves a path where something is to be created. Directly
// below the top directory only shares exist, and in a share's snapshots
// folder only snapshots (ADR-0029), so creating anything else there is
// refused rather than reported missing.
func (h *handler) resolveNew(p string) (target, error) {
	t, err := h.resolve(p)
	c := path.Clean("/" + p)[1:]
	_, inShare, _ := strings.Cut(c, "/")
	if errors.Is(err, fs.ErrNotExist) && (!strings.Contains(c, "/") || adapter.InSnapshots(inShare)) {
		return target{}, sftp.ErrSSHFxPermissionDenied
	}
	return t, err
}

// status turns errors into what the SFTP client should see.
func status(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrPermission):
		return sftp.ErrSSHFxPermissionDenied
	}
	return err
}

// changeable fails unless t is inside a writable share. With entry set, the
// share's root folder itself is protected too.
func changeable(t target, entry bool) error {
	if t.top || t.place != adapter.Live || !t.g.Writable || (entry && t.shareRoot()) {
		return sftp.ErrSSHFxPermissionDenied
	}
	return nil
}

func openFlags(pf sftp.FileOpenFlags) int {
	flag := 0
	if pf.Creat {
		flag |= os.O_CREATE
	}
	if pf.Trunc {
		flag |= os.O_TRUNC
	}
	if pf.Excl {
		flag |= os.O_EXCL
	}
	if pf.Append {
		flag |= os.O_APPEND
	}
	return flag
}

// Fileread implements sftp.FileReader.
func (h *handler) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	t, err := h.resolve(r.Filepath)
	if err != nil {
		return nil, status(err)
	}
	if t.top || t.place == adapter.Snapshots {
		return nil, &fs.PathError{Op: "open", Path: r.Filepath, Err: vfs.ErrIsDir}
	}
	var f *vfs.File
	p, err := h.at(t, true)
	if err == nil {
		f, err = t.vol().OpenFile(t.g.Context(h.ctx), p, os.O_RDONLY, 0)
	}
	h.report(t, "read", err)
	if err != nil {
		return nil, status(err)
	}
	return h.wrap(t, &appendFile{File: f}), nil
}

// Filewrite implements sftp.FileWriter.
func (h *handler) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	return h.open(r, os.O_WRONLY)
}

// OpenFile implements sftp.OpenFileWriter, for handles opened to read and
// write.
func (h *handler) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) {
	return h.open(r, os.O_RDWR)
}

func (h *handler) open(r *sftp.Request, access int) (sftp.WriterAtReaderAt, error) {
	t, err := h.resolveNew(r.Filepath)
	if err != nil {
		return nil, status(err)
	}
	if err := changeable(t, false); err != nil {
		h.report(t, "write", err)
		return nil, err
	}
	pf := r.Pflags()
	var f *vfs.File
	p, err := h.at(t, true)
	if err == nil {
		f, err = t.vol().OpenFile(t.g.Context(h.ctx), p, access|openFlags(pf), 0o644)
	}
	h.report(t, "write", err)
	if err != nil {
		return nil, status(err)
	}
	return h.wrap(t, &appendFile{File: f, append: pf.Append}), nil
}

// appendFile sends every write of an append-mode handle to the end of the
// file, whatever offset the client gave, as OpenSSH does.
type appendFile struct {
	*vfs.File
	append bool
}

func (f *appendFile) WriteAt(p []byte, off int64) (n int, err error) {
	if f.append {
		n, err = f.File.Write(p)
	} else {
		n, err = f.File.WriteAt(p, off)
	}
	return n, lockStatus(err)
}

func (f *appendFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	return n, lockStatus(err)
}

// lockStatus answers I/O another protocol's lock refuses with permission
// denied (ADR-0028): pkg/sftp makes any other error a plain failure.
func lockStatus(err error) error {
	if errors.Is(err, vfs.ErrLockConflict) {
		return sftp.ErrSSHFxPermissionDenied
	}
	return err
}

// Filecmd implements sftp.FileCmder.
func (h *handler) Filecmd(r *sftp.Request) error {
	var t target
	err := h.filecmd(r, &t)
	h.report(t, strings.ToLower(r.Method), err)
	return err
}

// filecmd does Filecmd's work, setting *seen to the share target once
// resolved, for the report.
func (h *handler) filecmd(r *sftp.Request, seen *target) error {
	switch r.Method {
	case "Rename":
		return h.rename(r, false, seen)
	case "Symlink":
		return h.symlink(r, seen)
	case "Link":
		return h.link(r, seen)
	}
	resolve := h.resolve
	if r.Method == "Mkdir" {
		resolve = h.resolveNew
	}
	t, err := resolve(r.Filepath)
	if err != nil {
		return status(err)
	}
	*seen = t
	if t.top || t.place == adapter.Snapshots {
		return sftp.ErrSSHFxPermissionDenied
	}
	vol := t.vol()
	p, err := h.at(t, r.Method == "Setstat")
	if err != nil {
		return status(err)
	}
	switch r.Method {
	case "Setstat":
		if err := changeable(t, false); err != nil {
			return err
		}
		attrs, set := r.Attributes(), r.AttrFlags()
		if set.Size {
			if err := vol.Truncate(t.g.Context(h.ctx), p, int64(attrs.Size)); err != nil {
				return status(err)
			}
		}
		if set.Permissions {
			if err := vol.Chmod(t.g.Context(h.ctx), p, fs.FileMode(attrs.Mode)); err != nil {
				return status(err)
			}
		}
		if set.Acmodtime {
			if err := vol.Chtimes(t.g.Context(h.ctx), p, time.Unix(int64(attrs.Mtime), 0)); err != nil {
				return status(err)
			}
		}
		if set.UidGid {
			// Owners change by the volume's rules (ADR-0026): taking a file
			// over, or moving it to a group one is in.
			if err := vol.Chown(t.g.Context(h.ctx), p, int64(attrs.UID), int64(attrs.GID)); err != nil {
				return status(err)
			}
		}
		return nil
	case "Mkdir":
		if err := changeable(t, true); err != nil {
			return err
		}
		return status(vol.Mkdir(t.g.Context(h.ctx), p, 0o755))
	case "Rmdir", "Remove":
		if err := changeable(t, true); err != nil {
			return err
		}
		e, err := vol.Stat(t.g.Context(h.ctx), p)
		if err != nil {
			return status(err)
		}
		if r.Method == "Rmdir" && !e.IsDir {
			return &fs.PathError{Op: "rmdir", Path: r.Filepath, Err: vfs.ErrNotDir}
		}
		if r.Method == "Remove" && e.IsDir {
			return &fs.PathError{Op: "remove", Path: r.Filepath, Err: vfs.ErrIsDir}
		}
		return status(vol.Remove(t.g.Context(h.ctx), p))
	}
	return sftp.ErrSSHFxOpUnsupported
}

// symlink makes a symbolic link at r.Target to r.Filepath, stored as the
// client sent it: pkg/sftp puts the link's path in Target.
func (h *handler) symlink(r *sftp.Request, seen *target) error {
	t, err := h.resolveNew(r.Target)
	if err != nil {
		return status(err)
	}
	*seen = t
	if err := changeable(t, true); err != nil {
		return err
	}
	p, err := h.at(t, false)
	if err != nil {
		return status(err)
	}
	return status(t.vol().Symlink(t.g.Context(h.ctx), r.Filepath, p))
}

// link gives the entry at r.Filepath another name, r.Target, in the same
// share: OpenSSH's hardlink@openssh.com (ADR-0025). Like link(2), neither
// is followed if it is a symbolic link.
func (h *handler) link(r *sftp.Request, seen *target) error {
	src, err := h.resolve(r.Filepath)
	if err != nil {
		return status(err)
	}
	*seen = src
	dst, err := h.resolveNew(r.Target)
	if err != nil {
		return status(err)
	}
	if err := changeable(src, true); err != nil {
		return err
	}
	if err := changeable(dst, true); err != nil {
		return err
	}
	if src.g.Share != dst.g.Share {
		return sftp.ErrSSHFxOpUnsupported
	}
	from, err := h.at(src, false)
	if err != nil {
		return status(err)
	}
	to, err := h.at(dst, false)
	if err != nil {
		return status(err)
	}
	return status(src.vol().Link(src.g.Context(h.ctx), from, to))
}

// PosixRename implements sftp.PosixRenameFileCmder: rename, replacing the
// target.
func (h *handler) PosixRename(r *sftp.Request) error {
	var t target
	err := h.rename(r, true, &t)
	h.report(t, "rename", err)
	return err
}

// rename moves a file or folder within one share. Plain SFTP rename refuses
// to replace an existing target; the posix-rename extension replaces it. A
// link is moved itself, not what it leads to.
func (h *handler) rename(r *sftp.Request, replace bool, seen *target) error {
	src, err := h.resolve(r.Filepath)
	if err != nil {
		return status(err)
	}
	*seen = src
	dst, err := h.resolve(r.Target)
	if err != nil {
		return status(err)
	}
	if err := changeable(src, true); err != nil {
		return err
	}
	if err := changeable(dst, true); err != nil {
		return err
	}
	if src.g.Share != dst.g.Share {
		return sftp.ErrSSHFxOpUnsupported
	}
	from, err := h.at(src, false)
	if err != nil {
		return status(err)
	}
	to, err := h.at(dst, false)
	if err != nil {
		return status(err)
	}
	if !replace {
		if _, err := src.vol().Stat(src.g.Context(h.ctx), to); err == nil {
			return &fs.PathError{Op: "rename", Path: r.Target, Err: fs.ErrExist}
		}
	}
	return status(src.vol().Rename(src.g.Context(h.ctx), from, to))
}

// Filelist implements sftp.FileLister.
func (h *handler) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	var t target
	l, err := h.filelist(r, &t, true)
	h.report(t, strings.ToLower(r.Method), err)
	return l, err
}

// Lstat implements sftp.LstatFileLister: a link describes itself.
func (h *handler) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	var t target
	l, err := h.filelist(r, &t, false)
	h.report(t, "lstat", err)
	return l, err
}

func (h *handler) filelist(r *sftp.Request, seen *target, follow bool) (sftp.ListerAt, error) {
	t, err := h.resolve(r.Filepath)
	if err != nil {
		return nil, status(err)
	}
	*seen = t
	if t.top {
		switch r.Method {
		case "List":
			return h.shares()
		case "Stat", "Lstat":
			return listerat{topInfo()}, nil
		}
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	if t.place == adapter.Snapshots {
		return h.snapshots(t, r.Method)
	}
	p, err := h.at(t, follow)
	if err != nil {
		return nil, status(err)
	}
	switch r.Method {
	case "List":
		entries, err := t.vol().List(t.g.Context(h.ctx), p)
		if err != nil {
			return nil, status(err)
		}
		out := make(listerat, len(entries))
		for i, e := range entries {
			out[i] = e.FileInfo()
		}
		return out, nil
	case "Stat", "Lstat":
		e, err := t.vol().Stat(t.g.Context(h.ctx), p)
		if err != nil {
			return nil, status(err)
		}
		switch {
		case t.place == adapter.InSnapshot && t.shareRoot():
			e = adapter.ReadOnly(e, t.name)
		case t.shareRoot():
			e = shareEntry(t.g, e)
		}
		return listerat{e.FileInfo()}, nil
	}
	return nil, sftp.ErrSSHFxOpUnsupported
}

// snapshots lists, or describes, a share's snapshots folder (ADR-0029).
func (h *handler) snapshots(t target, method string) (sftp.ListerAt, error) {
	folders, err := t.g.SnapshotFolders(h.ctx)
	if err != nil {
		return nil, status(err)
	}
	switch method {
	case "List":
		out := make(listerat, len(folders))
		for i, f := range folders {
			out[i] = f.Entry.FileInfo()
		}
		return out, nil
	case "Stat", "Lstat":
		return listerat{adapter.SnapshotsEntry(folders).FileInfo()}, nil
	}
	return nil, sftp.ErrSSHFxOpUnsupported
}

// Readlink implements sftp.ReadlinkFileLister.
func (h *handler) Readlink(p string) (string, error) {
	t, err := h.resolve(p)
	if err != nil {
		return "", status(err)
	}
	if t.top || t.place == adapter.Snapshots {
		return "", &fs.PathError{Op: "readlink", Path: p, Err: fs.ErrInvalid}
	}
	q, err := h.at(t, false)
	var link string
	if err == nil {
		link, err = t.vol().Readlink(t.g.Context(h.ctx), q)
	}
	h.report(t, "readlink", err)
	return link, status(err)
}

func topInfo() fs.FileInfo {
	return vfs.Entry{Name: "/", Mode: fs.ModeDir | 0o555, IsDir: true, ModTime: time.Now()}.FileInfo()
}

// shareEntry presents a share's root folder under the share's name, without
// write permission bits when the share is read-only.
func shareEntry(g adapter.Grant, e vfs.Entry) vfs.Entry {
	e.Name = g.Share
	if !g.Writable {
		e.Mode &^= 0o222
	}
	return e
}

// shares lists the virtual top directory: one folder per share.
func (h *handler) shares() (sftp.ListerAt, error) {
	grants, err := h.dir.Grants(h.ctx, h.user)
	if err != nil {
		return nil, err
	}
	var out listerat
	for _, g := range grants {
		e, err := g.Volume.Stat(g.Context(h.ctx), g.Path("/"))
		if err != nil {
			continue // a share whose folder is gone is not listed
		}
		out = append(out, shareEntry(g, e).FileInfo())
	}
	return out, nil
}

// listerat serves a fixed list in pages.
type listerat []fs.FileInfo

func (l listerat) ListAt(dst []fs.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[off:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}
