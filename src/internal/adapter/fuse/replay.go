//go:build linux

package fuse

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Other protocols' changes, told through the mount (ADR-0030).
//
// Explorer -- and any SMB client showing a folder -- asks Samba to tell it
// of changes to the folder, and Samba asks inotify, which the kernel tells
// only of changes made through it. So the mount replays another protocol's
// change through itself: the goroutine that drops the kernel's caches
// (watch), on a thread of its own, creates, renames, deletes or touches
// the name through the mount, in each share the kernel knows the folder
// in -- a folder someone watches the kernel knows -- and the mount answers
// that thread's calls on the name as if it made the change, doing nothing:
// the change is made already. The kernel then tells inotify, as of any
// change made through it. Whatever else the thread asks is answered as
// root's asking is, which may look but never change anything.
//
// A deletion replayed deletes the name in the kernel, as telling the
// kernel would (NotifyDelete) -- which tells inotify nothing -- and also
// where the kernel knows children of a deleted folder, which telling it
// cannot; when it cannot be replayed, the kernel is told.

// replays is the replay under way: what the mount answers its thread.
type replays struct {
	thread atomic.Int64 // the replaying thread's id

	mu      sync.Mutex
	answers map[replayed]answer
}

// replayed is a name a replay meets: in a share, a directory's entry; or,
// with no name, the inode itself, whose times a replay sets.
type replayed struct {
	share, dir int64
	name       string
}

// answer is what the mount says of a name during a replay: the entry a
// lookup finds, nil for none; and the entry made by creating it.
type answer struct {
	found, made *vfs.Entry
}

// replaying returns the replay's answer for a name of dir -- for the
// replaying thread's calls only.
func (c *config) replaying(ctx context.Context, dir *node, name string) (answer, bool) {
	ca, ok := fuse.FromContext(ctx)
	if !ok || int64(ca.Pid) != c.replays.thread.Load() {
		return answer{}, false
	}
	c.replays.mu.Lock()
	defer c.replays.mu.Unlock()
	a, ok := c.replays.answers[replayed{dir.shareID, dir.id, name}]
	return a, ok
}

// replayHandle is a file a replay created: nothing is read or written.
type replayHandle struct{}

// during runs a replay's call with the mount giving answers; false if it
// failed.
func (c *config) during(answers map[replayed]answer, call func() error) bool {
	c.replays.mu.Lock()
	c.replays.answers = answers
	c.replays.mu.Unlock()
	err := call()
	c.replays.mu.Lock()
	c.replays.answers = nil
	c.replays.mu.Unlock()
	if err != nil {
		c.Logger.Debug("fuse: replaying a change through the mount failed", "err", err)
	}
	return err == nil
}

// touches reports whether a change is to a file's content or attributes,
// told by setting its times.
func touches(ch vfs.Change) bool { return ch.Dir == 0 && ch.Inode != 0 }

// replay replays a change in each share the kernel shows it in.
func (c *config) replay(ch vfs.Change) {
	switch {
	case ch.OldDir != 0:
		c.replayRename(ch)
	case ch.Removed:
		var kids []*gofs.Inode
		if ch.Gone {
			kids = c.inodes.get(ch.Inode)
		}
		gone := vfs.Entry{ID: ch.Inode, Name: ch.Name, IsDir: ch.IsDir, Links: 1}
		for _, dir := range c.inodes.get(ch.Dir) {
			if !c.replayRemove(dir, ch.Name, gone) {
				c.forget(dir, ch.Name, kids)
			}
		}
	case ch.Dir != 0:
		for _, dir := range c.inodes.get(ch.Dir) {
			c.replayMade(dir, ch.Name)
		}
	case ch.Inode != 0:
		c.replayTouch(ch.Inode)
	}
}

// where finds a node in the mount now -- by its volume's names: the
// kernel's may be old -- and the share's grant, which may look only.
func (c *config) where(in *gofs.Inode) (n *node, g adapter.Grant, inVolume, inMount string, ok bool) {
	n, ok = in.Operations().(*node)
	if !ok {
		return nil, g, "", "", false
	}
	g, err := c.Users.ShareGrant(context.Background(), n.share)
	if err != nil || g.ID != n.shareID {
		return nil, g, "", "", false
	}
	p, err := g.Volume.PathIn(g.Context(context.Background()), n.id, g.Root)
	if err != nil {
		return nil, g, "", "", false
	}
	rel, ok := within(g.Root, p)
	if !ok {
		return nil, g, "", "", false
	}
	return n, g, p, filepath.Join(c.dir, n.share, rel), true
}

// within is p's path below root: "" for root itself.
func within(root, p string) (string, bool) {
	root = path.Clean("/" + root)
	switch {
	case p == root:
		return "", true
	case root == "/":
		return p, true
	case strings.HasPrefix(p, root+"/"):
		return p[len(root):], true
	}
	return "", false
}

// replayMade replays an entry appearing in dir: a file is created, a
// folder made, a link linked.
func (c *config) replayMade(dir *gofs.Inode, name string) {
	n, g, p, at, ok := c.where(dir)
	if !ok {
		return
	}
	e, err := g.Volume.Stat(g.Context(context.Background()), path.Join(p, name))
	if err != nil {
		return // gone since: that is told too
	}
	target := filepath.Join(at, name)
	c.during(map[replayed]answer{{n.shareID, n.id, name}: {made: &e}}, func() error {
		switch {
		case e.IsDir:
			return syscall.Mkdir(target, 0o755)
		case e.IsLink():
			return syscall.Symlink(".", target)
		}
		fd, err := syscall.Open(target, syscall.O_CREAT|syscall.O_RDONLY|syscall.O_CLOEXEC, 0o644)
		if err == nil {
			syscall.Close(fd)
		}
		return err
	})
}

// replayRemove replays a name going from dir; false if it could not.
func (c *config) replayRemove(dir *gofs.Inode, name string, gone vfs.Entry) bool {
	n, _, _, at, ok := c.where(dir)
	if !ok {
		return false
	}
	target := filepath.Join(at, name)
	return c.during(map[replayed]answer{{n.shareID, n.id, name}: {found: &gone}}, func() error {
		if gone.IsDir {
			return syscall.Rmdir(target)
		}
		return syscall.Unlink(target)
	})
}

// replayRename replays a rename in each share the kernel knows either
// folder in: as a rename where it knows both, else as the name going from
// the one or appearing in the other.
func (c *config) replayRename(ch vfs.Change) {
	olds, news := c.inodes.get(ch.OldDir), c.inodes.get(ch.Dir)
	for _, from := range olds {
		to := sameShare(from, news)
		if to == nil {
			if e, ok := c.entryOf(from, ch.Inode); !ok || !c.replayRemove(from, ch.OldName, e) {
				from.NotifyEntry(ch.OldName)
			}
			continue
		}
		fn, g, _, fromAt, ok := c.where(from)
		tn, _, p, toAt, ok2 := c.where(to)
		if !ok || !ok2 {
			continue
		}
		e, err := g.Volume.Stat(g.Context(context.Background()), path.Join(p, ch.Name))
		if err != nil || e.ID != ch.Inode {
			continue // changed since: that is told too
		}
		answers := map[replayed]answer{
			{fn.shareID, fn.id, ch.OldName}: {found: &e},
			{tn.shareID, tn.id, ch.Name}:    {},
		}
		c.during(answers, func() error {
			return syscall.Rename(filepath.Join(fromAt, ch.OldName), filepath.Join(toAt, ch.Name))
		})
	}
	for _, to := range news {
		if sameShare(to, olds) == nil {
			c.replayMade(to, ch.Name)
		}
	}
}

// entryOf is an inode's entry, wherever in the volume of in's share it
// is; ok false if gone.
func (c *config) entryOf(in *gofs.Inode, id int64) (vfs.Entry, bool) {
	_, g, _, _, ok := c.where(in)
	if !ok {
		return vfs.Entry{}, false
	}
	ps, err := g.Volume.PathsOf(g.Context(context.Background()), id)
	if err != nil {
		return vfs.Entry{}, false
	}
	e, err := g.Volume.Stat(g.Context(context.Background()), ps[0])
	return e, err == nil
}

// replayTouch replays a change to an entry's content or attributes by
// setting its times to what they are, under each of its names in a folder
// the kernel knows -- which a watched folder is: the kernel need not know
// the entry itself. The entry's names are found in the volume of each
// share the kernel was asked for.
func (c *config) replayTouch(id int64) {
	bg := context.Background()
	c.shares.Range(func(share, _ any) bool {
		g, err := c.Users.ShareGrant(bg, share.(string))
		if err != nil {
			return true
		}
		ps, err := g.Volume.PathsOf(g.Context(bg), id)
		if err != nil {
			return true // in another volume, or gone
		}
		for _, p := range ps {
			rel, ok := within(g.Root, p)
			if !ok || rel == "" {
				continue // outside the share, or its top
			}
			e, err := g.Volume.Stat(g.Context(bg), p)
			if err != nil || e.IsLink() {
				continue // a link's times would be its target's
			}
			dir, err := g.Volume.Stat(g.Context(bg), path.Dir(p))
			if err != nil || !slices.ContainsFunc(c.inodes.get(dir.ID), func(in *gofs.Inode) bool {
				n, ok := in.Operations().(*node)
				return ok && n.shareID == g.ID
			}) {
				continue
			}
			t := syscall.NsecToTimespec(e.ModTime.UnixNano())
			if e.ModTime.IsZero() {
				t = syscall.NsecToTimespec(time.Now().UnixNano())
			}
			at := filepath.Join(c.dir, g.Share, rel)
			c.during(map[replayed]answer{{g.ID, id, ""}: {found: &e}}, func() error {
				return syscall.UtimesNano(at, []syscall.Timespec{t, t})
			})
		}
		return true
	})
}
