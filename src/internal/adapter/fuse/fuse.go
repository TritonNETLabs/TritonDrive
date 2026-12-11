//go:build linux

// Package fuse shows the shares as a local filesystem, for Samba to serve
// (ADR-0020): /<mount>/<share>/... with each share's folder below.
//
// Who is asking is the Unix user id of the calling process, which Samba
// sets to the SMB user it acts for. Every operation maps that id to a
// TritonDrive user (Users.SMBUser) and asks for the user's grants
// (Users.Grants) -- on every request, so a revoked share, a removed SMB
// password or a read-only grant takes effect at once, whatever the kernel
// or Samba cached. The control plane answers from memory until anything
// changes (ADR-0039). A caller without a user sees an empty directory.
//
// Nodes remember their share and inode id and find their path again on
// every request (vfs.Volume.PathIn, one read of the namespace), so a file
// renamed or moved by another protocol is still found, and one moved out of
// the share is not. A folder the mount lists is kept, for whoever listed it,
// until a change spoils it, and answers the lookups and extended attribute
// reads that follow (folders.go, ADR-0039).
//
// Entries show their owners and groups (ADR-0026), and every permission
// bit: the grants and ACLs decide, as the volume checks them for the user
// each request acts for, and Samba's own checks of modes must not get in
// their way. Samba reads and writes ACLs through an extended attribute the
// mount answers from the volume's ACLs (acl.go). Hard links are made here and counted (ADR-0025): a file's names in
// one share are one node, as the kernel expects of a hard link. Symbolic
// links and user.* extended attributes are stored (ADR-0024):
// Samba keeps DOS attributes, Windows streams and Mac metadata in the
// attributes, and follows links itself, never out of a share (wide links
// = no). Samba's byte-range locks reach the volume's lock manager, which
// holds other protocols to them, and other protocols' changes drop what
// the kernel cached of them at once (locks.go, ADR-0028), and are replayed
// through the mount, so Samba tells SMB clients watching a folder of them
// (replay.go, ADR-0030).
package fuse

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Users is what the filesystem asks about its callers.
type Users interface {
	// SMBUser returns the user a Unix user id acts for; adapter.ErrDenied
	// if none.
	SMBUser(ctx context.Context, uid int64) (string, error)
	// Grants lists the shares a user may access.
	Grants(ctx context.Context, user string) ([]adapter.Grant, error)
	// ShareGrant returns any share by name, read-only. Root callers -- Samba
	// resolving a share's path before it acts as the user -- may look
	// names up and read attributes with it, and nothing more.
	ShareGrant(ctx context.Context, share string) (adapter.Grant, error)
}

// Config configures a mount.
type Config struct {
	// Users identifies callers and their shares. Required.
	Users Users
	// Observe, if set, is told about share traffic, as protocol "smb".
	Observe adapter.Observer
	// Logger receives operational messages. Default slog.Default().
	Logger *slog.Logger
	// CacheFor is how long the kernel may keep names and attributes;
	// default one second.
	CacheFor time.Duration
	// Protocol labels the traffic; default "smb".
	Protocol string
	// CommitAfter is how long a file's writes may pause before they are
	// stored, while it stays open; default two seconds. Samba and SMB
	// clients keep files open long after their last write.
	CommitAfter time.Duration
	// Changes, if set, subscribes to the volumes' changes (vfs.FS.Watch):
	// those other protocols make drop what the kernel cached of them.
	// Without it, the kernel sees them after CacheFor.
	Changes func(func(vfs.Change)) (stop func())
	// DropWait bounds how long another protocol's change to a file's
	// content waits, before it is acknowledged, for the kernel to drop what
	// it cached of the file: a read through the mount right after then sees
	// it. Default 100ms; negative does not wait.
	DropWait time.Duration
}

// Mount is a mounted filesystem.
type Mount struct {
	srv     *fuse.Server
	dir     string
	c       *config
	stop    chan struct{}
	done    chan struct{}
	unwatch func()
}

// New mounts the shares at dir, which must exist. Other users' processes
// may use the mount (allow_other), so it must be mounted as root, with
// /dev/fuse and CAP_SYS_ADMIN.
func New(dir string, cfg Config) (*Mount, error) {
	if cfg.Users == nil {
		return nil, errors.New("fuse: no Users")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Observe == nil {
		cfg.Observe = adapter.NopObserver{}
	}
	if cfg.CacheFor <= 0 {
		cfg.CacheFor = time.Second
	}
	if cfg.Protocol == "" {
		cfg.Protocol = "smb"
	}
	if cfg.DropWait == 0 {
		cfg.DropWait = 100 * time.Millisecond
	}
	if cfg.CommitAfter <= 0 {
		cfg.CommitAfter = 2 * time.Second
	}
	c := &config{Config: cfg, dir: dir, open: map[*handle]struct{}{}}
	srv, err := gofs.Mount(dir, &root{c: c}, &gofs.Options{
		MountOptions: fuse.MountOptions{
			AllowOther:  true,
			DirectMount: true, // as root, without fusermount
			FsName:      "tritondrive",
			Name:        "tritondrive",
			MaxWrite:    1 << 20,
			// Samba's byte-range locks, as POSIX locks (ADR-0028).
			EnableLocks: true,
		},
		EntryTimeout: &cfg.CacheFor,
		AttrTimeout:  &cfg.CacheFor,
		// No NegativeTimeout: the kernel's answers are shared by every
		// caller, and a name one caller may not see must not stay missing
		// for the next -- Samba resolving a share as root, say.
	})
	if err != nil {
		return nil, fmt.Errorf("fuse: mount %s: %w", dir, err)
	}
	closeOnExec()
	m := &Mount{srv: srv, dir: dir, c: c, stop: make(chan struct{}), done: make(chan struct{}), unwatch: func() {}}
	if cfg.Changes != nil {
		// Watched first, so that no folder is kept unwatched.
		m.unwatch = c.watch(cfg.Changes)
		c.folders.on.Store(true)
	}
	go m.commitPaused()
	return m, nil
}

// closeOnExec marks this process's /dev/fuse descriptors close-on-exec.
// go-fuse opens the device without O_CLOEXEC, so every program started
// afterwards -- smbd -- would inherit it, and would keep the connection
// alive after this process ended, with nobody to answer it: every request
// on the mount would hang, and smbd with it.
func closeOnExec() {
	ents, _ := os.ReadDir("/proc/self/fd")
	for _, e := range ents {
		if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && target == "/dev/fuse" {
			if fd, err := strconv.Atoi(e.Name()); err == nil {
				syscall.CloseOnExec(fd)
			}
		}
	}
}

// Dir returns where the shares are mounted.
func (m *Mount) Dir() string { return m.dir }

// commitPaused stores the writes of open files that have paused for
// CommitAfter, so they reach the pool -- and the other protocols -- while
// Samba keeps the files open.
func (m *Mount) commitPaused() {
	defer close(m.done)
	t := time.NewTicker(max(m.c.CommitAfter/4, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
		}
		before := time.Now().Add(-m.c.CommitAfter)
		m.c.mu.Lock()
		var paused []*handle
		for h := range m.c.open {
			paused = append(paused, h)
		}
		m.c.mu.Unlock()
		for _, h := range paused {
			h.commitIfPaused(before)
		}
	}
}

// Close unmounts. While files are still open the mount is detached
// instead, and goes when the last of them closes.
func (m *Mount) Close() error {
	select {
	case <-m.stop:
	default:
		close(m.stop)
		<-m.done
		m.unwatch()
	}
	if err := m.srv.Unmount(); err != nil {
		if derr := syscall.Unmount(m.dir, syscall.MNT_DETACH); derr != nil {
			return fmt.Errorf("fuse: unmount %s: %w (detaching: %v)", m.dir, err, derr)
		}
		m.c.Logger.Warn("fuse: files were still open; the mount was detached", "dir", m.dir)
		return nil
	}
	m.srv.Wait()
	return nil
}

type config struct {
	Config
	dir string // where it is mounted

	mu   sync.Mutex
	open map[*handle]struct{} // files open for writing

	inodes  inodes   // the kernel's inodes, by volume entry
	shares  sync.Map // the shares the kernel was asked for, by name
	replays replays  // other protocols' changes, told through the mount
	folders folders  // folders as listed, for the requests that follow

	// pages holds the volume entries whose content the kernel may have
	// cached: the mount read or wrote some of it since its last drop. Only
	// another protocol's change to one of them waits for the drop.
	pages sync.Map // int64 -> struct{}
}

// cached records that the kernel may hold pages of entry id.
func (c *config) cached(id int64) { c.pages.Store(id, struct{}{}) }

// mayHold reports whether the kernel may hold pages of entry id.
func (c *config) mayHold(id int64) bool {
	_, ok := c.pages.Load(id)
	return ok
}

// caller returns the user making the request; "" if there is none.
func (c *config) caller(ctx context.Context) string {
	ca, ok := fuse.FromContext(ctx)
	if !ok || ca.Uid == 0 {
		return ""
	}
	name, err := c.Users.SMBUser(ctx, int64(ca.Uid))
	if err != nil {
		if errors.Is(err, adapter.ErrDenied) {
			c.Logger.Debug("fuse: a caller without a user", "uid", ca.Uid, "pid", ca.Pid)
		} else {
			c.Logger.Warn("fuse: looking up a caller failed", "uid", ca.Uid, "err", err)
		}
		return ""
	}
	return name
}

// grants returns the caller's grants.
func (c *config) grants(ctx context.Context) []adapter.Grant {
	user := c.caller(ctx)
	if user == "" {
		return nil
	}
	gs, err := c.Users.Grants(ctx, user)
	if err != nil {
		c.Logger.Warn("fuse: looking up grants failed", "user", user, "err", err)
		return nil
	}
	return adapter.Through(gs, c.Protocol)
}

// grant returns the caller's grant for a share, by name. With meta, a root
// caller gets a read-only grant to any share, for looking names up and
// reading attributes only.
func (c *config) grant(ctx context.Context, share string, meta bool) (adapter.Grant, syscall.Errno) {
	if meta && isRoot(ctx) {
		g, err := c.Users.ShareGrant(ctx, share)
		if err != nil {
			return adapter.Grant{}, syscall.EACCES
		}
		g.Writable, g.Actor.Protocol = false, c.Protocol
		return g, 0
	}
	for _, g := range c.grants(ctx) {
		if g.Share == share {
			return g, 0
		}
	}
	return adapter.Grant{}, syscall.EACCES
}

func isRoot(ctx context.Context) bool {
	ca, ok := fuse.FromContext(ctx)
	return ok && ca.Uid == 0
}

// fileType is an entry's type bits, for new inodes and listings.
func fileType(e vfs.Entry) uint32 {
	switch {
	case e.IsDir:
		return syscall.S_IFDIR
	case e.IsLink():
		return syscall.S_IFLNK
	}
	return syscall.S_IFREG
}

// ino numbers an inode of a share: two shares of one folder must not
// share inode numbers, or the kernel would think them one directory.
func ino(share, inode int64) uint64 { return uint64(share)<<40 | uint64(inode)&(1<<40-1) }

// attr fills out from an entry.
func attr(share int64, e vfs.Entry, out *fuse.Attr) {
	out.Ino = ino(share, e.ID)
	out.Size = uint64(e.Size)
	out.Blocks = (out.Size + 511) / 512
	out.Blksize = 1 << 20
	out.Nlink = uint32(max(e.Links, 1))
	out.Uid, out.Gid = ids(e)
	out.Mode = syscall.S_IFREG | 0o666
	switch {
	case e.IsDir:
		out.Mode, out.Size, out.Blocks = syscall.S_IFDIR|0o777, 0, 0
	case e.IsLink():
		out.Mode, out.Blocks = syscall.S_IFLNK|0o777, 0
	}
	t := e.ModTime
	out.SetTimes(&t, &t, &t)
}

// errno maps VFS errors to errno values.
func errno(err error) syscall.Errno {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, adapter.ErrDenied), errors.Is(err, fs.ErrPermission):
		return syscall.EACCES
	case errors.Is(err, vfs.ErrNotEmpty):
		return syscall.ENOTEMPTY
	case errors.Is(err, fs.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, fs.ErrExist):
		return syscall.EEXIST
	case errors.Is(err, vfs.ErrNotDir):
		return syscall.ENOTDIR
	case errors.Is(err, vfs.ErrIsDir):
		return syscall.EISDIR
	case errors.Is(err, vfs.ErrNoSpace):
		return syscall.ENOSPC
	case errors.Is(err, fs.ErrInvalid):
		return syscall.EINVAL
	case errors.Is(err, fs.ErrClosed):
		return syscall.EBADF
	case errors.Is(err, vfs.ErrSymlink), errors.Is(err, vfs.ErrLoop):
		return syscall.ELOOP
	case errors.Is(err, vfs.ErrNoAttr):
		return syscall.ENODATA
	case errors.Is(err, vfs.ErrAttrSpace):
		return syscall.ENOSPC
	case errors.Is(err, vfs.ErrAttrNotSupported):
		return syscall.EOPNOTSUPP
	}
	return syscall.EIO
}

// ---- The root: one directory per share the caller may use ------------------------

type root struct {
	gofs.Inode
	c *config
}

var (
	_ gofs.NodeGetattrer = (*root)(nil)
	_ gofs.NodeLookuper  = (*root)(nil)
	_ gofs.NodeReaddirer = (*root)(nil)
	_ gofs.NodeStatfser  = (*root)(nil)
)

func (r *root) Getattr(ctx context.Context, f gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode, out.Nlink, out.Ino = syscall.S_IFDIR|0o555, 1, 1
	return 0
}

func (r *root) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	g, err := r.c.grant(ctx, name, true)
	if err != 0 {
		return nil, syscall.ENOENT
	}
	e, serr := g.Volume.Stat(g.Context(ctx), g.Root)
	if serr != nil {
		return nil, errno(serr)
	}
	attr(g.ID, e, &out.Attr)
	r.c.shares.Store(g.Share, true)
	n := &node{c: r.c, share: g.Share, shareID: g.ID, id: e.ID}
	return r.c.inodes.add(e.ID, r.NewInode(ctx, n, gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: out.Attr.Ino})), 0
}

func (r *root) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	var list []fuse.DirEntry
	for _, g := range r.c.grants(ctx) {
		if strings.ContainsRune(g.Share, '/') {
			continue
		}
		list = append(list, fuse.DirEntry{Name: g.Share, Mode: syscall.S_IFDIR})
	}
	return gofs.NewListDirStream(list), 0
}

func (r *root) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	out.Bsize, out.Frsize, out.NameLen = 1<<20, 1<<20, 255
	return 0
}
