package nfs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"math"
	"net/netip"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv3"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// NFSv4.1 and 4.2 (ADR-0031). The nfsv4 fork serves the same shares on the
// same port as NFSv3, through fs4: the same handles, the same grants by
// client address, checked on every request, the same open files and
// gathered writes, and the same lock table. NFSv4 has no MOUNT: a client
// starts at a pseudo-root, a folder of the shares its network may use, and
// looks a share up by name; each share is a filesystem of its own.

// rootHandle is the pseudo-root's handle: a version of its own.
var rootHandle = nfsv4.FileHandle{0, 0, 0, 3}

// shareFSIDMajor is the fsid every share has, with its id as the minor:
// the pseudo-root's is zero.
const shareFSIDMajor = 0x5444 // "TD"

// fs4 is the NFSv4 server's filesystem.
type fs4 struct {
	h     *handler
	locks *locks4
	// delegate grants read delegations: changes are guarded (ADR-0043).
	delegate bool
}

var (
	_ nfsv4.FS       = (*fs4)(nil)
	_ nfsv4.Writer   = (*fs4)(nil)
	_ nfsv4.Locker   = (*fs4)(nil)
	_ nfsv4.Xattrer  = (*fs4)(nil)
	_ nfsv4.Accesser = (*fs4)(nil)
	_ nfsv4.StatFSer = (*fs4)(nil)
	_ nfsv4.Opener   = (*fs4)(nil)

	_ nfsv4.AttrOmitter = (*fs4)(nil)
	_ nfsv4.LockWatcher = (*fs4)(nil)
)

// clientAddr is the address a request came from.
func clientAddr(r *nfsv4.Request) (netip.Addr, bool) {
	if r.RemoteAddr == nil {
		return netip.Addr{}, false
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr.String())
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap(), true
}

// grants lists the shares r's client may use over NFS.
func (f *fs4) grants(r *nfsv4.Request) ([]adapter.Grant, error) {
	addr, ok := clientAddr(r)
	if !ok {
		return nil, adapter.ErrDenied
	}
	return f.h.grantsAt(r.Context(), addr)
}

// grant finds the share, by name or by id, r's client may use.
func (f *fs4) grant(r *nfsv4.Request, name string, id int64) (adapter.Grant, error) {
	addr, ok := clientAddr(r)
	if !ok {
		return adapter.Grant{}, adapter.ErrDenied
	}
	return f.h.grantAt(r.Context(), addr, name, id)
}

// share is a share's filesystem for a request: it acts as the network's
// user, and shows entries without an owner as the client's own (ADR-0026).
func (f *fs4) share(r *nfsv4.Request, g adapter.Grant) *shareFS {
	return &shareFS{h: f.h, ctx: withClient4(g.Context(r.Context()), r), g: g, cred: nfsv3.UnixCred{UID: r.Cred.UID, GID: r.Cred.GID}}
}

// target is what a handle names: a folder or file of a share, its
// snapshots folder, or an entry of one of its snapshots.
type target struct {
	sf  *shareFS
	rel string
}

// readOnly reports the target cannot be changed: its share is read-only
// for the client, or it is in a snapshot.
func (t target) readOnly() bool { return !t.sf.g.Writable || t.sf.folder || t.sf.snap != 0 }

// handles4 are the handles a COMPOUND resolved, for its later operations
// (nfsv4.Request.FSData): LOOKUP, OPEN, ACCESS and READ use the handle
// PUTFH put. Where each names, as shareFS.ids keeps it -- not attributes;
// dropped when the COMPOUND changes names (ADR-0039).
type handles4 map[string]target

// namesChanged drops the handles the COMPOUND resolved, which a change of
// names may have moved.
func namesChanged(r *nfsv4.Request) { r.FSData = nil }

// resolve finds what fh names, for a client that may still use its share:
// once a COMPOUND (handles4). A handle of a share the client may no longer
// use, or of something gone from it, is stale.
func (f *fs4) resolve(r *nfsv4.Request, fh nfsv4.FileHandle) (target, error) {
	hs, _ := r.FSData.(handles4)
	if t, ok := hs[string(fh)]; ok {
		return t, nil
	}
	t, err := f.find(r, fh)
	if err != nil {
		return t, err
	}
	if hs == nil {
		hs = handles4{}
		r.FSData = hs
	}
	hs[string(fh)] = t
	return t, nil
}

// find is resolve, without the COMPOUND's handles.
func (f *fs4) find(r *nfsv4.Request, fh nfsv4.FileHandle) (target, error) {
	hd, ok := decodeAnyHandle(fh)
	if !ok {
		return target{}, nfsv4.ErrBadHandle
	}
	g, err := f.grant(r, "", hd.share)
	if errors.Is(err, adapter.ErrDenied) {
		return target{}, nfsv4.ErrStale
	}
	if err != nil {
		return target{}, err
	}
	sf := f.share(r, g)
	switch {
	case hd.folder:
		sf.folder = true
		return target{sf: sf}, nil
	case hd.snap != 0:
		view, err := g.Volume.Snapshot(sf.ctx, hd.snap)
		if err != nil {
			return target{}, nfsv4.ErrStale // deleted
		}
		g.Volume, g.Writable = view, false
		sf = f.share(r, g)
		sf.snap = hd.snap
	}
	p, err := sf.g.Volume.PathIn(sf.ctx, hd.inode, g.Root)
	if err != nil {
		return target{}, nfsv4.ErrStale
	}
	rel := relIn(p, g.Root)
	sf.know(rel, hd.inode)
	return target{sf: sf, rel: rel}, nil
}

// OmittedAttrs implements nfsv4.AttrOmitter: GetAttr reads an entry's ACL
// only when asked.
func (f *fs4) OmittedAttrs() nfsv4.AttrMask {
	return nfsv4.MakeAttrMask(nfsv4.AttrACL, nfsv4.AttrDACL)
}

// relIn is the path p, inside the folder root, relative to it.
func relIn(p, root string) string {
	root = path.Clean("/" + root)
	switch {
	case p == root:
		return ""
	case root == "/":
		return p[1:]
	}
	return p[len(root)+1:]
}

// node is an entry as NFSv4 shows it.
type node struct {
	fh     nfsv4.FileHandle
	e      vfs.Entry
	id     uint64
	change uint64
}

// changeOf is an entry's change attribute: it changes whenever the entry
// does, its writes not yet stored included.
func changeOf(e vfs.Entry) uint64 {
	h := fnv.New64a()
	var b [24]byte
	for i, v := range []int64{e.ChangeTime.UnixNano(), e.ModTime.UnixNano(), e.Size} {
		for j := range 8 {
			b[8*i+j] = byte(v >> (8 * j))
		}
	}
	h.Write(b[:])
	return h.Sum64() | 1
}

// folderNode is the snapshots folder; its change follows the snapshots it
// holds.
func (f *fs4) folderNode(sf *shareFS) (node, error) {
	folders, err := sf.g.SnapshotFolders(sf.ctx)
	if err != nil {
		return node{}, err4(err)
	}
	h := fnv.New64a()
	for _, x := range folders {
		h.Write(strconv.AppendInt(nil, x.Snapshot.ID, 10))
		h.Write([]byte{0})
	}
	return node{fh: encodeSnapshotHandle(sf.g.ID, 0, 0), e: adapter.SnapshotsEntry(folders), id: fileid(-1, 0), change: h.Sum64() | 1}, nil
}

// entryNode is the node for an entry of sf.
func entryNode(sf *shareFS, e vfs.Entry) node {
	if sf.snap != 0 {
		e.Mode &^= 0o222 // a snapshot's: read-only (ADR-0029)
		return node{fh: encodeSnapshotHandle(sf.g.ID, sf.snap, e.ID), e: e, id: fileid(sf.snap, e.ID), change: changeOf(e)}
	}
	return node{fh: encodeHandle(sf.g.ID, e.ID), e: e, id: uint64(e.ID), change: changeOf(e)}
}

// stat describes a target.
func (f *fs4) stat(t target) (node, error) {
	if t.sf.folder {
		return f.folderNode(t.sf)
	}
	e, err := t.sf.stat(t.rel)
	if err != nil {
		return node{}, err4(err)
	}
	return entryNode(t.sf, e), nil
}

// child looks name up in the folder t, returning the child's node and
// target.
func (f *fs4) child(t target, name string) (node, target, error) {
	sf := t.sf
	if sf.folder {
		folder, ok := sf.snapshotFolder(name)
		if !ok {
			return node{}, target{}, nfsv4.ErrNoEnt
		}
		g := sf.g
		g.Volume, g.Writable = folder.View, false
		snap := &shareFS{h: sf.h, ctx: sf.ctx, g: g, cred: sf.cred, snap: folder.Snapshot.ID}
		e := folder.Entry
		return node{fh: encodeSnapshotHandle(sf.g.ID, folder.Snapshot.ID, e.ID), e: e, id: fileid(folder.Snapshot.ID, e.ID), change: changeOf(e)}, target{sf: snap}, nil
	}
	rel := path.Join(t.rel, name)
	if sf.virtual(rel) {
		folder := &shareFS{h: sf.h, ctx: sf.ctx, g: sf.g, cred: sf.cred, folder: true}
		n, err := f.folderNode(folder)
		return n, target{sf: folder}, err
	}
	e, err := sf.stat(rel)
	if err != nil {
		return node{}, target{}, err4(err)
	}
	return entryNode(sf, e), target{sf: sf, rel: rel}, nil
}

// attrs are a node's attributes. An entry without an owner or a group
// shows the client's own, as over NFSv3 (ADR-0026).
func attrs(sf *shareFS, n node) *nfsv4.Attrs {
	e := n.e
	a := &nfsv4.Attrs{
		Type:       nfsv4.TypeReg,
		Change:     n.change,
		Size:       uint64(max(e.Size, 0)),
		FileID:     n.id,
		Mode:       uint32(e.Mode.Perm()),
		NumLinks:   uint32(max(e.Links, 1)),
		UID:        sf.cred.UID,
		GID:        sf.cred.GID,
		ModTime:    e.ModTime,
		ChangeTime: e.ChangeTime,
		FSID:       &nfsv4.FSID{Major: shareFSIDMajor, Minor: uint64(sf.g.ID)},
	}
	switch {
	case e.IsDir:
		a.Type = nfsv4.TypeDir
	case e.IsLink():
		a.Type, a.Size = nfsv4.TypeSymlink, uint64(len(e.Target))
	}
	if e.Owner > 0 {
		a.UID = uint32(e.Owner)
	}
	if e.Group > 0 {
		a.GID = uint32(e.Group)
	}
	return a
}

// rootAttrs are the pseudo-root's: a read-only folder whose change follows
// the shares the client may use.
func (f *fs4) rootAttrs(r *nfsv4.Request) (*nfsv4.Attrs, error) {
	grants, err := f.grants(r)
	if err != nil && !errors.Is(err, adapter.ErrDenied) {
		return nil, err
	}
	h := fnv.New64a()
	for _, g := range grants {
		h.Write(strconv.AppendInt(nil, g.ID, 10))
		h.Write([]byte(g.Share))
		h.Write([]byte{0})
	}
	return &nfsv4.Attrs{Type: nfsv4.TypeDir, Change: h.Sum64() | 1, FileID: 1, Mode: 0o555, NumLinks: 2, UID: r.Cred.UID, GID: r.Cred.GID, FSID: &nfsv4.FSID{}}, nil
}

// ---- Reading -------------------------------------------------------------------------

// Root implements nfsv4.FS.
func (f *fs4) Root(*nfsv4.Request) (nfsv4.FileHandle, error) { return rootHandle, nil }

func isRoot(fh nfsv4.FileHandle) bool { return bytes.Equal(fh, rootHandle) }

// GetAttr implements nfsv4.FS.
func (f *fs4) GetAttr(r *nfsv4.Request, fh nfsv4.FileHandle, want nfsv4.AttrMask) (*nfsv4.Attrs, error) {
	if isRoot(fh) {
		return f.rootAttrs(r)
	}
	t, err := f.resolve(r, fh)
	if err != nil {
		return nil, err
	}
	n, err := f.stat(t)
	if err != nil {
		return nil, err
	}
	a := attrs(t.sf, n)
	if want.Has(nfsv4.AttrACL) || want.Has(nfsv4.AttrDACL) {
		if a.ACL, a.ACLFlags, err = f.aclOf(t, n.e); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// Lookup implements nfsv4.FS. In the pseudo-root, a name is a share the
// client may use; others are not there.
func (f *fs4) Lookup(r *nfsv4.Request, dir nfsv4.FileHandle, name string) (nfsv4.FileHandle, *nfsv4.Attrs, error) {
	if isRoot(dir) {
		g, err := f.grant(r, name, 0)
		if errors.Is(err, adapter.ErrDenied) {
			return nil, nil, nfsv4.ErrNoEnt
		}
		if err != nil {
			return nil, nil, err
		}
		sf := f.share(r, g)
		n, err := f.stat(target{sf: sf})
		if err != nil {
			return nil, nil, err
		}
		return n.fh, attrs(sf, n), nil
	}
	t, err := f.resolve(r, dir)
	if err != nil {
		return nil, nil, err
	}
	n, ct, err := f.child(t, name)
	if err != nil {
		return nil, nil, err
	}
	return n.fh, attrs(ct.sf, n), nil
}

// LookupParent implements nfsv4.FS: a share's folder's parent is the
// pseudo-root; a snapshot's, the snapshots folder; that folder's, the
// share's folder.
func (f *fs4) LookupParent(r *nfsv4.Request, dir nfsv4.FileHandle) (nfsv4.FileHandle, error) {
	t, err := f.resolve(r, dir)
	if err != nil {
		return nil, err
	}
	sf := t.sf
	switch {
	case sf.folder:
		live := &shareFS{h: sf.h, ctx: sf.ctx, g: sf.g, cred: sf.cred}
		n, err := f.stat(target{sf: live})
		return n.fh, err
	case sf.snap != 0 && t.rel == "":
		return encodeSnapshotHandle(sf.g.ID, 0, 0), nil
	case t.rel == "":
		return rootHandle, nil
	}
	parent := path.Dir(t.rel)
	if parent == "." {
		parent = ""
	}
	n, err := f.stat(target{sf: sf, rel: parent})
	return n.fh, err
}

// cookieOf places an entry in a listing: by its id, and among names of
// the same inode (hard links) by name, so a listing goes on where it left
// off whatever is added or removed meanwhile.
func cookieOf(id int64, k int) uint64 { return uint64(id)<<12 | uint64(min(k, 1<<12-1)) }

// ReadDir implements nfsv4.FS. Entries come in order of their ids, from
// the folder as it was on the listing's first page (fs4.listing).
func (f *fs4) ReadDir(r *nfsv4.Request, dir nfsv4.FileHandle, args nfsv4.ReadDirArgs, emit func(nfsv4.DirEntry) bool) (nfsv4.ReadDirResult, error) {
	wantACL := args.Want.Has(nfsv4.AttrACL) || args.Want.Has(nfsv4.AttrDACL)
	if isRoot(dir) {
		grants, err := f.grants(r)
		if err != nil && !errors.Is(err, adapter.ErrDenied) {
			return nfsv4.ReadDirResult{}, err
		}
		slices.SortFunc(grants, func(a, b adapter.Grant) int { return cmp.Compare(a.ID, b.ID) })
		for _, g := range grants {
			c := cookieOf(g.ID, 0)
			if c <= args.Cookie {
				continue
			}
			sf := f.share(r, g)
			n, err := f.stat(target{sf: sf})
			if err != nil {
				continue // its folder is gone
			}
			a := attrs(sf, n)
			if wantACL {
				if a.ACL, a.ACLFlags, err = f.aclOf(target{sf: sf}, n.e); err != nil {
					return nfsv4.ReadDirResult{}, err
				}
			}
			if !emit(nfsv4.DirEntry{Name: g.Share, Cookie: c, Handle: n.fh, Attrs: a}) {
				break
			}
		}
		return nfsv4.ReadDirResult{}, nil
	}
	t, err := f.resolve(r, dir)
	if err != nil {
		return nfsv4.ReadDirResult{}, err
	}
	sf := t.sf
	if sf.folder {
		return f.readSnapshots(sf, args, wantACL, emit)
	}
	list, err := f.listing(sf, t.rel, args.Cookie)
	if err != nil {
		return nfsv4.ReadDirResult{}, err
	}
	start := sort.Search(len(list), func(i int) bool { return list[i].cookie > args.Cookie })
	for _, x := range list[start:] {
		n := entryNode(sf, x.e)
		a := attrs(sf, n)
		if wantACL {
			if a.ACL, a.ACLFlags, err = f.aclOf(target{sf: sf, rel: path.Join(t.rel, x.e.Name)}, n.e); err != nil {
				return nfsv4.ReadDirResult{}, err
			}
		}
		if !emit(nfsv4.DirEntry{Name: x.e.Name, Cookie: x.cookie, Handle: n.fh, Attrs: a}) {
			break
		}
	}
	return nfsv4.ReadDirResult{}, nil
}

// listing is the folder rel of sf in cookie order. It is read on a
// listing's first page, and kept while the client pages through it
// (ADR-0039), so a client sees the folder as it was on the first page;
// a listing no longer kept is read again. Cookies are the entries' ids,
// so a page goes on where the last left off either way.
func (f *fs4) listing(sf *shareFS, rel string, cookie uint64) ([]entry4, error) {
	owner := listerOf(sf)
	if cookie != 0 {
		if k := f.h.listings.find(owner, rel, true, 0); k != nil {
			return k.entries, nil
		}
	}
	d, err := sf.stat(rel)
	if err != nil {
		return nil, err4(err)
	}
	if !d.IsDir {
		return nil, nfsv4.ErrNotDir
	}
	list, err := sf.g.Volume.List(sf.ctx, sf.g.Path(rel))
	if err != nil {
		return nil, err4(err)
	}
	slices.SortFunc(list, func(a, b vfs.Entry) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), strings.Compare(a.Name, b.Name))
	})
	entries := make([]entry4, len(list))
	k := 0
	for i, e := range list {
		if i > 0 && list[i-1].ID == e.ID {
			k++
		} else {
			k = 0
		}
		entries[i] = entry4{cookie: cookieOf(e.ID, k), e: e}
	}
	f.h.listings.keep(&listing{owner: owner, path: rel, v4: true, entries: entries})
	return entries, nil
}

// readSnapshots lists a share's snapshots folder: a folder for each
// snapshot, in order of their ids.
func (f *fs4) readSnapshots(sf *shareFS, args nfsv4.ReadDirArgs, wantACL bool, emit func(nfsv4.DirEntry) bool) (nfsv4.ReadDirResult, error) {
	folders, err := sf.g.SnapshotFolders(sf.ctx)
	if err != nil {
		return nfsv4.ReadDirResult{}, err4(err)
	}
	slices.SortFunc(folders, func(a, b adapter.SnapshotFolder) int { return cmp.Compare(a.Snapshot.ID, b.Snapshot.ID) })
	for _, x := range folders {
		c := cookieOf(x.Snapshot.ID, 0)
		if c <= args.Cookie {
			continue
		}
		g := sf.g
		g.Volume, g.Writable = x.View, false
		snap := &shareFS{h: sf.h, ctx: sf.ctx, g: g, cred: sf.cred, snap: x.Snapshot.ID}
		e := x.Entry
		n := node{fh: encodeSnapshotHandle(sf.g.ID, x.Snapshot.ID, e.ID), e: e, id: fileid(x.Snapshot.ID, e.ID), change: changeOf(e)}
		a := attrs(snap, n)
		if wantACL {
			if a.ACL, a.ACLFlags, err = f.aclOf(target{sf: snap}, e); err != nil {
				return nfsv4.ReadDirResult{}, err
			}
		}
		if !emit(nfsv4.DirEntry{Name: e.Name, Cookie: c, Handle: n.fh, Attrs: a}) {
			break
		}
	}
	return nfsv4.ReadDirResult{}, nil
}

// Read implements nfsv4.FS, through the file kept open between requests.
func (f *fs4) Read(r *nfsv4.Request, fh nfsv4.FileHandle, off uint64, p []byte) (int, bool, error) {
	if isRoot(fh) {
		return 0, false, nfsv4.ErrIsDir
	}
	t, err := f.resolve(r, fh)
	if err != nil {
		return 0, false, err
	}
	sf := t.sf
	if sf.folder {
		return 0, false, nfsv4.ErrIsDir
	}
	e, err := sf.stat(t.rel)
	switch {
	case err != nil:
		return 0, false, err4(err)
	case e.IsDir:
		return 0, false, nfsv4.ErrIsDir
	case e.IsLink():
		return 0, false, nfsv4.ErrInval
	case off >= uint64(max(e.Size, 0)):
		return 0, true, nil
	}
	of, err := f.h.open(sf, t.rel, e, false)
	if err != nil {
		return 0, false, err4(err)
	}
	n, err := of.f.ReadAtContext(sf.ctx, p, int64(off))
	size := of.f.Size()
	of.mu.Unlock()
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if n > 0 {
		f.h.cfg.Observe.ShareBytes(sf.g.Share, "nfs", "out", int64(n))
	}
	f.h.cfg.Observe.ShareRequest(sf.g.Share, "nfs", "read", adapter.OutcomeOf(err))
	return n, int64(off)+int64(n) >= size, err4(err)
}

// ReadLink implements nfsv4.FS.
func (f *fs4) ReadLink(r *nfsv4.Request, fh nfsv4.FileHandle) (string, error) {
	if isRoot(fh) {
		return "", nfsv4.ErrIsDir
	}
	t, err := f.resolve(r, fh)
	if err != nil {
		return "", err
	}
	if t.sf.folder {
		return "", nfsv4.ErrIsDir
	}
	e, err := t.sf.stat(t.rel)
	switch {
	case err != nil:
		return "", err4(err)
	case e.IsDir:
		return "", nfsv4.ErrIsDir
	case !e.IsLink():
		return "", nfsv4.ErrInval
	}
	return e.Target, nil
}

// Access implements nfsv4.Accesser: what the clients' user may do, from
// the entry's ACL (ADR-0026), on a share and in a place they may change.
// Looking names up is never refused, as passing through folders is not.
func (f *fs4) Access(r *nfsv4.Request, fh nfsv4.FileHandle, _ *nfsv4.Attrs, requested uint32) (uint32, error) {
	const (
		read, lookup, modify, extend, del, exec = nfsv4.AccessRead, nfsv4.AccessLookup, nfsv4.AccessModify, nfsv4.AccessExtend, nfsv4.AccessDelete, nfsv4.AccessExecute
		xaRead, xaWrite, xaList                 = nfsv4.AccessXattrRead, nfsv4.AccessXattrWrite, nfsv4.AccessXattrList
	)
	if isRoot(fh) {
		return requested & (read | lookup | exec), nil
	}
	t, err := f.resolve(r, fh)
	if err != nil {
		return 0, err
	}
	sf := t.sf
	if sf.folder {
		return requested & (read | lookup | exec | xaRead | xaList), nil
	}
	e, err := sf.find(t.rel)
	if err != nil {
		return 0, err4(err)
	}
	m, err := sf.g.Volume.AccessID(sf.ctx, e.ID)
	if err != nil {
		return 0, err4(err)
	}
	has := func(want acl.Mask) bool { return m&want == want }
	allowed := lookup
	if has(acl.ReadData) {
		allowed |= read
	}
	if has(acl.ReadNamedAttrs) {
		allowed |= xaRead | xaList
	}
	if has(acl.WriteNamedAttrs) {
		allowed |= xaWrite
	}
	if e.IsDir {
		allowed |= exec // meaningless for a folder; clients ask
		if has(acl.AddFile) || has(acl.AddSubdirectory) {
			allowed |= modify | extend
		}
		if has(acl.DeleteChild) {
			allowed |= del
		}
	} else {
		if has(acl.WriteData) {
			allowed |= modify | extend
		} else if has(acl.AppendData) {
			allowed |= extend
		}
		if has(acl.Execute) {
			allowed |= exec
		}
	}
	if t.readOnly() {
		allowed &^= modify | extend | del | xaWrite
	}
	return requested & allowed, nil
}

// StatFS implements nfsv4.StatFSer: the volume's space.
func (f *fs4) StatFS(r *nfsv4.Request, fh nfsv4.FileHandle) (*nfsv4.FSStat, error) {
	if isRoot(fh) {
		return &nfsv4.FSStat{}, nil
	}
	t, err := f.resolve(r, fh)
	if err != nil {
		return nil, err
	}
	info, err := t.sf.g.Volume.Info(t.sf.ctx)
	if err != nil {
		return nil, err4(err)
	}
	free := info.Free
	if free < 0 {
		free = 1 << 50
	}
	return &nfsv4.FSStat{SpaceTotal: uint64(info.Used + free), SpaceFree: uint64(free), SpaceAvail: uint64(free), FilesTotal: 1 << 40, FilesFree: 1 << 40, FilesAvail: 1 << 40}, nil
}

// Open implements nfsv4.Opener: a file is opened for writing only on a
// share the client may change, and only where its ACL lets the clients'
// user read or write it (ADR-0026).
func (f *fs4) Open(r *nfsv4.Request, fh nfsv4.FileHandle, _ *nfsv4.Attrs, access uint32) error {
	t, err := f.resolve(r, fh)
	if err != nil {
		return err
	}
	write := access&2 != 0
	if write && t.readOnly() {
		return nfsv4.ErrROFS
	}
	sf := t.sf
	e, err := sf.stat(t.rel)
	if err != nil || !e.HasACL {
		return err4(err)
	}
	m, err := sf.g.Volume.AccessID(sf.ctx, e.ID)
	if err != nil {
		return err4(err)
	}
	var want acl.Mask
	if access&1 != 0 {
		want |= acl.ReadData
	}
	if write {
		want |= acl.WriteData
	}
	if m&want != want {
		return nfsv4.ErrAccess
	}
	return nil
}

// Close implements nfsv4.Opener: open files are the handler's, closed when
// idle.
func (f *fs4) Close(nfsv4.FileHandle) {}

// ---- Changing ------------------------------------------------------------------------

// writable resolves fh for a change.
func (f *fs4) writable(r *nfsv4.Request, fh nfsv4.FileHandle) (target, error) {
	if isRoot(fh) {
		return target{}, nfsv4.ErrROFS
	}
	t, err := f.resolve(r, fh)
	if err == nil && t.readOnly() {
		err = nfsv4.ErrROFS
	}
	return t, err
}

// Create implements nfsv4.Writer: folders and symbolic links.
func (f *fs4) Create(r *nfsv4.Request, dir nfsv4.FileHandle, name string, typ nfsv4.FileType, linkTarget string, sa *nfsv4.SetAttrs) (nfsv4.FileHandle, nfsv4.AttrMask, error) {
	defer namesChanged(r)
	t, err := f.writable(r, dir)
	if err != nil {
		return nil, nfsv4.AttrMask{}, err
	}
	sf, rel := t.sf, path.Join(t.rel, name)
	if err := sf.writableAt(rel); err != nil {
		return nil, nfsv4.AttrMask{}, err4(err)
	}
	var set nfsv4.AttrMask
	rest := *sa
	rest.Set.Clear(nfsv4.AttrMode)
	switch typ {
	case nfsv4.TypeDir:
		perm := fs.FileMode(0o755)
		if sa.Set.Has(nfsv4.AttrMode) {
			perm = fs.FileMode(sa.Mode) & fs.ModePerm
			set.Set(nfsv4.AttrMode)
		}
		err = sf.g.Volume.Mkdir(sf.ctx, sf.g.Path(rel), perm)
	case nfsv4.TypeSymlink:
		err = sf.g.Volume.Symlink(sf.ctx, linkTarget, sf.g.Path(rel))
	default:
		return nil, set, nfsv4.ErrBadType
	}
	if err != nil {
		return nil, set, err4(err)
	}
	more, err := f.setAttrs(sf, rel, &rest)
	set = set.Or(more)
	e, serr := sf.stat(rel)
	if serr != nil {
		return nil, set, err4(serr)
	}
	return entryNode(sf, e).fh, set, err
}

// CreateFile implements nfsv4.Writer.
func (f *fs4) CreateFile(r *nfsv4.Request, dir nfsv4.FileHandle, name string, exclusive bool, sa *nfsv4.SetAttrs) (nfsv4.FileHandle, bool, nfsv4.AttrMask, error) {
	defer namesChanged(r)
	var set nfsv4.AttrMask
	t, err := f.writable(r, dir)
	if err != nil {
		return nil, false, set, err
	}
	sf, rel := t.sf, path.Join(t.rel, name)
	if err := sf.writableAt(rel); err != nil {
		return nil, false, set, err4(err)
	}
	existing := func() (nfsv4.FileHandle, bool, nfsv4.AttrMask, error) {
		e, err := sf.stat(rel)
		if err != nil {
			return nil, false, set, err4(err)
		}
		if e.IsDir {
			return nil, false, set, nfsv4.ErrIsDir
		}
		return entryNode(sf, e).fh, false, set, nil
	}
	if !exclusive {
		if _, err := sf.find(rel); err == nil {
			return existing()
		}
	}
	perm := fs.FileMode(0o644)
	if sa.Set.Has(nfsv4.AttrMode) {
		perm = fs.FileMode(sa.Mode) & fs.ModePerm
		set.Set(nfsv4.AttrMode)
	}
	file, err := sf.g.Volume.OpenFile(sf.ctx, sf.g.Path(rel), os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
	if errors.Is(err, fs.ErrExist) && !exclusive {
		return existing()
	}
	if err != nil {
		return nil, false, nfsv4.AttrMask{}, err4(err)
	}
	if err := file.CloseContext(sf.ctx); err != nil {
		return nil, false, nfsv4.AttrMask{}, err4(err)
	}
	rest := *sa
	rest.Set.Clear(nfsv4.AttrMode)
	if rest.Size == 0 {
		rest.Set.Clear(nfsv4.AttrSize) // it is empty
		if sa.Set.Has(nfsv4.AttrSize) {
			set.Set(nfsv4.AttrSize)
		}
	}
	more, err := f.setAttrs(sf, rel, &rest)
	set = set.Or(more)
	e, serr := sf.stat(rel)
	if serr != nil {
		return nil, true, set, err4(serr)
	}
	f.h.cfg.Observe.ShareRequest(sf.g.Share, "nfs", "create", adapter.OutcomeOf(err))
	return entryNode(sf, e).fh, true, set, err
}

// Remove implements nfsv4.Writer.
func (f *fs4) Remove(r *nfsv4.Request, dir nfsv4.FileHandle, name string) error {
	defer namesChanged(r)
	t, err := f.writable(r, dir)
	if err != nil {
		return err
	}
	err = t.sf.Remove(path.Join(t.rel, name))
	f.h.cfg.Observe.ShareRequest(t.sf.g.Share, "nfs", "remove", adapter.OutcomeOf(err))
	return err4(err)
}

// Rename implements nfsv4.Writer: within a share, and not in or out of its
// snapshots.
func (f *fs4) Rename(r *nfsv4.Request, fromDir nfsv4.FileHandle, from string, toDir nfsv4.FileHandle, to string) error {
	defer namesChanged(r)
	src, err := f.writable(r, fromDir)
	if err != nil {
		return err
	}
	dst, err := f.writable(r, toDir)
	if err != nil {
		return err
	}
	if !src.sf.SameFS(dst.sf) {
		return nfsv4.ErrXDev
	}
	err = src.sf.Rename(path.Join(src.rel, from), path.Join(dst.rel, to))
	f.h.cfg.Observe.ShareRequest(src.sf.g.Share, "nfs", "rename", adapter.OutcomeOf(err))
	return err4(err)
}

// Link implements nfsv4.Writer: another name, in the same share (ADR-0025).
func (f *fs4) Link(r *nfsv4.Request, fh, dir nfsv4.FileHandle, name string) error {
	defer namesChanged(r)
	file, err := f.writable(r, fh)
	if err != nil {
		return err
	}
	d, err := f.writable(r, dir)
	if err != nil {
		return err
	}
	if !file.sf.SameFS(d.sf) {
		return nfsv4.ErrXDev
	}
	return err4(d.sf.Link(file.rel, path.Join(d.rel, name)))
}

// SetAttr implements nfsv4.Writer.
func (f *fs4) SetAttr(r *nfsv4.Request, fh nfsv4.FileHandle, sa *nfsv4.SetAttrs) (nfsv4.AttrMask, error) {
	t, err := f.writable(r, fh)
	if err != nil {
		return nfsv4.AttrMask{}, err
	}
	set, err := f.setAttrs(t.sf, t.rel, sa)
	f.h.cfg.Observe.ShareRequest(t.sf.g.Share, "nfs", "setattr", adapter.OutcomeOf(err))
	return set, err
}

// setAttrs sets sa on rel, and says what it set: the size first, then the
// mode, the owner and group, the ACL and the times. Only the modification
// time is kept; setting the access time does nothing, as over NFSv3.
func (f *fs4) setAttrs(sf *shareFS, rel string, sa *nfsv4.SetAttrs) (nfsv4.AttrMask, error) {
	var set nfsv4.AttrMask
	p := sf.g.Path(rel)
	if sa.Set.Has(nfsv4.AttrSize) {
		e, err := sf.stat(rel)
		switch {
		case err != nil:
			return set, err4(err)
		case e.IsDir:
			return set, nfsv4.ErrIsDir
		case e.IsLink():
			return set, nfsv4.ErrInval
		case sa.Size > math.MaxInt64:
			return set, nfsv4.ErrFBig
		}
		// Writes not yet stored go first, so they cannot undo it.
		if err := sf.release(rel, false); err != nil {
			return set, err4(err)
		}
		if err := sf.g.Volume.Truncate(sf.ctx, p, int64(sa.Size)); err != nil {
			return set, err4(err)
		}
		set.Set(nfsv4.AttrSize)
	}
	if sa.Set.Has(nfsv4.AttrMode) {
		if err := sf.Chmod(rel, fs.FileMode(sa.Mode)&fs.ModePerm); err != nil {
			return set, err4(err)
		}
		set.Set(nfsv4.AttrMode)
	}
	if sa.Set.Has(nfsv4.AttrOwner) || sa.Set.Has(nfsv4.AttrOwnerGroup) {
		uid, gid := -1, -1
		var err error
		if sa.Set.Has(nfsv4.AttrOwner) {
			if uid, err = parseID(sa.Owner); err != nil {
				return set, err
			}
		}
		if sa.Set.Has(nfsv4.AttrOwnerGroup) {
			if gid, err = parseID(sa.Group); err != nil {
				return set, err
			}
		}
		if err := sf.Lchown(rel, uid, gid); err != nil {
			return set, err4(err)
		}
		set = set.Or(sa.Set.And(nfsv4.MakeAttrMask(nfsv4.AttrOwner, nfsv4.AttrOwnerGroup)))
	}
	if sa.Set.Has(nfsv4.AttrACL) || sa.Set.Has(nfsv4.AttrDACL) {
		a, err := aclFrom(sa.ACL, sa.ACLFlags)
		if err != nil {
			return set, err
		}
		if err := sf.g.Volume.SetACL(sf.ctx, p, a); err != nil {
			return set, err4(err)
		}
		set = set.Or(sa.Set.And(nfsv4.MakeAttrMask(nfsv4.AttrACL, nfsv4.AttrDACL)))
	}
	if sa.Set.Has(nfsv4.AttrTimeModifySet) {
		mtime := sa.ModTime
		if mtime.IsZero() {
			mtime = time.Now()
		}
		if err := sf.Chtimes(rel, time.Time{}, mtime); err != nil {
			return set, err4(err)
		}
		set.Set(nfsv4.AttrTimeModifySet)
	}
	if sa.Set.Has(nfsv4.AttrTimeAccessSet) {
		set.Set(nfsv4.AttrTimeAccessSet)
	}
	return set, nil
}

// parseID reads an owner or group a client sets: a user's or group's id,
// as Linux sends them with AUTH_SYS.
func parseID(s string) (int, error) {
	id, err := strconv.ParseUint(s, 10, 31)
	if err != nil {
		return 0, nfsv4.ErrBadOwner
	}
	return int(id), nil
}

// Write implements nfsv4.Writer, gathering unstable writes in the file kept
// open until COMMIT (ADR-0020).
func (f *fs4) Write(r *nfsv4.Request, fh nfsv4.FileHandle, off uint64, p []byte, stable bool) (int, bool, error) {
	t, err := f.writable(r, fh)
	if err != nil {
		return 0, false, err
	}
	if off > uint64(math.MaxInt64-len(p)) {
		return 0, false, nfsv4.ErrFBig
	}
	sf := t.sf
	n, committed, err := f.h.writeAt(sf.ctx, sf, t.rel, p, int64(off), stable)
	if n > 0 {
		f.h.cfg.Observe.ShareBytes(sf.g.Share, "nfs", "in", int64(n))
	}
	f.h.cfg.Observe.ShareRequest(sf.g.Share, "nfs", "write", adapter.OutcomeOf(err))
	return n, committed, err4(err)
}

// Commit implements nfsv4.Writer.
func (f *fs4) Commit(r *nfsv4.Request, fh nfsv4.FileHandle) error {
	t, err := f.resolve(r, fh)
	if err != nil {
		return err
	}
	err = f.h.commit(t.sf.ctx, t.sf, t.rel)
	f.h.cfg.Observe.ShareRequest(t.sf.g.Share, "nfs", "commit", adapter.OutcomeOf(err))
	return err4(err)
}

// ---- Extended attributes ----------------------------------------------------------------

// Clients name a "user." attribute without the namespace (RFC 8276).
func xattrName(name string) string { return vfs.XattrPrefix + name }

// GetXattr implements nfsv4.Xattrer.
func (f *fs4) GetXattr(r *nfsv4.Request, fh nfsv4.FileHandle, name string) ([]byte, error) {
	t, err := f.xattrTarget(r, fh)
	if err != nil {
		return nil, err
	}
	v, err := t.sf.g.Volume.GetXattr(t.sf.ctx, t.sf.g.Path(t.rel), xattrName(name))
	return v, err4(err)
}

// ListXattrs implements nfsv4.Xattrer.
func (f *fs4) ListXattrs(r *nfsv4.Request, fh nfsv4.FileHandle) ([]string, error) {
	if isRoot(fh) {
		return nil, nil
	}
	t, err := f.resolve(r, fh)
	if err != nil {
		return nil, err
	}
	if t.sf.folder {
		return nil, nil
	}
	names, err := t.sf.g.Volume.ListXattrs(t.sf.ctx, t.sf.g.Path(t.rel))
	if err != nil {
		return nil, err4(err)
	}
	out := names[:0]
	for _, n := range names {
		if s, ok := strings.CutPrefix(n, vfs.XattrPrefix); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// SetXattr implements nfsv4.Xattrer.
func (f *fs4) SetXattr(r *nfsv4.Request, fh nfsv4.FileHandle, name string, value []byte, create, replace bool) error {
	t, err := f.writable(r, fh)
	if err != nil {
		return err
	}
	how := vfs.XattrAny
	switch {
	case create:
		how = vfs.XattrCreate
	case replace:
		how = vfs.XattrReplace
	}
	err = t.sf.g.Volume.SetXattr(t.sf.ctx, t.sf.g.Path(t.rel), xattrName(name), value, how)
	f.h.cfg.Observe.ShareRequest(t.sf.g.Share, "nfs", "setxattr", adapter.OutcomeOf(err))
	return err4(err)
}

// RemoveXattr implements nfsv4.Xattrer.
func (f *fs4) RemoveXattr(r *nfsv4.Request, fh nfsv4.FileHandle, name string) error {
	t, err := f.writable(r, fh)
	if err != nil {
		return err
	}
	return err4(t.sf.g.Volume.RemoveXattr(t.sf.ctx, t.sf.g.Path(t.rel), xattrName(name)))
}

// xattrTarget resolves fh for reading an attribute: the pseudo-root and
// the snapshots folder have none.
func (f *fs4) xattrTarget(r *nfsv4.Request, fh nfsv4.FileHandle) (target, error) {
	if isRoot(fh) {
		return target{}, nfsv4.ErrNoXattr
	}
	t, err := f.resolve(r, fh)
	if err == nil && t.sf.folder {
		err = nfsv4.ErrNoXattr
	}
	return t, err
}

// ---- ACLs ------------------------------------------------------------------------------------

// The ACL model is NFSv4's (ADR-0026): entries' flags and rights have its
// values, and OWNER@, GROUP@ and EVERYONE@ its meaning. Users and groups
// go by their ids.
const (
	whoOwner    = "OWNER@"
	whoGroup    = "GROUP@"
	whoEveryone = "EVERYONE@"
)

// aclOf is an entry's ACL; one without shows its mode as an ACL.
func (f *fs4) aclOf(t target, e vfs.Entry) ([]nfsv4.ACE, uint32, error) {
	if t.sf.folder || e.IsLink() {
		return modeACL(e), 0, nil
	}
	perm, err := t.sf.g.Volume.Permissions(t.sf.ctx, t.sf.g.Path(t.rel))
	if err != nil {
		return nil, 0, err4(err)
	}
	if perm.ACL == nil {
		return modeACL(e), 0, nil
	}
	aces := make([]nfsv4.ACE, len(perm.ACL.Entries))
	for i, x := range perm.ACL.Entries {
		ace := nfsv4.ACE{Type: nfsv4.ACEAllow, Flag: uint32(x.Flags), AccessMask: uint32(x.Mask)}
		if x.Deny {
			ace.Type = nfsv4.ACEDeny
		}
		switch x.Kind {
		case acl.Owner:
			ace.Who = whoOwner
		case acl.OwningGroup:
			ace.Who, ace.Flag = whoGroup, ace.Flag|nfsv4.ACEIdentifierGroup
		case acl.Everyone:
			ace.Who = whoEveryone
		case acl.Group:
			ace.Who, ace.Flag = strconv.FormatInt(x.ID, 10), ace.Flag|nfsv4.ACEIdentifierGroup
		default:
			ace.Who = strconv.FormatInt(x.ID, 10)
		}
		aces[i] = ace
	}
	return aces, uint32(perm.ACL.Flags), nil
}

// modeACL is the ACL a mode amounts to.
func modeACL(e vfs.Entry) []nfsv4.ACE {
	rights := func(bits fs.FileMode) uint32 {
		var m acl.Mask
		if bits&4 != 0 {
			m |= acl.ReadData | acl.ReadNamedAttrs
		}
		if bits&2 != 0 {
			m |= acl.WriteData | acl.AppendData | acl.WriteNamedAttrs
			if e.IsDir {
				m |= acl.DeleteChild
			}
		}
		if bits&1 != 0 {
			m |= acl.Execute
		}
		return uint32(m | acl.ReadAttributes | acl.ReadACL | acl.Synchronize)
	}
	perm := e.Mode.Perm()
	return []nfsv4.ACE{
		{Type: nfsv4.ACEAllow, AccessMask: rights(perm>>6) | uint32(acl.WriteAttributes|acl.WriteACL|acl.WriteOwner), Who: whoOwner},
		{Type: nfsv4.ACEAllow, Flag: nfsv4.ACEIdentifierGroup, AccessMask: rights(perm >> 3), Who: whoGroup},
		{Type: nfsv4.ACEAllow, AccessMask: rights(perm), Who: whoEveryone},
	}
}

// aclFrom is the ACL a client sets. Audit and alarm entries, and users or
// groups named other than by id, are refused.
func aclFrom(aces []nfsv4.ACE, flags uint32) (*acl.ACL, error) {
	const knownFlags = acl.FileInherit | acl.DirInherit | acl.NoPropagate | acl.InheritOnly | acl.Inherited
	a := &acl.ACL{Flags: acl.ACLFlags(flags) & (acl.AutoInherited | acl.Protected | acl.Defaulted), Entries: make([]acl.Entry, 0, len(aces))}
	for _, ace := range aces {
		if ace.Type > nfsv4.ACEDeny {
			return nil, nfsv4.ErrAttrNotSupp
		}
		x := acl.Entry{Deny: ace.Type == nfsv4.ACEDeny, Flags: acl.Flags(ace.Flag) & knownFlags, Mask: acl.Mask(ace.AccessMask) & acl.All}
		switch ace.Who {
		case whoOwner:
			x.Kind = acl.Owner
		case whoGroup:
			x.Kind = acl.OwningGroup
		case whoEveryone:
			x.Kind = acl.Everyone
		default:
			id, err := strconv.ParseInt(ace.Who, 10, 64)
			if err != nil || id <= 0 {
				return nil, nfsv4.ErrBadOwner
			}
			x.Kind, x.ID = acl.User, id
			if ace.Flag&nfsv4.ACEIdentifierGroup != 0 {
				x.Kind = acl.Group
			}
		}
		a.Entries = append(a.Entries, x)
	}
	if err := a.Validate(); err != nil {
		return nil, nfsv4.ErrInval
	}
	return a, nil
}

// ---- Errors ----------------------------------------------------------------------------------

// err4 turns VFS errors into what NFSv4 statuses they are. Another
// protocol's lock refuses with NFS4ERR_ACCESS, as it does over NFSv3.
func err4(err error) error {
	var st nfsv4.Status
	switch {
	case err == nil:
		return nil
	case errors.As(err, &st):
		return st
	case errors.Is(err, vfs.ErrNoAttr):
		return nfsv4.ErrNoXattr
	case errors.Is(err, vfs.ErrAttrSpace):
		return nfsv4.ErrNoSpc
	case errors.Is(err, vfs.ErrAttrNotSupported):
		return nfsv4.ErrNotSupp
	case errors.Is(err, vfs.ErrReadOnly):
		return nfsv4.ErrROFS
	case errors.Is(err, context.Canceled):
		return nfsv4.ErrDelay
	}
	return fsErr(err)
}
