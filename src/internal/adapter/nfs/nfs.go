// Package nfs serves shares over NFSv3 (ADR-0020), with a fork of go-nfs
// (package nfsv3), and over NFSv4.2 and 4.1 (ADR-0031), with a fork of
// tailscale/nfsv4 (package nfsv4; fs4.go), on one port, talking straight to
// the VFS: no FUSE mount, no kernel server, no privileges.
//
// NFS with AUTH_SYS has no user sign-in -- a client says which user it acts
// for and the server cannot check -- so access is by client address: a
// share lists the networks that may use it, read-only or read-write
// (adapter.HostDirectory). The address is checked at MOUNT, or at an NFSv4
// LOOKUP from the pseudo-root, and again on every request, so taking a
// network off a share stops its clients at once. Traffic is not encrypted:
// NFS belongs on a trusted network or a VPN.
//
// File handles name a share and an inode id. Ids are never reused and
// survive renames and restarts; a handle is honoured only while the inode is
// still inside the share's folder and the client may still use the share.
//
// Files stay open between requests (Config.IdleClose). READs share a
// handle, so they read ahead across requests; unstable WRITEs gather in the
// handle's block buffers until the client's COMMIT, so a file written in
// 1 MiB pieces is encrypted and stored once per block (16 MiB, ADR-0071),
// not once per piece. The write verifier changes when the server restarts, so a client
// resends writes it had not committed.
package nfs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	billy "github.com/go-git/go-billy/v5"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv3"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// Config configures an NFS server.
type Config struct {
	// Directory says which shares a client address may use. Required.
	Directory adapter.HostDirectory
	// Observe, if set, is told about share traffic.
	Observe adapter.Observer
	// Logger receives operational messages. Default slog.Default().
	Logger *slog.Logger
	// IdleClose is how long a file stays open after its last request;
	// default 10 seconds. Writes not committed by then are committed.
	IdleClose time.Duration
	// Keeper, if set, keeps NFS clients' locks across restarts and lets
	// administrators release them (ADR-0030); run Restore when starting.
	Keeper adapter.LockKeeper
	// Port is the port clients reach NFS on, as the port mapper tells
	// them: the published one; default 2049.
	Port int
	// ClientPortmapper is the port of clients' own port mappers, which lock
	// callbacks ask; default 111. For tests.
	ClientPortmapper int
	// Lease is how long an NFSv4 client's state lasts without its renewing
	// it, and the grace period after a restart; default 90 seconds. For
	// tests.
	Lease time.Duration
	// Guard, if set, registers a function to call before every change to
	// the volumes (server.Server.GuardFiles): NFSv4 clients then get read
	// delegations, recalled before their files change (ADR-0043). Without
	// it they get none.
	Guard func(vfs.GuardFunc) (stop func())
}

// Server is an NFS server. It is safe for concurrent use.
type Server struct {
	cfg    Config
	h      *handler
	locks  *lockManager
	locks4 *locks4
	v4     *nfsv4.Server
	pmap   *portmap
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	listeners map[net.Listener]bool
	done      chan struct{}
	unguard   func()
	// v3 counts NFSv3's listeners, connections and requests (ADR-0055).
	v3 sync.WaitGroup
}

var logOnce sync.Once

// New returns a server; Serve starts it.
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.IdleClose <= 0 {
		cfg.IdleClose = 10 * time.Second
	}
	if cfg.Observe == nil {
		cfg.Observe = adapter.NopObserver{}
	}
	if cfg.Port <= 0 {
		cfg.Port = 2049
	}
	if cfg.ClientPortmapper <= 0 {
		cfg.ClientPortmapper = 111
	}
	logOnce.Do(func() { nfsv3.SetLogger(&logger{l: cfg.Logger}) })
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{cfg: cfg, ctx: ctx, cancel: cancel, listeners: map[net.Listener]bool{}, done: make(chan struct{})}
	s.h = &handler{cfg: cfg, files: map[fileKey]*openFile{}, failed: map[fileKey]failure{}}
	s.pmap = newPortmap(uint32(cfg.Port))
	s.locks = newLockManager(ctx, s.h, cfg.Keeper, uint16(cfg.ClientPortmapper), s.pmap)
	s.locks4 = newLocks4(s.h, cfg.Keeper)
	s.v4 = &nfsv4.Server{
		FS:          &fs4{h: s.h, locks: s.locks4, delegate: cfg.Guard != nil},
		ACLs:        true,
		LeaseTime:   cfg.Lease,
		ServerScope: "TritonDrive",
		Logf:        func(format string, args ...any) { cfg.Logger.Warn(fmt.Sprintf(format, args...)) },

		RecallTimeout: recallTimeout,
		RecallHoldoff: recallHoldoff,
	}
	s.locks4.srv = s.v4
	s.unguard = func() {}
	if cfg.Guard != nil {
		s.unguard = cfg.Guard(s.guard)
	}
	go s.reap()
	return s
}

// Lock implements nfsv4.Locker, through the lock keeper (locks4.go).
func (f *fs4) Lock(r *nfsv4.Request, fh nfsv4.FileHandle, l nfsv4.Lock) (*nfsv4.LockDenied, error) {
	return f.locks.Lock(r, fh, l)
}

// TestLock implements nfsv4.Locker.
func (f *fs4) TestLock(r *nfsv4.Request, fh nfsv4.FileHandle, l nfsv4.Lock) (*nfsv4.LockDenied, error) {
	return f.locks.TestLock(r, fh, l)
}

// Unlock implements nfsv4.Locker.
func (f *fs4) Unlock(r *nfsv4.Request, fh nfsv4.FileHandle, owner, off, length uint64) error {
	return f.locks.Unlock(r, fh, owner, off, length)
}

// Holds implements nfsv4.Locker.
func (f *fs4) Holds(fh nfsv4.FileHandle, owner uint64) bool { return f.locks.Holds(fh, owner) }

// Forget implements nfsv4.Locker.
func (f *fs4) Forget(fh nfsv4.FileHandle, owner uint64) { f.locks.Forget(fh, owner) }

// WatchLocks implements nfsv4.LockWatcher.
func (f *fs4) WatchLocks(r *nfsv4.Request, fh nfsv4.FileHandle) (func() <-chan struct{}, error) {
	return f.locks.WatchLocks(r, fh)
}

// Serve accepts NFS clients on l until Close. It serves NFSv3, its mount
// protocol, the lock manager and the status monitor, and NFSv4.1 and 4.2,
// on the one port, over TCP; NFSv3 clients mount with port and mountport
// set to it, or find them through the port mapper (ServePortmapper).
func (s *Server) Serve(l net.Listener) error {
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		l.Close()
		return nil
	}
	s.listeners[l] = true
	s.v3.Add(1)
	s.mu.Unlock()
	defer s.v3.Done()
	srv := &nfsv3.Server{Handler: s.h, Context: s.ctx, Programs: map[uint32]nfsv3.Program{
		nlmProg: s.locks.serveNLM,
		nsmProg: s.locks.serveNSM,
	}, Track: &s.v3}
	err := srv.Serve(newDemux(l, func(c net.Conn) { s.v4.ServeConn(c) }))
	if s.ctx.Err() != nil {
		return nil
	}
	return err
}

// ServeUDP serves the lock manager and the status monitor over UDP on pc
// -- the NFS port's number -- until Close: clients' status monitors tell
// of reboots over UDP (ADR-0030).
func (s *Server) ServeUDP(pc net.PacketConn) error {
	return serveUDP(s.ctx, pc, func(ctx context.Context, prog, vers, proc uint32, args []byte) (uint32, []byte) {
		switch prog {
		case nlmProg:
			return s.locks.serveNLM(ctx, vers, proc, args)
		case nsmProg:
			return s.locks.serveNSM(ctx, vers, proc, args)
		}
		return rpcProgUnavail, nil
	})
}

// ServePortmapper serves the port mapper -- port 111, over TCP -- until
// Close: it tells clients where NFS, its mount protocol, the lock manager
// and the status monitor are (ADR-0030).
func (s *Server) ServePortmapper(l net.Listener) error { return serveTCP(s.ctx, l, s.pmapServe) }

// ServePortmapperUDP serves the port mapper over UDP.
func (s *Server) ServePortmapperUDP(pc net.PacketConn) error { return serveUDP(s.ctx, pc, s.pmapServe) }

func (s *Server) pmapServe(ctx context.Context, prog, vers, proc uint32, args []byte) (uint32, []byte) {
	return s.pmap.serve(ctx, selfOf(ctx), prog, vers, proc, args)
}

// Restore takes NFS clients' saved locks again (ADR-0030), finding their
// volumes with volume, and lets administrators release NFS locks through
// the Keeper. Run it once, when the server starts. Locks another protocol
// has since taken locks against are returned as errors, after the rest
// are restored.
//
// NFSv4 clients that held locks then have a grace period to reclaim them
// (ADR-0031): until each has, or for the lease time.
func (s *Server) Restore(ctx context.Context, volume func(name string) (*vfs.Volume, error)) error {
	if s.cfg.Keeper == nil {
		return nil
	}
	s.cfg.Keeper.HandleRelease(lockProtocol, s.release)
	err := s.locks.restore(ctx, volume)
	clients, err4 := s.locks4.restore(ctx, volume)
	s.v4.Grace(clients, s.locks4.endGrace)
	return errors.Join(err, err4)
}

// release drops an owner's NFS locks on a file, for an administrator:
// NLM's, or an NFSv4 client's. Neither client is told.
func (s *Server) release(ctx context.Context, file int64, owner vfs.LockOwner) error {
	err := s.locks.release(ctx, file, owner)
	if errors.Is(err, fs.ErrNotExist) {
		err = s.locks4.release(file, owner.ID)
	}
	return err
}

// Close stops serving, ends every connection, and commits the writes of
// files still open.
func (s *Server) Close() error {
	s.mu.Lock()
	s.cancel()
	for l := range s.listeners {
		l.Close()
	}
	s.mu.Unlock()
	s.unguard()
	s.v4.Close()
	// NFSv3 handles a connection's requests at once: they end before the
	// files they use are committed (ADR-0055).
	s.v3.Wait()
	<-s.done
	return s.h.closeAll(context.Background())
}

// reap closes files nobody has used for IdleClose.
func (s *Server) reap() {
	defer close(s.done)
	t := time.NewTicker(s.cfg.IdleClose / 4)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.h.closeIdle(s.ctx, time.Now().Add(-s.cfg.IdleClose))
		}
	}
}

// ---- Handles ---------------------------------------------------------------------

const handleVersion = 1

// snapshotHandle is the version of handles below a share's snapshots
// folder (ADR-0029): the share's id, the snapshot's -- 0 for the folder
// itself -- and the inode's in the snapshot: 28 bytes.
const snapshotHandle = 2

func encodeSnapshotHandle(share, snap, inode int64) []byte {
	b := make([]byte, 28)
	binary.BigEndian.PutUint32(b, snapshotHandle)
	binary.BigEndian.PutUint64(b[4:], uint64(share))
	binary.BigEndian.PutUint64(b[12:], uint64(snap))
	binary.BigEndian.PutUint64(b[20:], uint64(inode))
	return b
}

// handle is a decoded handle: a live entry (snap 0), the snapshots folder
// (folder), or an entry of a snapshot.
type handle struct {
	share, snap, inode int64
	folder             bool
}

func decodeAnyHandle(b []byte) (handle, bool) {
	if share, inode, ok := decodeHandle(b); ok {
		return handle{share: share, inode: inode}, true
	}
	if len(b) != 28 || binary.BigEndian.Uint32(b) != snapshotHandle {
		return handle{}, false
	}
	h := handle{share: int64(binary.BigEndian.Uint64(b[4:])), snap: int64(binary.BigEndian.Uint64(b[12:])), inode: int64(binary.BigEndian.Uint64(b[20:]))}
	h.folder = h.snap == 0
	return h, h.share != 0
}

// A handle is a version, the share's id and the inode's id: 20 bytes. Its
// length must be a multiple of four, because the NFS code reads opaque
// fields without skipping XDR padding.
func encodeHandle(share, inode int64) []byte {
	b := make([]byte, 20)
	binary.BigEndian.PutUint32(b, handleVersion)
	binary.BigEndian.PutUint64(b[4:], uint64(share))
	binary.BigEndian.PutUint64(b[12:], uint64(inode))
	return b
}

func decodeHandle(b []byte) (share, inode int64, ok bool) {
	if len(b) != 20 || binary.BigEndian.Uint32(b) != handleVersion {
		return 0, 0, false
	}
	return int64(binary.BigEndian.Uint64(b[4:])), int64(binary.BigEndian.Uint64(b[12:])), true
}

// ---- The handler ------------------------------------------------------------------

type handler struct {
	cfg Config

	mu     sync.Mutex
	files  map[fileKey]*openFile
	failed map[fileKey]failure // commits that failed after their client left

	listings listings // directories as clients page through them
}

var (
	_ nfsv3.Handler      = (*handler)(nil)
	_ nfsv3.FileIO       = (*handler)(nil)
	_ nfsv3.EntryHandler = (*handler)(nil)
)

// grant finds a share the client of ctx may use, by name or by id.
func (h *handler) grant(ctx context.Context, name string, id int64) (adapter.Grant, error) {
	addr, ok := nfsv3.ClientAddr(ctx)
	if !ok {
		return adapter.Grant{}, adapter.ErrDenied
	}
	return h.grantAt(ctx, addr, name, id)
}

// grantsAt lists the shares a client at addr may use over NFS.
func (h *handler) grantsAt(ctx context.Context, addr netip.Addr) ([]adapter.Grant, error) {
	grants, err := h.cfg.Directory.HostGrants(ctx, addr)
	if err != nil {
		return nil, err
	}
	return adapter.Through(grants, "nfs"), nil
}

// grantAt finds a share a client at addr may use, by name or by id.
func (h *handler) grantAt(ctx context.Context, addr netip.Addr, name string, id int64) (adapter.Grant, error) {
	grants, err := h.grantsAt(ctx, addr)
	if err != nil {
		return adapter.Grant{}, err
	}
	for _, g := range grants {
		if (name != "" && g.Share == name) || (id != 0 && g.ID == id) {
			return g, nil
		}
	}
	return adapter.Grant{}, adapter.ErrDenied
}

// Mount implements nfsv3.Handler. Clients mount a share as host:/name.
func (h *handler) Mount(ctx context.Context, c net.Conn, req nfsv3.MountRequest) (nfsv3.MountStatus, billy.Filesystem, []nfsv3.AuthFlavor) {
	name := strings.Trim(string(req.Dirpath), "/")
	if name == "" || strings.Contains(name, "/") {
		return nfsv3.MountStatusErrNoEnt, nil, nil
	}
	g, err := h.grant(ctx, name, 0)
	if err != nil {
		if !errors.Is(err, adapter.ErrDenied) {
			h.cfg.Logger.Warn("nfs: mount failed", "share", name, "err", err)
			return nfsv3.MountStatusErrServerFault, nil, nil
		}
		addr, _ := nfsv3.ClientAddr(ctx)
		h.cfg.Logger.Info("nfs: mount refused", "share", name, "client", addr)
		return nfsv3.MountStatusErrAcces, nil, nil
	}
	h.cfg.Observe.ShareRequest(g.Share, "nfs", "mount", adapter.OutcomeOK)
	return nfsv3.MountStatusOk, h.fs(ctx, g), []nfsv3.AuthFlavor{nfsv3.AuthFlavorUnix, nfsv3.AuthFlavorNull}
}

// FromHandle implements nfsv3.Handler. It checks the client may still use
// the share and the inode is still inside it, on every request.
func (h *handler) FromHandle(ctx context.Context, fh []byte) (billy.Filesystem, []string, error) {
	hd, ok := decodeAnyHandle(fh)
	if !ok {
		return nil, nil, &nfsv3.NFSStatusError{NFSStatus: nfsv3.NFSStatusBadHandle}
	}
	g, err := h.grant(ctx, "", hd.share)
	if errors.Is(err, adapter.ErrDenied) {
		return nil, nil, &nfsv3.NFSStatusError{NFSStatus: nfsv3.NFSStatusAccess, WrappedErr: err}
	}
	if err != nil {
		return nil, nil, &nfsv3.NFSStatusError{NFSStatus: nfsv3.NFSStatusServerFault, WrappedErr: err}
	}
	fsys, vol := h.fs(ctx, g), g.Volume
	switch {
	case hd.folder:
		return h.folderFS(ctx, g), nil, nil
	case hd.snap != 0:
		view, err := g.Volume.Snapshot(g.Context(ctx), hd.snap)
		if err != nil {
			return nil, nil, fmt.Errorf("nfs: snapshot %d of share %s: %w", hd.snap, g.Share, err) // stale: deleted
		}
		fsys, vol = h.snapFS(ctx, g, view, hd.snap), view
	}
	// Any of the inode's names inside the share will do (ADR-0025).
	p, err := vol.PathIn(ctx, hd.inode, g.Root)
	if err != nil {
		return nil, nil, fmt.Errorf("nfs: inode %d is not in share %s: %w", hd.inode, g.Share, err) // stale
	}
	rel := relIn(p, g.Root)
	fsys.know(rel, hd.inode)
	var elems []string
	if rel != "" {
		elems = strings.Split(rel, "/")
	}
	return fsys, elems, nil
}

// ToHandle implements nfsv3.Handler.
func (h *handler) ToHandle(f billy.Filesystem, p []string) []byte {
	sf := f.(*shareFS)
	rel := path.Join(p...)
	switch {
	case sf.folder && rel == "", sf.virtual(rel):
		return encodeSnapshotHandle(sf.g.ID, 0, 0)
	case sf.folder:
		folder, ok := sf.snapshotFolder(rel)
		if !ok {
			return encodeHandle(sf.g.ID, 0)
		}
		return encodeSnapshotHandle(sf.g.ID, folder.Snapshot.ID, folder.Entry.ID)
	}
	e, err := sf.stat(rel)
	if err != nil {
		return encodeHandle(sf.g.ID, 0) // names nothing: stale when used
	}
	if sf.snap != 0 {
		return encodeSnapshotHandle(sf.g.ID, sf.snap, e.ID)
	}
	return encodeHandle(sf.g.ID, e.ID)
}

// EntryHandle implements nfsv3.EntryHandler: a listed entry's handle, from
// the inode id its listing has, without looking it up again.
func (h *handler) EntryHandle(f billy.Filesystem, p []string, info fs.FileInfo) []byte {
	sf, ok := f.(*shareFS)
	fi, listed := info.(fileInfo)
	if !ok || !listed || sf.folder || sf.virtual(path.Join(p...)) {
		return h.ToHandle(f, p)
	}
	if sf.snap != 0 {
		return encodeSnapshotHandle(sf.g.ID, sf.snap, fi.e.ID)
	}
	return encodeHandle(sf.g.ID, fi.e.ID)
}

// InvalidateHandle implements nfsv3.Handler: handles name inodes, so there
// is nothing to forget.
func (h *handler) InvalidateHandle(billy.Filesystem, []byte) error { return nil }

// HandleLimit implements nfsv3.Handler. Handles cost nothing to keep; it
// bounds the entries of one READDIR reply, besides its size.
func (h *handler) HandleLimit() int { return 1 << 16 }

// Change implements nfsv3.Handler.
func (h *handler) Change(f billy.Filesystem) billy.Change {
	if sf := f.(*shareFS); sf.g.Writable {
		return sf
	}
	return nil
}

// FSStat implements nfsv3.Handler: the volume's space.
func (h *handler) FSStat(ctx context.Context, f billy.Filesystem, st *nfsv3.FSStat) error {
	info, err := f.(*shareFS).g.Volume.Info(ctx)
	if err != nil {
		return err
	}
	free := info.Free
	if free < 0 {
		free = 1 << 50
	}
	st.TotalSize = uint64(info.Used + free)
	st.FreeSize, st.AvailableSize = uint64(free), uint64(free)
	st.TotalFiles, st.FreeFiles, st.AvailableFiles = 1<<40, 1<<40, 1<<40
	return nil
}

func (h *handler) fs(ctx context.Context, g adapter.Grant) *shareFS {
	cred, ok := nfsv3.Cred(ctx)
	if !ok {
		cred = nfsv3.UnixCred{UID: 65534, GID: 65534}
	}
	// The share's operations act as the user the client's network acts
	// as, or nobody (ADR-0026), whatever user id the client sent.
	return &shareFS{h: h, ctx: g.Context(ctx), g: g, cred: cred}
}

// snapFS is the share as a snapshot saw it: read-only (ADR-0029).
func (h *handler) snapFS(ctx context.Context, g adapter.Grant, view *vfs.Volume, snap int64) *shareFS {
	g.Volume, g.Writable = view, false
	sf := h.fs(ctx, g)
	sf.snap = snap
	return sf
}

// folderFS is the share's snapshots folder, which holds one folder per
// snapshot.
func (h *handler) folderFS(ctx context.Context, g adapter.Grant) *shareFS {
	sf := h.fs(ctx, g)
	sf.folder = true
	return sf
}

// ---- Open files ----------------------------------------------------------------------

// fileKey names an open file: a snapshot's copy is another file than the
// live one, though their inode ids are the same.
type fileKey struct{ share, snap, inode int64 }

// openFile is a file kept open between requests.
type openFile struct {
	mu       sync.Mutex
	f        *vfs.File
	writable bool
	dirty    bool      // writes not yet committed
	size     int64     // committed size and time when opened, to see
	mod      time.Time // changes made elsewhere
	used     time.Time
	gone     bool // closed and out of the table: look again
	// unstored is the size and time the writes not yet committed give
	// the file, for attributes read without mu: a write may hold mu
	// while a delegation of the file is recalled, and the client
	// returning it asks for them first (ADR-0043).
	unstored atomic.Pointer[sizeTime]
}

type sizeTime struct {
	size int64
	mod  time.Time
}

// wrote records the size and time the handle's writes give the file.
// Called with of.mu held.
func (of *openFile) wrote() {
	of.dirty = true
	if fi, err := of.f.Stat(); err == nil {
		of.unstored.Store(&sizeTime{fi.Size(), fi.ModTime()})
	}
}

// changed reports whether e, the file's entry, says it changed since the
// handle recorded it, or the handle cannot write as needed. Called with
// of.mu held.
func (of *openFile) changed(e vfs.Entry, write bool) bool {
	return of.size != e.Size || !of.mod.Equal(e.ModTime) || (write && !of.writable)
}

// committed records that the handle's writes are stable, and the size and
// time the file now has, so the next request does not take the commit for
// a change made elsewhere. Called with of.mu held.
func (of *openFile) committed() {
	of.dirty = false
	of.unstored.Store(nil)
	if fi, err := of.f.Stat(); err == nil {
		of.size, of.mod = fi.Size(), fi.ModTime()
	}
}

type failure struct {
	err error
	at  time.Time
}

// open returns the open file for e, opening it -- or reopening it, if it
// changed elsewhere or is needed for writing -- with its lock held.
func (h *handler) open(sf *shareFS, rel string, e vfs.Entry, write bool) (*openFile, error) {
	key := sf.key(e.ID)
	// An open file is shared by every client: one whose ACL lets this
	// client's user in is used only if it may (ADR-0026).
	if e.HasACL {
		m, err := sf.g.Volume.AccessID(sf.ctx, e.ID)
		if err != nil {
			return nil, err
		}
		want := acl.ReadData
		if write {
			want = acl.WriteData
		}
		if m&want != want {
			return nil, fs.ErrPermission
		}
	}
	for {
		h.mu.Lock()
		of := h.files[key]
		if of == nil {
			of = &openFile{}
			h.files[key] = of
		}
		h.mu.Unlock()
		of.mu.Lock()
		if of.gone {
			of.mu.Unlock()
			continue
		}
		if of.f != nil && !of.dirty && of.changed(e, write) {
			// e was read before the lock: a request writing through the
			// file since -- NFSv4 serves a client's requests at once --
			// may be all that changed. Read it again, now that nothing
			// can write through the file, before taking it for a change
			// made elsewhere: closing merges and commits (ADR-0054).
			if fresh, err := sf.stat(rel); err == nil && fresh.ID == e.ID {
				e = fresh
			}
			if of.changed(e, write) {
				of.f.Close()
				of.f = nil
			}
		}
		if of.f == nil {
			flag := os.O_RDONLY
			if write {
				flag = os.O_RDWR
			}
			f, err := sf.g.Volume.OpenFile(sf.ctx, sf.g.Path(rel), flag, 0)
			if err != nil {
				of.gone = true
				h.forget(key, of)
				of.mu.Unlock()
				return nil, err
			}
			of.f, of.writable, of.size, of.mod = f, write, e.Size, e.ModTime
		}
		of.used = time.Now()
		return of, nil
	}
}

// forget takes of out of the table, if it is still there.
func (h *handler) forget(key fileKey, of *openFile) {
	h.mu.Lock()
	if h.files[key] == of {
		delete(h.files, key)
	}
	h.mu.Unlock()
}

// unstored is the size and time writes not yet committed give the file
// key, or nil; it waits for no request.
func (h *handler) unstored(key fileKey) *sizeTime {
	h.mu.Lock()
	of := h.files[key]
	h.mu.Unlock()
	if of == nil {
		return nil
	}
	return of.unstored.Load()
}

// lookup returns the open file for key, locked, or nil.
func (h *handler) lookup(key fileKey) *openFile {
	h.mu.Lock()
	of := h.files[key]
	h.mu.Unlock()
	if of == nil {
		return nil
	}
	of.mu.Lock()
	if of.gone || of.f == nil {
		of.mu.Unlock()
		return nil
	}
	return of
}

// release closes the open file for key -- committing its writes, or with
// abort discarding them -- before something else changes the file.
func (h *handler) release(ctx context.Context, key fileKey, abort bool) error {
	of := h.lookup(key)
	if of == nil {
		return nil
	}
	defer of.mu.Unlock()
	var err error
	if abort {
		of.f.Abort()
	} else {
		err = of.f.CloseContext(ctx)
	}
	of.f, of.gone = nil, true
	of.unstored.Store(nil)
	h.forget(key, of)
	return err
}

// closeIdle closes files unused since before, committing their writes. A
// failed commit is kept for the client's next COMMIT to report.
func (h *handler) closeIdle(ctx context.Context, before time.Time) {
	h.mu.Lock()
	var idle []fileKey
	for k, of := range h.files {
		if of.mu.TryLock() {
			if of.used.Before(before) {
				idle = append(idle, k)
			}
			of.mu.Unlock()
		}
	}
	for k, f := range h.failed {
		if f.at.Before(before.Add(-10 * time.Minute)) {
			delete(h.failed, k)
		}
	}
	h.mu.Unlock()
	for _, k := range idle {
		of := h.lookup(k)
		if of == nil {
			continue
		}
		if of.used.Before(before) {
			if err := of.f.CloseContext(ctx); err != nil {
				h.cfg.Logger.Warn("nfs: committing an idle file failed; its client's next commit will report it", "err", err)
				h.mu.Lock()
				h.failed[k] = failure{err: err, at: time.Now()}
				h.mu.Unlock()
			}
			of.f, of.gone = nil, true
			of.unstored.Store(nil)
			h.forget(k, of)
		}
		of.mu.Unlock()
	}
}

// closeAll commits and closes every open file.
func (h *handler) closeAll(ctx context.Context) error {
	h.mu.Lock()
	keys := make([]fileKey, 0, len(h.files))
	for k := range h.files {
		keys = append(keys, k)
	}
	h.mu.Unlock()
	var errs []error
	for _, k := range keys {
		errs = append(errs, h.release(ctx, k, false))
	}
	return errors.Join(errs...)
}

// takeFailure returns and forgets a failed background commit of key.
func (h *handler) takeFailure(key fileKey) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if f, ok := h.failed[key]; ok {
		delete(h.failed, key)
		return f.err
	}
	return nil
}

// ---- FileIO ----------------------------------------------------------------------------

// ReadAt implements nfsv3.FileIO.
func (h *handler) ReadAt(ctx context.Context, f billy.Filesystem, p []string, buf []byte, off int64) (int, error) {
	sf := f.(*shareFS)
	rel := path.Join(p...)
	e, err := sf.stat(rel)
	if err != nil {
		return 0, err
	}
	of, err := h.open(sf, rel, e, false)
	if err != nil {
		return 0, fsErr(err)
	}
	n, err := of.f.ReadAtContext(ctx, buf, off)
	of.mu.Unlock()
	if n > 0 {
		h.cfg.Observe.ShareBytes(sf.g.Share, "nfs", "out", int64(n))
	}
	h.cfg.Observe.ShareRequest(sf.g.Share, "nfs", "read", adapter.OutcomeOf(err))
	return n, fsErr(err)
}

// WriteAt implements nfsv3.FileIO.
func (h *handler) WriteAt(ctx context.Context, f billy.Filesystem, p []string, data []byte, off int64, stable bool) (int, bool, error) {
	sf := f.(*shareFS)
	rel := path.Join(p...)
	n, committed, err := h.writeAt(ctx, sf, rel, data, off, stable)
	if n > 0 {
		h.cfg.Observe.ShareBytes(sf.g.Share, "nfs", "in", int64(n))
	}
	h.cfg.Observe.ShareRequest(sf.g.Share, "nfs", "write", adapter.OutcomeOf(err))
	return n, committed, fsErr(err)
}

func (h *handler) writeAt(ctx context.Context, sf *shareFS, rel string, data []byte, off int64, stable bool) (int, bool, error) {
	if !sf.g.Writable {
		return 0, false, fs.ErrPermission
	}
	e, err := sf.stat(rel)
	if err != nil {
		return 0, false, err
	}
	if err := h.takeFailure(sf.key(e.ID)); err != nil {
		return 0, false, err
	}
	of, err := h.open(sf, rel, e, true)
	if err != nil {
		return 0, false, err
	}
	n, err := of.f.WriteAtContext(ctx, data, off)
	if n > 0 {
		of.wrote()
	}
	if err != nil || !stable {
		of.mu.Unlock()
		return n, false, err
	}
	wait, err := of.f.SyncLater(vfs.WithCommitCause(ctx, "nfs-stable"))
	if err != nil {
		of.mu.Unlock()
		return n, false, err
	}
	of.committed()
	// A logged sync waits for the write log's fsync without the file: the
	// other clients' requests use it meanwhile (ADR-0054).
	of.mu.Unlock()
	if err := wait(); err != nil {
		return n, false, err
	}
	return n, true, nil
}

// Commit implements nfsv3.FileIO.
func (h *handler) Commit(ctx context.Context, f billy.Filesystem, p []string) error {
	sf := f.(*shareFS)
	err := h.commit(ctx, sf, path.Join(p...))
	h.cfg.Observe.ShareRequest(sf.g.Share, "nfs", "commit", adapter.OutcomeOf(err))
	return fsErr(err)
}

func (h *handler) commit(ctx context.Context, sf *shareFS, rel string) error {
	e, err := sf.stat(rel)
	if err != nil {
		return err
	}
	key := sf.key(e.ID)
	if err := h.takeFailure(key); err != nil {
		return err
	}
	of := h.lookup(key)
	if of == nil {
		return nil
	}
	if !of.dirty {
		of.mu.Unlock()
		return nil
	}
	wait, err := of.f.SyncLater(vfs.WithCommitCause(ctx, "nfs-commit"))
	if err != nil {
		of.mu.Unlock()
		return err
	}
	of.committed()
	of.mu.Unlock() // as for a stable write
	return wait()
}

// fsErr turns VFS errors into the errno values the NFS code maps to
// statuses.
func fsErr(err error) error {
	var errno syscall.Errno
	switch {
	case err == nil:
		return nil
	case errors.Is(err, vfs.ErrVolumeLockedWait):
		// "Try again later": NFS4ERR_DELAY and NFS3ERR_JUKEBOX. Not
		// wrapped, so nothing takes it for a permission error (ADR-0046).
		return fmt.Errorf("%w: %v", syscall.EAGAIN, err)
	case errors.Is(err, vfs.ErrNotEmpty):
		errno = syscall.ENOTEMPTY
	case errors.Is(err, vfs.ErrNotDir):
		errno = syscall.ENOTDIR
	case errors.Is(err, vfs.ErrIsDir):
		errno = syscall.EISDIR
	case errors.Is(err, vfs.ErrNoSpace):
		errno = syscall.ENOSPC
	case errors.Is(err, fs.ErrInvalid):
		errno = syscall.EINVAL
	default:
		return err
	}
	return fmt.Errorf("%w: %w", errno, err)
}

// ---- Logging -----------------------------------------------------------------------------

// logger sends the NFS code's messages to slog at debug level: it reports
// what clients get wrong as errors.
type logger struct{ l *slog.Logger }

func (g *logger) SetLevel(nfsv3.LogLevel)                   {}
func (g *logger) GetLevel() nfsv3.LogLevel                  { return nfsv3.DebugLevel }
func (g *logger) ParseLevel(string) (nfsv3.LogLevel, error) { return nfsv3.DebugLevel, nil }
func (g *logger) log(args ...any)                           { g.l.Debug("nfs: " + fmt.Sprint(args...)) }
func (g *logger) logf(format string, args ...any)           { g.l.Debug("nfs: " + fmt.Sprintf(format, args...)) }
func (g *logger) Panic(args ...any)                         { g.log(args...) }
func (g *logger) Fatal(args ...any)                         { g.log(args...) }
func (g *logger) Error(args ...any)                         { g.log(args...) }
func (g *logger) Warn(args ...any)                          { g.log(args...) }
func (g *logger) Info(args ...any)                          { g.log(args...) }
func (g *logger) Debug(args ...any)                         { g.log(args...) }
func (g *logger) Trace(args ...any)                         {}
func (g *logger) Print(args ...any)                         { g.log(args...) }
func (g *logger) Panicf(format string, args ...any)         { g.logf(format, args...) }
func (g *logger) Fatalf(format string, args ...any)         { g.logf(format, args...) }
func (g *logger) Errorf(format string, args ...any)         { g.logf(format, args...) }
func (g *logger) Warnf(format string, args ...any)          { g.logf(format, args...) }
func (g *logger) Infof(format string, args ...any)          { g.logf(format, args...) }
func (g *logger) Debugf(format string, args ...any)         { g.logf(format, args...) }
func (g *logger) Tracef(string, ...any)                     {}
func (g *logger) Printf(format string, args ...any)         { g.logf(format, args...) }
