//go:build linux

package fuse

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"sync"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// node is a share's folder or anything below it.
type node struct {
	gofs.Inode
	c       *config
	share   string
	shareID int64
	id      int64 // the inode's id in the share's volume
}

var (
	_ gofs.NodeFsyncer   = (*node)(nil)
	_ gofs.NodeGetattrer = (*node)(nil)
	_ gofs.NodeSetattrer = (*node)(nil)
	_ gofs.NodeLookuper  = (*node)(nil)
	_ gofs.NodeOpendirer = (*node)(nil)
	_ gofs.NodeReaddirer = (*node)(nil)
	_ gofs.NodeMkdirer   = (*node)(nil)
	_ gofs.NodeCreater   = (*node)(nil)
	_ gofs.NodeOpener    = (*node)(nil)
	_ gofs.NodeUnlinker  = (*node)(nil)
	_ gofs.NodeRmdirer   = (*node)(nil)
	_ gofs.NodeRenamer   = (*node)(nil)
	_ gofs.NodeStatfser  = (*node)(nil)
	_ gofs.NodeAccesser  = (*node)(nil)
)

// need is what an operation does with a share.
type need int

const (
	// meta looks names up and reads attributes: root may, for Samba
	// resolving a share's path before it acts as the user.
	meta need = iota
	// read lists directories and reads files.
	read
	// write changes anything.
	write
)

func needFor(writes bool) need {
	if writes {
		return write
	}
	return read
}

// resolve checks the caller may do what the operation needs with the
// node's share, and returns the grant and the node's current path in the
// volume.
func (n *node) resolve(ctx context.Context, w need) (adapter.Grant, string, syscall.Errno) {
	g, err := n.granted(ctx, w)
	if err != 0 {
		return g, "", err
	}
	p, err := n.place(ctx, g)
	return g, p, err
}

// Fsync comes for a folder; a file's goes to its handle. It returns once
// every change made on the volume so far is in the clouds, the folder's
// among them, unless the volume has faster saves (ADR-0067): a program
// that renames a file into place and syncs the folder knows the name
// holds.
func (n *node) Fsync(ctx context.Context, f gofs.FileHandle, flags uint32) syscall.Errno {
	g, err := n.granted(ctx, read)
	if err != 0 {
		return err
	}
	return errno(g.Volume.Save(g.Context(ctx)))
}

// granted checks the caller may do what the operation needs with the
// node's share, and returns the grant.
func (n *node) granted(ctx context.Context, w need) (adapter.Grant, syscall.Errno) {
	g, err := n.c.grant(ctx, n.share, w == meta)
	if err != 0 {
		return g, err
	}
	if g.ID != n.shareID {
		return g, syscall.ESTALE // the share was deleted and made again
	}
	if w == write && !g.Writable {
		return g, syscall.EACCES
	}
	return g, 0
}

// place returns the node's current path in the volume, inside the grant's
// folder.
func (n *node) place(ctx context.Context, g adapter.Grant) (string, syscall.Errno) {
	// Any of the inode's names inside the share will do: one moved out of
	// it, or a hard link elsewhere, does not count (ADR-0025).
	p, err := g.Volume.PathIn(g.Context(ctx), n.id, g.Root)
	if err != nil {
		return "", syscall.ESTALE // gone, or no longer in the share
	}
	return p, 0
}

func (n *node) request(op string, err syscall.Errno) syscall.Errno {
	outcome := adapter.OutcomeOK
	switch err {
	case 0:
	case syscall.EACCES:
		outcome = adapter.OutcomeDenied
	case syscall.ENOENT, syscall.ESTALE, syscall.ENODATA:
		outcome = adapter.OutcomeNotFound
	default:
		outcome = adapter.OutcomeError
	}
	n.c.Observe.ShareRequest(n.share, n.c.Protocol, op, outcome)
	return err
}

// child makes the inode for an entry below n.
func (n *node) child(ctx context.Context, e vfs.Entry, out *fuse.EntryOut) *gofs.Inode {
	attr(n.shareID, e, &out.Attr)
	c := &node{c: n.c, share: n.share, shareID: n.shareID, id: e.ID}
	return n.c.inodes.add(e.ID, n.NewInode(ctx, c, gofs.StableAttr{Mode: fileType(e), Ino: out.Attr.Ino}))
}

func (n *node) Getattr(ctx context.Context, f gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if h, ok := f.(*handle); ok {
		return h.Getattr(ctx, out)
	}
	g, p, err := n.resolve(ctx, meta)
	if err != 0 {
		return err
	}
	e, serr := g.Volume.Stat(g.Context(ctx), p)
	if serr != nil {
		return errno(serr)
	}
	attr(n.shareID, e, &out.Attr)
	return 0
}

// Setattr changes the size, the modification time, and the owner and
// group, as the volume's rules allow (ADR-0026). Modes are kept but not
// shown.
func (n *node) Setattr(ctx context.Context, f gofs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if _, ok := n.c.replaying(ctx, n, ""); ok {
		return n.Getattr(ctx, f, out) // a change made elsewhere, told (replay.go)
	}
	g, p, err := n.resolve(ctx, write)
	if err != 0 {
		return err
	}
	if err := chown(ctx, g, p, in); err != 0 {
		return n.request("chown", err)
	}
	if size, ok := in.GetSize(); ok {
		if h, ok := f.(*handle); ok && h.write {
			h.mu.Lock()
			terr := h.f.Truncate(int64(size))
			if terr == nil {
				h.dirty, h.lastWrite = true, time.Now()
			}
			h.mu.Unlock()
			if err := errno(terr); err != 0 {
				return err
			}
		} else if err := errno(g.Volume.Truncate(g.Context(ctx), p, int64(size))); err != 0 {
			return err
		}
	}
	if mode, ok := in.GetMode(); ok {
		if err := errno(g.Volume.Chmod(g.Context(ctx), p, os.FileMode(mode).Perm())); err != 0 {
			return err
		}
	}
	if mtime, ok := in.GetMTime(); ok {
		// An open handle with writes to commit records the time with them:
		// Samba sets the time of a file it is still writing, and committing
		// for it would store the blocks being written before they are full.
		h, ok := f.(*handle)
		if !ok || !h.write || !h.f.SetModTime(mtime) {
			if err := errno(g.Volume.Chtimes(g.Context(ctx), p, mtime)); err != 0 {
				return err
			}
		}
	}
	return n.Getattr(ctx, f, out)
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	if a, ok := n.c.replaying(ctx, n, name); ok {
		if a.found == nil {
			return nil, syscall.ENOENT
		}
		return n.child(ctx, *a.found, out), 0
	}
	g, err := n.granted(ctx, meta)
	if err != 0 {
		return nil, err
	}
	if f := n.c.folders.folder(readerOf(g), n.id); f != nil {
		if name == adapter.SnapshotDir && f.Path() == path.Clean("/"+g.Root) {
			return n.snapshotsDir(ctx, out), 0
		}
		e, found := f.Lookup(name)
		if !found {
			return nil, syscall.ENOENT
		}
		return n.child(ctx, e, out), 0
	}
	p, err := n.place(ctx, g)
	if err != 0 {
		return nil, err
	}
	if name == adapter.SnapshotDir && p == path.Clean("/"+g.Root) {
		return n.snapshotsDir(ctx, out), 0 // hidden: Readdir does not list it
	}
	e, serr := g.Volume.Stat(g.Context(ctx), path.Join(p, name))
	if serr != nil {
		return nil, errno(serr)
	}
	return n.child(ctx, e, out), 0
}

func (n *node) Opendir(ctx context.Context) syscall.Errno {
	_, _, err := n.resolve(ctx, read)
	return err
}

// Readdir lists the folder, and keeps it for the lookups and attribute
// reads that follow (folders).
func (n *node) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	gen := n.c.folders.reading()
	g, p, err := n.resolve(ctx, read)
	if err != 0 {
		return nil, n.request("list", err)
	}
	f, lerr := g.Volume.ReadFolder(g.Context(ctx), p)
	if lerr != nil {
		return nil, n.request("list", errno(lerr))
	}
	if f.ID() == n.id {
		n.c.folders.keep(readerOf(g), f, gen)
	}
	list := f.Entries()
	out := make([]fuse.DirEntry, len(list))
	for i, e := range list {
		out[i] = fuse.DirEntry{Name: e.Name, Mode: fileType(e), Ino: ino(n.shareID, e.ID)}
	}
	n.request("list", 0)
	return gofs.NewListDirStream(out), 0
}

func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	if a, ok := n.c.replaying(ctx, n, name); ok && a.made != nil {
		return n.child(ctx, *a.made, out), 0
	}
	g, p, err := n.resolve(ctx, write)
	if err != 0 {
		return nil, n.request("mkdir", err)
	}
	child := path.Join(p, name)
	if err := errno(g.Volume.Mkdir(g.Context(ctx), child, os.FileMode(mode).Perm()|0o700)); err != 0 {
		return nil, n.request("mkdir", err)
	}
	e, serr := g.Volume.Stat(g.Context(ctx), child)
	if serr != nil {
		return nil, n.request("mkdir", errno(serr))
	}
	n.request("mkdir", 0)
	return n.child(ctx, e, out), 0
}

// openFlags keeps the flags the VFS understands.
func openFlags(flags uint32) int {
	return int(flags) & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR | os.O_CREATE | os.O_EXCL | os.O_TRUNC | os.O_APPEND)
}

func writes(flags int) bool {
	return flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0
}

func (n *node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*gofs.Inode, gofs.FileHandle, uint32, syscall.Errno) {
	if a, ok := n.c.replaying(ctx, n, name); ok && a.made != nil {
		return n.child(ctx, *a.made, out), replayHandle{}, 0, 0
	}
	g, p, err := n.resolve(ctx, write)
	if err != 0 {
		return nil, nil, 0, n.request("create", err)
	}
	child := path.Join(p, name)
	fl := openFlags(flags) | os.O_CREATE
	if fl&(os.O_WRONLY|os.O_RDWR) == 0 {
		fl |= os.O_RDWR
	}
	f, oerr := g.Volume.OpenFile(g.Context(ctx), child, fl, os.FileMode(mode).Perm()|0o600)
	if oerr != nil {
		return nil, nil, 0, n.request("create", errno(oerr))
	}
	e, serr := g.Volume.Stat(g.Context(ctx), child)
	if serr != nil {
		f.Abort()
		return nil, nil, 0, n.request("create", errno(serr))
	}
	n.request("create", 0)
	return n.child(ctx, e, out), n.c.track(&handle{n: n, f: f, vol: g.Volume, write: true}), 0, 0
}

func (n *node) Open(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	fl := openFlags(flags) &^ (os.O_CREATE | os.O_EXCL)
	g, p, err := n.resolve(ctx, needFor(writes(fl)))
	if err != 0 {
		return nil, 0, n.request("open", err)
	}
	f, oerr := g.Volume.OpenFile(g.Context(ctx), p, fl, 0)
	if oerr != nil {
		return nil, 0, n.request("open", errno(oerr))
	}
	n.request("open", 0)
	return n.c.track(&handle{n: n, f: f, vol: g.Volume, write: writes(fl)}), 0, 0
}

func (n *node) remove(ctx context.Context, op, name string) syscall.Errno {
	if a, ok := n.c.replaying(ctx, n, name); ok && a.found != nil {
		return 0
	}
	g, p, err := n.resolve(ctx, write)
	if err != 0 {
		return n.request(op, err)
	}
	return n.request(op, errno(g.Volume.Remove(g.Context(ctx), path.Join(p, name))))
}

func (n *node) Unlink(ctx context.Context, name string) syscall.Errno {
	return n.remove(ctx, "remove", name)
}

func (n *node) Rmdir(ctx context.Context, name string) syscall.Errno {
	return n.remove(ctx, "rmdir", name)
}

// renameNoReplace is RENAME_NOREPLACE; other rename flags are refused.
const renameNoReplace = 1

func (n *node) Rename(ctx context.Context, name string, newParent gofs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	if a, ok := n.c.replaying(ctx, n, name); ok && a.found != nil {
		return 0
	}
	to, ok := newParent.(*node)
	if !ok || to.shareID != n.shareID {
		return n.request("rename", syscall.EXDEV)
	}
	if flags&^renameNoReplace != 0 {
		return n.request("rename", syscall.EINVAL)
	}
	g, from, err := n.resolve(ctx, write)
	if err != 0 {
		return n.request("rename", err)
	}
	_, dir, err := to.resolve(ctx, write)
	if err != 0 {
		return n.request("rename", err)
	}
	target := path.Join(dir, newName)
	if flags&renameNoReplace != 0 {
		if _, err := g.Volume.Stat(g.Context(ctx), target); err == nil {
			return n.request("rename", syscall.EEXIST)
		}
	}
	return n.request("rename", errno(g.Volume.Rename(g.Context(ctx), path.Join(from, name), target)))
}

func (n *node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	g, _, err := n.resolve(ctx, meta)
	if err != 0 {
		return err
	}
	return statfs(ctx, g, out)
}

// statfs reports the space of a share's volume.
func statfs(ctx context.Context, g adapter.Grant, out *fuse.StatfsOut) syscall.Errno {
	info, ierr := g.Volume.Info(g.Context(ctx))
	if ierr != nil {
		return errno(ierr)
	}
	const bs = 4096
	free := info.Free
	if free < 0 {
		free = 1 << 50
	}
	out.Bsize, out.Frsize, out.NameLen = bs, bs, 255
	out.Blocks = uint64(info.Used+free) / bs
	out.Bfree, out.Bavail = uint64(free)/bs, uint64(free)/bs
	out.Files, out.Ffree = 1<<40, 1<<40
	return 0
}

// Access answers access(2): seeing needs a grant, writing a writable one;
// and the ACL must give the caller what they ask (ADR-0026) -- reading,
// writing (a folder's: adding files), executing a file. Passing through a
// folder is never refused.
func (n *node) Access(ctx context.Context, mask uint32) syscall.Errno {
	w := meta
	if mask&2 != 0 { // W_OK
		w = write
	}
	g, p, err := n.resolve(ctx, w)
	if err != 0 || mask&7 == 0 {
		return err
	}
	e, serr := g.Volume.Stat(g.Context(ctx), p)
	if serr != nil {
		return errno(serr)
	}
	has, aerr := g.Volume.Access(g.Context(ctx), p)
	if aerr != nil {
		return errno(aerr)
	}
	var need acl.Mask
	if mask&4 != 0 {
		need |= acl.ReadData
	}
	if mask&2 != 0 && e.IsDir {
		need |= acl.AddFile
	} else if mask&2 != 0 {
		need |= acl.WriteData
	}
	if mask&1 != 0 && !e.IsDir {
		need |= acl.Execute
	}
	if has&need != need {
		return syscall.EACCES
	}
	return 0
}

// ---- Open files --------------------------------------------------------------------

// handle is an open file. Writes are buffered in its VFS handle and
// committed when the caller flushes it (every close does, and so does an
// SMB flush), so a failure -- a full volume -- reaches the caller; and
// when its writes pause for CommitAfter while it stays open.
type handle struct {
	n     *node
	f     *vfs.File
	vol   *vfs.Volume
	write bool

	mu        sync.Mutex
	dirty     bool // writes not yet committed
	lastWrite time.Time

	lockMu sync.Mutex
	owners map[uint64]bool // the kernel's lock owners locking through it
}

// track registers a handle open for writing, for commitPaused.
func (c *config) track(h *handle) *handle {
	if h.write {
		c.mu.Lock()
		c.open[h] = struct{}{}
		c.mu.Unlock()
	}
	return h
}

// commitIfPaused commits the handle's writes if the last was before
// before. A handle busy writing is left for the next round.
func (h *handle) commitIfPaused(before time.Time) {
	if !h.mu.TryLock() {
		return
	}
	defer h.mu.Unlock()
	if !h.dirty || !h.lastWrite.Before(before) {
		return
	}
	// Not a save: the next flush or fsync waits for the clouds (ADR-0067).
	if err := h.f.CommitContext(vfs.WithCommitCause(context.Background(), "pause")); err != nil {
		h.n.c.Logger.Warn("fuse: committing a paused file failed; it is retried, and its next flush reports it", "share", h.n.share, "err", err)
		h.lastWrite = time.Now() // try again after another pause
		return
	}
	h.dirty = false
}

var (
	_ gofs.FileReader    = (*handle)(nil)
	_ gofs.FileWriter    = (*handle)(nil)
	_ gofs.FileFlusher   = (*handle)(nil)
	_ gofs.FileFsyncer   = (*handle)(nil)
	_ gofs.FileReleaser  = (*handle)(nil)
	_ gofs.FileGetattrer = (*handle)(nil)
)

// Read checks the caller may still use the share, as every request does.
func (h *handle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if _, _, err := h.n.resolve(ctx, read); err != 0 {
		return nil, err
	}
	n, err := h.f.ReadAtContext(ctx, dest, off)
	if n > 0 {
		h.n.c.cached(h.n.id)
		h.n.c.Observe.ShareBytes(h.n.share, h.n.c.Protocol, "out", int64(n))
	}
	if err != nil && n == 0 && !isEOF(err) {
		return nil, errno(err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

func (h *handle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if _, _, err := h.n.resolve(ctx, write); err != 0 {
		return 0, err
	}
	h.mu.Lock()
	n, err := h.f.WriteAtContext(ctx, data, off)
	if n > 0 {
		h.dirty, h.lastWrite = true, time.Now()
	}
	h.mu.Unlock()
	if n > 0 {
		h.n.c.cached(h.n.id) // the kernel keeps the pages it wrote
		h.n.c.Observe.ShareBytes(h.n.share, h.n.c.Protocol, "in", int64(n))
	}
	return uint32(n), errno(err)
}

// Flush comes with every close of a descriptor -- an SMB client's close --
// so it stores the file in the pool, as a close does. Both return once the
// writes are in the clouds, unless the volume has faster saves (ADR-0067):
// then fsync makes them durable on the node, and what it stores may wait a
// few seconds before it goes up (ADR-0035).
func (h *handle) Flush(ctx context.Context) syscall.Errno { return h.sync(ctx, "flush", false) }

func (h *handle) Fsync(ctx context.Context, flags uint32) syscall.Errno {
	return h.sync(ctx, "fsync", true)
}

// sync commits the handle's writes, letting what it stores wait or not;
// cause is for the counters.
func (h *handle) sync(ctx context.Context, cause string, wait bool) syscall.Errno {
	if !h.write {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ctx = vfs.WithCommitCause(ctx, cause)
	var err error
	if wait {
		err = h.f.SyncContext(ctx)
	} else {
		err = h.f.FlushContext(ctx)
	}
	if err != nil {
		return errno(err)
	}
	h.dirty = false
	return 0
}

// Release closes the handle, committing what is left, and releases the
// locks taken through it; the kernel does not pass on its errors, so Flush
// has already reported them.
func (h *handle) Release(ctx context.Context) syscall.Errno {
	h.n.c.mu.Lock()
	delete(h.n.c.open, h)
	h.n.c.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.f.CloseContext(context.WithoutCancel(ctx)); err != nil {
		h.n.c.Logger.Warn("fuse: committing a closed file failed", "share", h.n.share, "err", err)
	}
	h.unlockAll()
	return 0
}

// Getattr describes the file as the handle sees it, writes not yet
// committed included.
func (h *handle) Getattr(ctx context.Context, out *fuse.AttrOut) syscall.Errno {
	fi, err := h.f.Stat()
	if err != nil {
		return errno(err)
	}
	attr(h.n.shareID, vfs.Entry{Size: fi.Size(), ModTime: fi.ModTime(), ID: h.n.id}, &out.Attr)
	return 0
}

func isEOF(err error) bool { return errors.Is(err, io.EOF) }
