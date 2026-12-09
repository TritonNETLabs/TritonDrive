//go:build linux

package fuse

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Locks and caches across protocols (ADR-0028).
//
// Samba hands SMB clients' byte-range locks to the mount as POSIX locks
// (posix locking = yes). The mount takes them in the volume's lock
// manager, owned by the kernel's lock owner, so other protocols are held
// to them; and before its own reads and writes Samba asks the mount
// (Getlk) whether another protocol's lock is in the way. A handle's locks
// go when it is released: Samba takes open file description locks, and
// the kernel tells a FUSE filesystem nothing more when their file closes.
//
// Changes other protocols make reach the kernel at once: the mount drops
// what the kernel cached of the names, attributes and pages they touch
// (Config.Changes), so Samba never serves an old size, old content or a
// deleted name; and replays them through itself, so Samba tells SMB
// clients watching the folder (replay.go, ADR-0030). Its own changes the
// kernel saw happen; two shares of one folder still see each other's
// within CacheFor.

var (
	_ gofs.FileGetlker     = (*handle)(nil)
	_ gofs.FileSetlker     = (*handle)(nil)
	_ gofs.FileSetlkwer    = (*handle)(nil)
	_ gofs.FileGetlker     = (*snapHandle)(nil)
	_ gofs.FileSetlker     = (*snapHandle)(nil)
	_ gofs.FileSetlkwer    = (*snapHandle)(nil)
	_ gofs.NodeOnForgetter = (*node)(nil)
)

// lockRange is a FUSE lock's range as the volume's, both ends included.
func lockRange(lk *fuse.FileLock) (start, end int64, ok bool) {
	start, end = int64(min(lk.Start, vfs.MaxOffset)), int64(min(lk.End, vfs.MaxOffset))
	return start, end, end >= start
}

func lockKind(lk *fuse.FileLock) vfs.LockKind {
	if lk.Typ == syscall.F_WRLCK {
		return vfs.ExclusiveLock
	}
	return vfs.SharedLock
}

func (h *handle) owner(o uint64) vfs.LockOwner {
	return vfs.LockOwner{Protocol: h.n.c.Protocol, ID: o}
}

// Getlk reports a lock someone else holds that refuses I/O of the kind
// asked over the range: a read for F_RDLCK, a write for F_WRLCK.
func (h *handle) Getlk(ctx context.Context, owner uint64, lk *fuse.FileLock, flags uint32, out *fuse.FileLock) syscall.Errno {
	if _, _, err := h.n.resolve(ctx, read); err != 0 {
		return err
	}
	start, end, ok := lockRange(lk)
	if !ok {
		return syscall.EINVAL
	}
	*out = fuse.FileLock{Start: lk.Start, End: lk.End, Typ: syscall.F_UNLCK}
	held, found := h.vol.TestLock(h.n.id, vfs.Lock{Owner: h.owner(owner), Kind: lockKind(lk), Start: start, End: end})
	if found {
		out.Start, out.End, out.Typ = uint64(held.Start), uint64(held.End), syscall.F_WRLCK
		if held.Kind == vfs.SharedLock {
			out.Typ = syscall.F_RDLCK
		}
	}
	return 0
}

func (h *handle) Setlk(ctx context.Context, owner uint64, lk *fuse.FileLock, flags uint32) syscall.Errno {
	return h.setlk(ctx, owner, lk, false)
}

func (h *handle) Setlkw(ctx context.Context, owner uint64, lk *fuse.FileLock, flags uint32) syscall.Errno {
	return h.setlk(ctx, owner, lk, true)
}

func (h *handle) setlk(ctx context.Context, owner uint64, lk *fuse.FileLock, wait bool) syscall.Errno {
	start, end, ok := lockRange(lk)
	if !ok {
		return syscall.EINVAL
	}
	o := h.owner(owner)
	if lk.Typ == syscall.F_UNLCK {
		h.vol.Unlock(h.n.id, o, start, end)
		return 0
	}
	if _, _, err := h.n.resolve(ctx, read); err != 0 {
		return err
	}
	h.lockMu.Lock()
	if h.owners == nil {
		h.owners = map[uint64]bool{}
	}
	h.owners[owner] = true
	h.lockMu.Unlock()
	// Administrators see who holds it (ADR-0030).
	holder := h.n.c.caller(ctx)
	if holder != "" {
		holder += " over " + strings.ToUpper(h.n.c.Protocol)
	}
	err := h.vol.Lock(ctx, h.n.id, vfs.Lock{Owner: o, Holder: holder, Kind: lockKind(lk), Start: start, End: end}, wait)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, vfs.ErrLockConflict):
		return syscall.EAGAIN
	case errors.Is(err, vfs.ErrTooManyLocks):
		return syscall.ENOLCK
	case errors.Is(err, context.Canceled):
		return syscall.EINTR
	}
	return errno(err)
}

// unlockAll releases the locks taken through the handle.
func (h *handle) unlockAll() {
	h.lockMu.Lock()
	owners := h.owners
	h.owners = nil
	h.lockMu.Unlock()
	for o := range owners {
		h.vol.Unlock(h.n.id, h.owner(o), 0, vfs.MaxOffset)
	}
}

// A snapshot's files cannot change, so their locks keep nothing from
// anyone: they are granted, and Samba keeps them among SMB clients.

func (h *snapHandle) Getlk(ctx context.Context, owner uint64, lk *fuse.FileLock, flags uint32, out *fuse.FileLock) syscall.Errno {
	*out = fuse.FileLock{Start: lk.Start, End: lk.End, Typ: syscall.F_UNLCK}
	return 0
}

func (h *snapHandle) Setlk(context.Context, uint64, *fuse.FileLock, uint32) syscall.Errno { return 0 }

func (h *snapHandle) Setlkw(context.Context, uint64, *fuse.FileLock, uint32) syscall.Errno { return 0 }

// ---- The kernel's caches ------------------------------------------------------------

// inodes finds the kernel's inodes of a volume's entry: one per share that
// shows it.
type inodes struct {
	mu sync.Mutex
	m  map[int64][]*gofs.Inode
}

func (r *inodes) add(id int64, in *gofs.Inode) *gofs.Inode {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[int64][]*gofs.Inode{}
	}
	if !slices.Contains(r.m[id], in) {
		r.m[id] = append(r.m[id], in)
	}
	return in
}

func (r *inodes) remove(id int64, in *gofs.Inode) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := slices.DeleteFunc(r.m[id], func(x *gofs.Inode) bool { return x == in })
	if len(l) == 0 {
		delete(r.m, id)
	} else {
		r.m[id] = l
	}
}

func (r *inodes) get(id int64) []*gofs.Inode {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.m[id])
}

// OnForget forgets the node once the kernel has, and its pages with the
// last of the entry's nodes.
func (n *node) OnForget() {
	n.c.inodes.remove(n.id, n.EmbeddedInode())
	if len(n.c.inodes.get(n.id)) == 0 {
		n.c.pages.Delete(n.id)
	}
}

// changeQueue bounds the changes waiting to reach the kernel, and the
// batches of them waiting to be replayed. When either is full the rest are
// let go: the kernel's caches lapse within CacheFor, and inotify misses them.
const changeQueue = 4096

// queued is a change waiting to reach the kernel; done, if set, is closed
// once the kernel has dropped what it cached of it.
type queued struct {
	ch   vfs.Change
	done chan struct{}
}

// watch drops from the kernel's caches what other protocols' changes
// touch, one change after another on a goroutine of its own -- telling the
// kernel waits for requests on the same files to finish -- and hands them
// on to another, which replays them. A change to the content of a file the
// kernel may hold pages of -- the mount read or wrote it since its last
// drop -- waits, up to DropWait, until its drop is done, so a read through
// the mount right after it is acknowledged -- by Samba, for an SMB client
// -- sees it. Other changes do not wait: the kernel has nothing of them to
// serve stale, and a writer over another protocol is not held up. Nor does
// any change wait for replays, which go through the mount and take longer.
// It returns a function that stops it.
func (c *config) watch(changes func(func(vfs.Change)) func()) (stop func()) {
	q := make(chan queued, changeQueue)
	r := make(chan []vfs.Change, changeQueue)
	unsub := changes(func(ch vfs.Change) {
		c.folders.changed(ch) // the mount's own changes too
		if ch.Protocol == c.Protocol {
			return // the kernel saw it happen
		}
		it := queued{ch: ch}
		if ch.Content && c.DropWait > 0 && c.mayHold(ch.Inode) {
			it.done = make(chan struct{})
		}
		select {
		case q <- it:
		default:
			c.Logger.Debug("fuse: too many changes at once; the kernel's caches lapse instead", "inode", ch.Inode)
			return
		}
		if it.done != nil {
			t := time.NewTimer(c.DropWait)
			select {
			case <-it.done:
			case <-t.C:
			}
			t.Stop()
		}
	})
	quit := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			var batch []queued
			select {
			case it := <-q:
				batch = append(batch, it)
			case <-quit:
				return
			}
			for len(batch) < changeQueue && len(q) > 0 {
				batch = append(batch, <-q)
			}
			chs := make([]vfs.Change, len(batch))
			for i, it := range batch {
				if it.ch.Content {
					// Before the drop: a read after this marks the pages
					// again, and one before it loses them to the drop.
					c.pages.Delete(it.ch.Inode)
				}
				c.drop(it.ch)
				if it.done != nil {
					close(it.done)
				}
				chs[i] = it.ch
			}
			select {
			case r <- chs:
			default:
				c.Logger.Debug("fuse: too many changes to replay at once; inotify misses some", "changes", len(chs))
			}
		}
	}()
	go func() {
		defer wg.Done()
		// The mount knows the replay's calls by this thread (replay.go).
		runtime.LockOSThread()
		c.replays.thread.Store(int64(syscall.Gettid()))
		for {
			var chs []vfs.Change
			select {
			case chs = <-r:
			case <-quit:
				return
			}
			for len(chs) < changeQueue && len(r) > 0 {
				chs = append(chs, <-r...)
			}
			// A file changed many times is touched once, after the last.
			last := map[int64]int{}
			for i, ch := range chs {
				if touches(ch) {
					last[ch.Inode] = i
				}
			}
			for i, ch := range chs {
				if !touches(ch) || last[ch.Inode] == i {
					c.replay(ch)
				}
			}
		}
	}()
	return func() {
		unsub()
		close(quit)
		wg.Wait()
	}
}

// drop tells the kernel to forget what it cached of a change. A name gone
// is deleted in the kernel when the change is replayed (replay.go).
func (c *config) drop(ch vfs.Change) {
	if ch.Inode != 0 && !ch.Gone {
		off := int64(-1) // attributes only
		if ch.Content {
			off = 0 // and every page
		}
		for _, in := range c.inodes.get(ch.Inode) {
			in.NotifyContent(off, 0)
		}
	}
	if ch.OldDir != 0 {
		for _, dir := range c.inodes.get(ch.OldDir) {
			dir.NotifyEntry(ch.OldName)
		}
	}
	if ch.Dir == 0 || ch.Removed {
		return
	}
	for _, dir := range c.inodes.get(ch.Dir) {
		dir.NotifyEntry(ch.Name)
	}
}

// forget deletes a name in the kernel without replaying it: the entry,
// where the kernel knows it -- which fails for a directory it knows
// children of -- or else the name. Neither tells inotify.
func (c *config) forget(dir *gofs.Inode, name string, gone []*gofs.Inode) {
	if kid := sameShare(dir, gone); kid == nil || dir.NotifyDelete(name, kid) != 0 {
		dir.NotifyEntry(name)
	}
}

// sameShare returns the inode among kids in dir's share.
func sameShare(dir *gofs.Inode, kids []*gofs.Inode) *gofs.Inode {
	d, ok := dir.Operations().(*node)
	if !ok {
		return nil
	}
	for _, k := range kids {
		if kn, ok := k.Operations().(*node); ok && kn.shareID == d.shareID {
			return k
		}
	}
	return nil
}
