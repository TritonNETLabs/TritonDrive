//go:build linux

package fuse

import (
	"context"
	"hash/fnv"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
)

// Volume snapshots over SMB (ADR-0021). The top of every share has a hidden
// directory, adapter.SnapshotDir, holding one directory per snapshot of the
// share's volume, named @GMT-YYYY.MM.DD-HH.MM.SS (UTC): the share's folder
// as that snapshot saw it. Samba's shadow_copy2 offers them to Windows as
// Previous Versions. They are read-only, and like everything else checked
// against the caller's grants on every request: anyone who may read the
// share may read its snapshots.
//
// Snapshot nodes take inode numbers go-fuse assigns (from 2^63 up), so they
// never meet the live files' numbers, which name the same inode ids.

// gmtFormat names a snapshot: Samba's default shadow:format.
const gmtFormat = "@GMT-2006.01.02-15.04.05"

// snapshotsByName names a volume's snapshots; of several taken in the same
// second, the newest has the name.
func snapshotsByName(ctx context.Context, v *vfs.Volume) (map[string]vfs.Snapshot, error) {
	list, err := v.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]vfs.Snapshot, len(list))
	for _, s := range list { // newest first
		name := s.Created.UTC().Format(gmtFormat)
		if _, ok := out[name]; !ok {
			out[name] = s
		}
	}
	return out, nil
}

// snapRoot is a share's hidden directory of snapshots.
type snapRoot struct {
	gofs.Inode
	c       *config
	share   string
	shareID int64
}

var (
	_ gofs.NodeGetattrer = (*snapRoot)(nil)
	_ gofs.NodeLookuper  = (*snapRoot)(nil)
	_ gofs.NodeOpendirer = (*snapRoot)(nil)
	_ gofs.NodeReaddirer = (*snapRoot)(nil)
)

// snapshots returns the share's grant (checked for w) and its volume's snapshots.
func (s *snapRoot) snapshots(ctx context.Context, w need) (adapter.Grant, map[string]vfs.Snapshot, syscall.Errno) {
	g, err := s.c.grant(ctx, s.share, w == meta)
	if err != 0 {
		return g, nil, err
	}
	if g.ID != s.shareID {
		return g, nil, syscall.ESTALE
	}
	snaps, serr := snapshotsByName(ctx, g.Volume)
	if serr != nil {
		return g, nil, errno(serr)
	}
	return g, snaps, 0
}

func readOnlyDir(out *fuse.Attr, t time.Time) {
	out.Mode, out.Nlink = syscall.S_IFDIR|0o555, 1
	out.SetTimes(&t, &t, &t)
}

func (s *snapRoot) Getattr(ctx context.Context, f gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if _, _, err := s.snapshots(ctx, meta); err != 0 {
		return err
	}
	readOnlyDir(&out.Attr, time.Now())
	return 0
}

func (s *snapRoot) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	g, snaps, err := s.snapshots(ctx, meta)
	if err != 0 {
		return nil, err
	}
	sn, ok := snaps[name]
	if !ok {
		return nil, syscall.ENOENT
	}
	view, verr := g.Volume.Snapshot(ctx, sn.ID)
	if verr != nil {
		return nil, errno(verr)
	}
	e, serr := view.Stat(ctx, g.Root) // the share's folder may be newer than the snapshot
	if serr != nil {
		return nil, errno(serr)
	}
	n := &snapNode{c: s.c, share: s.share, shareID: s.shareID, snap: sn.ID, id: e.ID}
	return n.child(ctx, s.EmbeddedInode(), e, out), 0
}

func (s *snapRoot) Opendir(ctx context.Context) syscall.Errno {
	_, _, err := s.snapshots(ctx, read)
	return err
}

// Readdir lists the snapshots that have the share's folder: a share made
// after a snapshot has nothing in it to show.
func (s *snapRoot) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	g, snaps, err := s.snapshots(ctx, read)
	if err != 0 {
		return nil, err
	}
	list := make([]fuse.DirEntry, 0, len(snaps))
	for name, sn := range snaps {
		view, verr := g.Volume.Snapshot(ctx, sn.ID)
		if verr != nil {
			continue // deleted meanwhile
		}
		if e, serr := view.Stat(ctx, g.Root); serr != nil || !e.IsDir {
			continue
		}
		list = append(list, fuse.DirEntry{Name: name, Mode: syscall.S_IFDIR, Ino: listIno(sn.ID, 0)})
	}
	slices.SortFunc(list, func(a, b fuse.DirEntry) int { return strings.Compare(b.Name, a.Name) }) // newest first
	return gofs.NewListDirStream(list), 0
}

// listIno numbers a snapshot entry in a directory listing, which needs a
// non-zero number but makes no inode: in the automatic range's lower half.
func listIno(snap, id int64) uint64 {
	h := fnv.New64a()
	var b [16]byte
	for i := range 8 {
		b[i], b[8+i] = byte(snap>>(8*i)), byte(id>>(8*i))
	}
	h.Write(b[:])
	return 1<<62 | h.Sum64()>>2
}

// snapNode is an entry of a share as one snapshot saw it.
type snapNode struct {
	gofs.Inode
	c       *config
	share   string
	shareID int64
	snap    int64 // the snapshot
	id      int64 // the inode's id in the snapshot's view
}

var (
	_ gofs.NodeGetattrer = (*snapNode)(nil)
	_ gofs.NodeSetattrer = (*snapNode)(nil)
	_ gofs.NodeLookuper  = (*snapNode)(nil)
	_ gofs.NodeOpendirer = (*snapNode)(nil)
	_ gofs.NodeReaddirer = (*snapNode)(nil)
	_ gofs.NodeOpener    = (*snapNode)(nil)
	_ gofs.NodeMkdirer   = (*snapNode)(nil)
	_ gofs.NodeCreater   = (*snapNode)(nil)
	_ gofs.NodeUnlinker  = (*snapNode)(nil)
	_ gofs.NodeRmdirer   = (*snapNode)(nil)
	_ gofs.NodeRenamer   = (*snapNode)(nil)
	_ gofs.NodeStatfser  = (*snapNode)(nil)
	_ gofs.NodeAccesser  = (*snapNode)(nil)
)

// resolve checks the caller may read the share, and returns the snapshot's
// view and the node's path in it.
func (n *snapNode) resolve(ctx context.Context, w need) (adapter.Grant, *vfs.Volume, string, syscall.Errno) {
	g, err := n.c.grant(ctx, n.share, w == meta)
	if err != 0 {
		return g, nil, "", err
	}
	if g.ID != n.shareID {
		return g, nil, "", syscall.ESTALE
	}
	view, verr := g.Volume.Snapshot(ctx, n.snap)
	if verr != nil {
		return g, nil, "", syscall.ESTALE // the snapshot was deleted
	}
	p, perr := view.PathOf(ctx, n.id)
	if perr != nil {
		return g, nil, "", syscall.ESTALE
	}
	root := path.Clean("/" + g.Root)
	if p != root && root != "/" && !strings.HasPrefix(p, root+"/") {
		return g, nil, "", syscall.ESTALE // the share's folder was elsewhere then
	}
	return g, view, p, 0
}

// snapAttr fills out from an entry of a snapshot: read-only, and with no
// inode number, which go-fuse fills in from the node.
func snapAttr(e vfs.Entry, out *fuse.Attr) {
	attr(0, e, out)
	out.Mode &^= 0o222
	out.Ino = 0
}

// child makes the inode for an entry below parent, numbered by go-fuse.
func (n *snapNode) child(ctx context.Context, parent *gofs.Inode, e vfs.Entry, out *fuse.EntryOut) *gofs.Inode {
	snapAttr(e, &out.Attr)
	mode := uint32(syscall.S_IFREG)
	if e.IsDir {
		mode = syscall.S_IFDIR
	}
	return parent.NewInode(ctx, n, gofs.StableAttr{Mode: mode})
}

func (n *snapNode) Getattr(ctx context.Context, f gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	_, view, p, err := n.resolve(ctx, meta)
	if err != 0 {
		return err
	}
	e, serr := view.Stat(ctx, p)
	if serr != nil {
		return errno(serr)
	}
	snapAttr(e, &out.Attr)
	return 0
}

func (n *snapNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	_, view, p, err := n.resolve(ctx, meta)
	if err != 0 {
		return nil, err
	}
	e, serr := view.Stat(ctx, path.Join(p, name))
	if serr != nil {
		return nil, errno(serr)
	}
	c := &snapNode{c: n.c, share: n.share, shareID: n.shareID, snap: n.snap, id: e.ID}
	return c.child(ctx, n.EmbeddedInode(), e, out), 0
}

func (n *snapNode) Opendir(ctx context.Context) syscall.Errno {
	_, _, _, err := n.resolve(ctx, read)
	return err
}

func (n *snapNode) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	_, view, p, err := n.resolve(ctx, read)
	if err != 0 {
		return nil, n.request("list", err)
	}
	list, lerr := view.List(ctx, p)
	if lerr != nil {
		return nil, n.request("list", errno(lerr))
	}
	out := make([]fuse.DirEntry, len(list))
	for i, e := range list {
		mode := uint32(syscall.S_IFREG)
		if e.IsDir {
			mode = syscall.S_IFDIR
		}
		out[i] = fuse.DirEntry{Name: e.Name, Mode: mode, Ino: listIno(n.snap, e.ID)}
	}
	n.request("list", 0)
	return gofs.NewListDirStream(out), 0
}

func (n *snapNode) request(op string, err syscall.Errno) syscall.Errno {
	return (&node{c: n.c, share: n.share}).request(op, err)
}

func (n *snapNode) Open(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	if writes(openFlags(flags)) {
		return nil, 0, n.request("open", syscall.EROFS)
	}
	_, view, p, err := n.resolve(ctx, read)
	if err != 0 {
		return nil, 0, n.request("open", err)
	}
	f, oerr := view.Open(ctx, p)
	if oerr != nil {
		return nil, 0, n.request("open", errno(oerr))
	}
	n.request("open", 0)
	return &snapHandle{n: n, f: f}, 0, 0
}

func (n *snapNode) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	g, _, _, err := n.resolve(ctx, meta)
	if err != 0 {
		return err
	}
	return statfs(ctx, g, out)
}

// Access answers access(2): reading needs a grant; nothing may write.
func (n *snapNode) Access(ctx context.Context, mask uint32) syscall.Errno {
	if mask&2 != 0 { // W_OK
		return syscall.EROFS
	}
	_, _, _, err := n.resolve(ctx, meta)
	return err
}

// Snapshots change nothing.

func (n *snapNode) Setattr(context.Context, gofs.FileHandle, *fuse.SetAttrIn, *fuse.AttrOut) syscall.Errno {
	return syscall.EROFS
}

func (n *snapNode) Mkdir(context.Context, string, uint32, *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	return nil, n.request("mkdir", syscall.EROFS)
}

func (n *snapNode) Create(context.Context, string, uint32, uint32, *fuse.EntryOut) (*gofs.Inode, gofs.FileHandle, uint32, syscall.Errno) {
	return nil, nil, 0, n.request("create", syscall.EROFS)
}

func (n *snapNode) Unlink(context.Context, string) syscall.Errno {
	return n.request("remove", syscall.EROFS)
}

func (n *snapNode) Rmdir(context.Context, string) syscall.Errno {
	return n.request("rmdir", syscall.EROFS)
}

func (n *snapNode) Rename(context.Context, string, gofs.InodeEmbedder, string, uint32) syscall.Errno {
	return n.request("rename", syscall.EROFS)
}

// snapHandle is a file of a snapshot, open for reading.
type snapHandle struct {
	n *snapNode
	f *vfs.File
}

var (
	_ gofs.FileReader   = (*snapHandle)(nil)
	_ gofs.FileReleaser = (*snapHandle)(nil)
)

// Read checks the caller may still read the share, as every request does.
func (h *snapHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if _, _, _, err := h.n.resolve(ctx, read); err != 0 {
		return nil, err
	}
	n, err := h.f.ReadAtContext(ctx, dest, off)
	if n > 0 {
		h.n.c.Observe.ShareBytes(h.n.share, h.n.c.Protocol, "out", int64(n))
	}
	if err != nil && n == 0 && !isEOF(err) {
		return nil, errno(err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

func (h *snapHandle) Release(context.Context) syscall.Errno {
	h.f.Close()
	return 0
}

// snapshotsDir makes the inode of a share's hidden snapshots directory.
func (n *node) snapshotsDir(ctx context.Context, out *fuse.EntryOut) *gofs.Inode {
	readOnlyDir(&out.Attr, time.Now())
	return n.NewInode(ctx, &snapRoot{c: n.c, share: n.share, shareID: n.shareID}, gofs.StableAttr{Mode: syscall.S_IFDIR})
}
