package nfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"math"
	"net/netip"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv3"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// NFS locks (ADR-0030): the lock manager (NLM version 4) NFSv3 clients
// lock files through, and the status monitor (NSM) by which a client that
// rebooted tells the server to release its locks. Locks go into the
// volumes' lock manager as protocol "nfs": NFS clients' locks bind the
// other protocols, and theirs NFS clients; among NFS clients they are POSIX
// locks, owned by the client and its process. They are saved with the
// Keeper and taken again when the server starts, so clients keep them
// across a restart; there is no grace period for clients to reclaim them.
//
// A lock that has to wait is granted as soon as it can be, and the client
// is called back (GRANTED) at once; a client that cannot be reached asks
// again by itself, every 30 seconds for Linux. Locks on a snapshot's files
// are granted and do nothing: nobody can change those files.

// lockProtocol names NFS clients' locks.
const lockProtocol = "nfs"

// NLM statuses.
const (
	nlmGranted       = 0
	nlmDenied        = 1
	nlmDeniedNolocks = 2
	nlmBlocked       = 3
	nlmFBig          = 8
	nlmStaleFH       = 7
	nlmFailed        = 9
)

// nsmState is the status monitor's state: odd, for up.
const nsmState = 1

// nlmLock is NLM's nlm4_lock: a lock as a client names it.
type nlmLock struct {
	caller         string
	fh, oh         []byte
	svid           int32
	offset, length uint64
}

func readLock(r *xdrReader) nlmLock {
	return nlmLock{caller: r.str(1024), fh: r.opaque(64), oh: r.opaque(1024), svid: r.i32(), offset: r.u64(), length: r.u64()}
}

func (l nlmLock) write(w *xdrWriter) {
	w.str(l.caller)
	w.opaque(l.fh)
	w.opaque(l.oh)
	w.i32(l.svid)
	w.u64(l.offset)
	w.u64(l.length)
}

// span is the lock's bytes, both ends included: a length of 0 reaches to
// the end of the file, however far it grows.
func (l nlmLock) span() (start, end int64, ok bool) {
	if l.offset > math.MaxInt64 {
		return 0, 0, false
	}
	start, end = int64(l.offset), vfs.MaxOffset
	if l.length != 0 && l.length-1 <= uint64(math.MaxInt64)-l.offset {
		end = start + int64(l.length-1)
	}
	return start, end, true
}

// ownerOf is the volumes' lock owner of a client's process.
func ownerOf(caller string, svid int32, oh []byte) vfs.LockOwner {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s\x00%d\x00", caller, svid)
	h.Write(oh)
	return vfs.LockOwner{Protocol: lockProtocol, ID: h.Sum64()}
}

func kindOf(exclusive bool) vfs.LockKind {
	if exclusive {
		return vfs.ExclusiveLock
	}
	return vfs.SharedLock
}

// fileRef names a file of a volume, by the volume's id: it may be renamed
// (ADR-0052).
type fileRef struct {
	Volume int64
	File   int64
}

// holder is a client process holding NFS locks.
type holder struct {
	Caller string
	Svid   int32
	OH     []byte
	Addr   netip.Addr
	files  map[fileRef]*vfs.Volume
}

// waitKey names a lock request that waits.
type waitKey struct {
	owner      uint64
	file       fileRef
	start, end int64
	exclusive  bool
}

// lockManager serves NLM and NSM.
type lockManager struct {
	h          *handler
	ctx        context.Context
	keeper     adapter.LockKeeper
	clientPmap uint16   // clients' port mapper port
	pmap       *portmap // ours: where a client on this machine registered

	mu      sync.Mutex
	holders map[uint64]*holder
	waiting map[waitKey]context.CancelFunc
}

func newLockManager(ctx context.Context, h *handler, keeper adapter.LockKeeper, clientPmap uint16, pmap *portmap) *lockManager {
	return &lockManager{h: h, ctx: ctx, keeper: keeper, clientPmap: clientPmap, pmap: pmap, holders: map[uint64]*holder{}, waiting: map[waitKey]context.CancelFunc{}}
}

// target finds the file a handle names, for a client that may use its
// share. A snapshot's file has no volume: locks there do nothing.
func (m *lockManager) target(ctx context.Context, fh []byte) (*vfs.Volume, fileRef, uint32) {
	hd, ok := decodeAnyHandle(fh)
	if !ok {
		return nil, fileRef{}, nlmStaleFH
	}
	g, err := m.h.grant(ctx, "", hd.share)
	if err != nil {
		return nil, fileRef{}, nlmFailed
	}
	if hd.folder || hd.snap != 0 {
		return nil, fileRef{}, nlmGranted
	}
	if _, err := g.Volume.PathIn(ctx, hd.inode, g.Root); err != nil {
		return nil, fileRef{}, nlmStaleFH
	}
	return g.Volume, fileRef{g.Volume.ID(), hd.inode}, nlmGranted
}

// took records that a process holds locks on a file, and saves them.
func (m *lockManager) took(l nlmLock, addr netip.Addr, ref fileRef, vol *vfs.Volume) {
	owner := ownerOf(l.caller, l.svid, l.oh)
	m.mu.Lock()
	hd := m.holders[owner.ID]
	if hd == nil {
		hd = &holder{Caller: l.caller, Svid: l.svid, OH: l.oh, Addr: addr, files: map[fileRef]*vfs.Volume{}}
		m.holders[owner.ID] = hd
	}
	hd.files[ref] = vol
	m.mu.Unlock()
	m.save(owner, ref, vol)
}

// lockRecord is a process's locks on a file, as saved. Volume is the
// volume's name when it was saved; a rename rewrites it (ADR-0052).
type lockRecord struct {
	Volume string     `json:"volume"`
	File   int64      `json:"file"`
	Caller string     `json:"caller"`
	Svid   int32      `json:"svid"`
	OH     []byte     `json:"oh"`
	Addr   netip.Addr `json:"addr"`
	Locks  []vfs.Lock `json:"locks"`
}

func recordKey(owner uint64, ref fileRef) string {
	return fmt.Sprintf("%d:%d:%x", ref.Volume, ref.File, owner)
}

// save saves an owner's locks on a file as they are now; with none left,
// it forgets the file, and the owner once it has no files.
func (m *lockManager) save(owner vfs.LockOwner, ref fileRef, vol *vfs.Volume) {
	var mine []vfs.Lock
	for _, l := range vol.FileLocks(ref.File) {
		if l.Owner == owner {
			mine = append(mine, l)
		}
	}
	m.mu.Lock()
	hd := m.holders[owner.ID]
	if len(mine) == 0 && hd != nil {
		delete(hd.files, ref)
		if len(hd.files) == 0 {
			delete(m.holders, owner.ID)
		}
	}
	var rec lockRecord
	if hd != nil {
		rec = lockRecord{Volume: vol.Name(), File: ref.File, Caller: hd.Caller, Svid: hd.Svid, OH: hd.OH, Addr: hd.Addr, Locks: mine}
	}
	m.mu.Unlock()
	if m.keeper == nil {
		return
	}
	if len(mine) == 0 || hd == nil {
		m.keeper.SaveLock(lockProtocol, recordKey(owner.ID, ref), nil)
		return
	}
	data, _ := json.Marshal(rec)
	m.keeper.SaveLock(lockProtocol, recordKey(owner.ID, ref), data)
}

// ---- NLM ----------------------------------------------------------------------------

func (m *lockManager) serveNLM(ctx context.Context, vers, proc uint32, args []byte) (uint32, []byte) {
	if vers != 4 {
		return rpcProgMismatch, mismatch(4, 4)
	}
	r, w := &xdrReader{b: args}, &xdrWriter{}
	addr, _ := nfsv3.ClientAddr(ctx)
	// res writes nlm4_res; for a _MSG procedure it is sent back to the
	// client as a call of procedure back, and the call's reply is empty.
	res := func(cookie []byte, stat uint32, back uint32, async bool) (uint32, []byte) {
		w.opaque(cookie)
		w.u32(stat)
		if async {
			body := w.b
			go m.call(addr, back, body)
			return rpcSuccess, nil
		}
		return rpcSuccess, w.b
	}
	switch proc {
	case 0: // NULL
		return rpcSuccess, nil
	case 1, 6: // TEST, TEST_MSG
		cookie, excl, l := r.opaque(1024), r.bool(), readLock(r)
		if r.err != nil {
			return rpcGarbageArgs, nil
		}
		w.opaque(cookie)
		m.test(ctx, excl, l, w)
		if proc == 6 {
			body := w.b
			go m.call(addr, 11, body)
			return rpcSuccess, nil
		}
		return rpcSuccess, w.b
	case 2, 7, 22: // LOCK, LOCK_MSG, NM_LOCK
		cookie, block, excl, l := r.opaque(1024), r.bool(), r.bool(), readLock(r)
		r.bool() // reclaim: there is no grace period, and locks last
		r.i32()  // the client's status monitor's state
		if r.err != nil {
			return rpcGarbageArgs, nil
		}
		return res(cookie, m.lock(ctx, cookie, block && proc != 22, excl, l, proc == 7), 12, proc == 7)
	case 3, 8: // CANCEL, CANCEL_MSG
		cookie := r.opaque(1024)
		r.bool() // block
		excl, l := r.bool(), readLock(r)
		if r.err != nil {
			return rpcGarbageArgs, nil
		}
		return res(cookie, m.cancel(ctx, excl, l), 13, proc == 8)
	case 4, 9: // UNLOCK, UNLOCK_MSG
		cookie, l := r.opaque(1024), readLock(r)
		if r.err != nil {
			return rpcGarbageArgs, nil
		}
		return res(cookie, m.unlock(ctx, l), 14, proc == 9)
	case 5: // GRANTED: a server's call to clients
		return res(r.opaque(1024), nlmDenied, 0, false)
	case 10, 11, 12, 13, 14, 15: // GRANTED_MSG, and the _RES calls clients answer _MSG calls with
		return rpcSuccess, nil
	case 20, 21: // SHARE, UNSHARE: DOS share modes, granted and not kept
		cookie := r.opaque(1024)
		if r.err != nil {
			return rpcGarbageArgs, nil
		}
		w.opaque(cookie)
		w.u32(nlmGranted)
		w.i32(0) // sequence
		return rpcSuccess, w.b
	case 23: // FREE_ALL: a client host's locks
		name := r.str(1024)
		if r.err != nil {
			return rpcGarbageArgs, nil
		}
		m.free(name, netip.Addr{})
		return rpcSuccess, nil
	}
	return rpcProcUnavail, nil
}

// test writes nlm4_testrply: whether the lock would be granted, and if not,
// a lock in its way.
func (m *lockManager) test(ctx context.Context, excl bool, l nlmLock, w *xdrWriter) {
	vol, ref, st := m.target(ctx, l.fh)
	start, end, ok := l.span()
	switch {
	case vol == nil:
		w.u32(st)
		return
	case !ok:
		w.u32(nlmFBig)
		return
	}
	h, found := vol.Conflict(ref.File, vfs.Lock{Owner: ownerOf(l.caller, l.svid, l.oh), Kind: kindOf(excl), Start: start, End: end})
	if !found {
		w.u32(nlmGranted)
		return
	}
	w.u32(nlmDenied)
	w.bool(h.Kind != vfs.SharedLock)
	var svid int32
	var oh []byte
	if h.Owner.Protocol == lockProtocol {
		m.mu.Lock()
		if hd := m.holders[h.Owner.ID]; hd != nil {
			svid, oh = hd.Svid, hd.OH
		}
		m.mu.Unlock()
	}
	w.i32(svid)
	w.opaque(oh)
	w.u64(uint64(h.Start))
	if h.End == vfs.MaxOffset {
		w.u64(0)
	} else {
		w.u64(uint64(h.End - h.Start + 1))
	}
}

func (m *lockManager) lock(ctx context.Context, cookie []byte, block, excl bool, l nlmLock, async bool) uint32 {
	vol, ref, st := m.target(ctx, l.fh)
	if vol == nil {
		return st
	}
	start, end, ok := l.span()
	if !ok {
		return nlmFBig
	}
	addr, _ := nfsv3.ClientAddr(ctx)
	want := vfs.Lock{Owner: ownerOf(l.caller, l.svid, l.oh), Kind: kindOf(excl), Start: start, End: end, Holder: l.caller + " over NFS"}
	err := vol.Lock(ctx, ref.File, want, false)
	switch {
	case err == nil:
		m.took(l, addr, ref, vol)
		return nlmGranted
	case errors.Is(err, vfs.ErrLockConflict) && block:
		m.wait(cookie, excl, l, addr, ref, vol, want, async)
		return nlmBlocked
	case errors.Is(err, vfs.ErrLockConflict):
		return nlmDenied
	case errors.Is(err, vfs.ErrTooManyLocks):
		return nlmDeniedNolocks
	}
	return nlmFailed
}

// wait takes the lock once nothing is in its way, and calls the client
// back. A client asking again while it waits waits on.
func (m *lockManager) wait(cookie []byte, excl bool, l nlmLock, addr netip.Addr, ref fileRef, vol *vfs.Volume, want vfs.Lock, async bool) {
	key := waitKey{want.Owner.ID, ref, want.Start, want.End, excl}
	m.mu.Lock()
	if _, ok := m.waiting[key]; ok {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.waiting[key] = cancel
	m.mu.Unlock()
	go func() {
		defer cancel()
		err := vol.Lock(ctx, ref.File, want, true)
		m.mu.Lock()
		delete(m.waiting, key)
		m.mu.Unlock()
		if err != nil {
			return // cancelled, or the server is closing
		}
		m.took(l, addr, ref, vol)
		w := &xdrWriter{}
		w.opaque(cookie)
		w.bool(excl)
		l.write(w)
		if async {
			m.call(addr, 10, w.b) // GRANTED_MSG
			return
		}
		reply, err := m.callBack(addr, 5, w.b) // GRANTED
		if err != nil {
			return // the client asks again by itself
		}
		r := &xdrReader{b: reply}
		r.opaque(1024)
		if st := r.u32(); r.err == nil && st != nlmGranted {
			// The client no longer wants it.
			vol.Unlock(ref.File, want.Owner, want.Start, want.End)
			m.save(want.Owner, ref, vol)
		}
	}()
}

func (m *lockManager) cancel(ctx context.Context, excl bool, l nlmLock) uint32 {
	vol, ref, st := m.target(ctx, l.fh)
	if vol == nil {
		return st
	}
	start, end, _ := l.span()
	key := waitKey{ownerOf(l.caller, l.svid, l.oh).ID, ref, start, end, excl}
	m.mu.Lock()
	stop, ok := m.waiting[key]
	delete(m.waiting, key)
	m.mu.Unlock()
	if !ok {
		return nlmDenied
	}
	stop()
	return nlmGranted
}

func (m *lockManager) unlock(ctx context.Context, l nlmLock) uint32 {
	vol, ref, _ := m.target(ctx, l.fh)
	start, end, ok := l.span()
	if vol == nil || !ok {
		return nlmGranted // nothing to unlock
	}
	owner := ownerOf(l.caller, l.svid, l.oh)
	vol.Unlock(ref.File, owner, start, end)
	m.save(owner, ref, vol)
	return nlmGranted
}

// free releases every lock of a client host -- by the name it locks with,
// or by its address -- and ends its waits: the host rebooted.
func (m *lockManager) free(name string, addr netip.Addr) {
	m.mu.Lock()
	type gone struct {
		owner vfs.LockOwner
		ref   fileRef
		vol   *vfs.Volume
	}
	var drop []gone
	for id, hd := range m.holders {
		if hd.Caller != name && (!addr.IsValid() || hd.Addr != addr) {
			continue
		}
		for ref, vol := range hd.files {
			drop = append(drop, gone{vfs.LockOwner{Protocol: lockProtocol, ID: id}, ref, vol})
		}
		for k, stop := range m.waiting {
			if k.owner == id {
				stop()
				delete(m.waiting, k)
			}
		}
	}
	m.mu.Unlock()
	for _, g := range drop {
		g.vol.Unlock(g.ref.File, g.owner, 0, vfs.MaxOffset)
		m.save(g.owner, g.ref, g.vol)
	}
}

// call calls procedure proc of a client's lock manager, without waiting
// for its answer.
func (m *lockManager) call(addr netip.Addr, proc uint32, args []byte) {
	m.callBack(addr, proc, args)
}

// callBack calls procedure proc of a client's lock manager, found through
// the client's port mapper, and returns its answer.
func (m *lockManager) callBack(addr netip.Addr, proc uint32, args []byte) ([]byte, error) {
	if !addr.IsValid() {
		return nil, errors.New("nlm: no address to call back")
	}
	// A client on this machine registered with our own port mapper.
	if addr.IsLoopback() && m.pmap != nil {
		if port := m.pmap.registered(nlmProg, 4, "tcp"); port != 0 {
			return callTCP(m.ctx, netip.AddrPortFrom(addr, uint16(port)), nlmProg, 4, proc, args)
		}
	}
	q := &xdrWriter{}
	q.u32(nlmProg)
	q.u32(4)
	q.u32(ipTCP)
	q.u32(0)
	reply, err := callTCP(m.ctx, netip.AddrPortFrom(addr, m.clientPmap), pmapProg, 2, 3, q.b)
	if err != nil {
		return nil, err
	}
	r := &xdrReader{b: reply}
	port := r.u32()
	if r.err != nil || port == 0 || port > 65535 {
		return nil, fmt.Errorf("nlm: %s has no lock manager", addr)
	}
	return callTCP(m.ctx, netip.AddrPortFrom(addr, uint16(port)), nlmProg, 4, proc, args)
}

// ---- NSM ----------------------------------------------------------------------------

func (m *lockManager) serveNSM(ctx context.Context, vers, proc uint32, args []byte) (uint32, []byte) {
	if vers != 1 {
		return rpcProgMismatch, mismatch(1, 1)
	}
	r, w := &xdrReader{b: args}, &xdrWriter{}
	switch proc {
	case 0, 5: // NULL, SIMU_CRASH
		return rpcSuccess, nil
	case 1, 2: // STAT, MON: always monitored, by nobody
		w.u32(0) // STAT_SUCC
		w.i32(nsmState)
	case 3, 4: // UNMON, UNMON_ALL
		w.i32(nsmState)
	case 6: // NOTIFY: a client host rebooted
		name := r.str(1024)
		r.i32()
		if r.err != nil {
			return rpcGarbageArgs, nil
		}
		addr, _ := nfsv3.ClientAddr(ctx)
		m.free(name, addr)
	default:
		return rpcProcUnavail, nil
	}
	return rpcSuccess, w.b
}

// ---- Across restarts ----------------------------------------------------------------

// restore takes the saved locks again, finding their volumes with volume,
// and lets administrators release NFS locks.
func (m *lockManager) restore(ctx context.Context, volume func(string) (*vfs.Volume, error)) error {
	if m.keeper == nil {
		return nil
	}
	saved, err := m.keeper.SavedLocks(ctx, lockProtocol)
	if err != nil {
		return fmt.Errorf("nfs: restoring locks: %w", err)
	}
	var problems []error
	for key, data := range saved {
		var rec lockRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			m.keeper.SaveLock(lockProtocol, key, nil)
			continue
		}
		vol, err := volume(rec.Volume)
		if errors.Is(err, fs.ErrNotExist) {
			m.keeper.SaveLock(lockProtocol, key, nil)
			continue
		}
		if err != nil {
			return fmt.Errorf("nfs: restoring locks: %w", err)
		}
		owner := ownerOf(rec.Caller, rec.Svid, rec.OH)
		ref := fileRef{vol.ID(), rec.File}
		if k := recordKey(owner.ID, ref); k != key {
			// Saved under a key of another form, by an earlier version.
			m.keeper.SaveLock(lockProtocol, key, nil)
			m.keeper.SaveLock(lockProtocol, k, data)
		}
		for _, l := range rec.Locks {
			l.Owner = owner
			if err := vol.Lock(ctx, rec.File, l, false); err != nil {
				problems = append(problems, fmt.Errorf("nfs: %s's lock on %s #%d: %w", rec.Caller, rec.Volume, rec.File, err))
			}
		}
		m.mu.Lock()
		hd := m.holders[owner.ID]
		if hd == nil {
			hd = &holder{Caller: rec.Caller, Svid: rec.Svid, OH: rec.OH, Addr: rec.Addr, files: map[fileRef]*vfs.Volume{}}
			m.holders[owner.ID] = hd
		}
		hd.files[ref] = vol
		m.mu.Unlock()
	}
	return errors.Join(problems...)
}

// release drops an owner's locks on a file, for an administrator.
func (m *lockManager) release(ctx context.Context, file int64, owner vfs.LockOwner) error {
	m.mu.Lock()
	var ref fileRef
	var vol *vfs.Volume
	if hd := m.holders[owner.ID]; hd != nil {
		for r, v := range hd.files {
			if r.File == file {
				ref, vol = r, v
			}
		}
	}
	m.mu.Unlock()
	if vol == nil {
		return fmt.Errorf("nfs: no lock of %d on #%d: %w", owner.ID, file, fs.ErrNotExist)
	}
	vol.Unlock(file, owner, 0, vfs.MaxOffset)
	m.save(owner, ref, vol)
	return nil
}
