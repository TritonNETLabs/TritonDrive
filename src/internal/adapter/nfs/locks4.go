package nfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"slices"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// NFSv4 clients' byte-range locks (ADR-0031) live in the volumes' lock
// table, as NLM's do, under the protocol "nfs": NFSv3 and NFSv4 clients'
// locks bind each other, and other protocols', as any lock does
// (ADR-0028). An owner is the client's name for itself and its lock
// owner's, hashed (nfsv4.LockOwnerOf): both outlive a restart of the
// server, so a client reclaims its locks under the same owner.
//
// Locks are saved through the Keeper, as "nfs4" records, and held again
// when the server starts; the clients that held them then have a grace
// period to reclaim them, after which those not reclaimed go.

// keeper4 names NFSv4's records in the Keeper.
const keeper4 = "nfs4"

// locks4 is the nfsv4 server's Locker.
type locks4 struct {
	h      *handler
	keeper adapter.LockKeeper
	srv    *nfsv4.Server

	mu       sync.Mutex
	holders  map[uint64]*holder4
	restored map[uint64]bool // owners whose locks were held again at start, until reclaimed
}

var _ nfsv4.Locker = (*locks4)(nil)

// holder4 is an NFSv4 lock owner holding locks.
type holder4 struct {
	client []byte // the client's name for itself
	holder string
	files  map[fileRef]held4
}

// held4 is a file an owner holds locks on.
type held4 struct {
	vol *vfs.Volume
	fh  []byte
}

func newLocks4(h *handler, keeper adapter.LockKeeper) *locks4 {
	return &locks4{h: h, keeper: keeper, holders: map[uint64]*holder4{}, restored: map[uint64]bool{}}
}

// target finds the file a handle names, for a client that may use its
// share. A snapshot's files take locks without effect: nil volume.
func (k *locks4) target(r *nfsv4.Request, fh nfsv4.FileHandle) (*vfs.Volume, fileRef, error) {
	if isRoot(fh) {
		return nil, fileRef{}, nfsv4.ErrIsDir
	}
	hd, ok := decodeAnyHandle(fh)
	if !ok {
		return nil, fileRef{}, nfsv4.ErrBadHandle
	}
	addr, ok := clientAddr(r)
	if !ok {
		return nil, fileRef{}, nfsv4.ErrStale
	}
	g, err := k.h.grantAt(r.Context(), addr, "", hd.share)
	if errors.Is(err, adapter.ErrDenied) {
		return nil, fileRef{}, nfsv4.ErrStale
	}
	if err != nil {
		return nil, fileRef{}, err
	}
	if hd.folder || hd.snap != 0 {
		return nil, fileRef{}, nil
	}
	if _, err := g.Volume.PathIn(r.Context(), hd.inode, g.Root); err != nil {
		return nil, fileRef{}, nfsv4.ErrStale
	}
	return g.Volume, fileRef{g.Volume.ID(), hd.inode}, nil
}

// span is a lock's bytes, both ends included.
func span(off, length uint64) (start, end int64, err error) {
	if off > math.MaxInt64 {
		return 0, 0, nfsv4.ErrBadRange
	}
	start, end = int64(off), vfs.MaxOffset
	if length != ^uint64(0) && length-1 <= uint64(math.MaxInt64)-off {
		end = start + int64(length-1)
	}
	return start, end, nil
}

func (k *locks4) want(l nfsv4.Lock) (vfs.Lock, error) {
	start, end, err := span(l.Offset, l.Length)
	return vfs.Lock{Owner: vfs.LockOwner{Protocol: lockProtocol, ID: l.Owner}, Kind: kindOf(l.Write), Start: start, End: end, Holder: l.Holder}, err
}

// denied describes a lock in the way, for the client.
func denied(h vfs.Lock) *nfsv4.LockDenied {
	d := &nfsv4.LockDenied{Offset: uint64(h.Start), Length: ^uint64(0), Write: h.Kind != vfs.SharedLock, Holder: h.Holder}
	if h.End != vfs.MaxOffset {
		d.Length = uint64(h.End-h.Start) + 1
	}
	if h.Owner.Protocol == lockProtocol {
		d.Owner = h.Owner.ID
	}
	if d.Holder == "" {
		d.Holder = h.Owner.Protocol
	}
	return d
}

// Lock implements nfsv4.Locker.
func (k *locks4) Lock(r *nfsv4.Request, fh nfsv4.FileHandle, l nfsv4.Lock) (*nfsv4.LockDenied, error) {
	vol, ref, err := k.target(r, fh)
	if vol == nil {
		return nil, err
	}
	want, err := k.want(l)
	if err != nil {
		return nil, err
	}
	if err := vol.Lock(r.Context(), ref.File, want, false); err != nil {
		if !errors.Is(err, vfs.ErrLockConflict) {
			return nil, err4(err)
		}
		if h, ok := vol.Conflict(ref.File, want); ok {
			return denied(h), nil
		}
		return &nfsv4.LockDenied{Offset: l.Offset, Length: l.Length, Write: true}, nil // gone meanwhile
	}
	var client []byte
	if r.Client != nil {
		client = r.Client.OwnerID
	}
	k.mu.Lock()
	hd := k.holders[l.Owner]
	if hd == nil {
		hd = &holder4{client: slices.Clone(client), holder: l.Holder, files: map[fileRef]held4{}}
		k.holders[l.Owner] = hd
	}
	hd.files[ref] = held4{vol, slices.Clone(fh)}
	if l.Reclaim {
		delete(k.restored, l.Owner)
	}
	k.mu.Unlock()
	k.save(l.Owner, ref)
	return nil, nil
}

// TestLock implements nfsv4.Locker.
func (k *locks4) TestLock(r *nfsv4.Request, fh nfsv4.FileHandle, l nfsv4.Lock) (*nfsv4.LockDenied, error) {
	vol, ref, err := k.target(r, fh)
	if vol == nil {
		return nil, err
	}
	want, err := k.want(l)
	if err != nil {
		return nil, err
	}
	if h, ok := vol.Conflict(ref.File, want); ok {
		return denied(h), nil
	}
	return nil, nil
}

// Unlock implements nfsv4.Locker.
func (k *locks4) Unlock(r *nfsv4.Request, fh nfsv4.FileHandle, owner uint64, off, length uint64) error {
	vol, ref, err := k.target(r, fh)
	if vol == nil {
		return err
	}
	start, end, err := span(off, length)
	if err != nil {
		return err
	}
	vol.Unlock(ref.File, vfs.LockOwner{Protocol: lockProtocol, ID: owner}, start, end)
	k.save(owner, ref)
	return nil
}

// WatchLocks implements nfsv4.LockWatcher: a client waiting for a lock is
// told once one of the file's locks goes, whichever protocol held it
// (ADR-0043).
func (k *locks4) WatchLocks(r *nfsv4.Request, fh nfsv4.FileHandle) (func() <-chan struct{}, error) {
	vol, ref, err := k.target(r, fh)
	if vol == nil {
		if err == nil {
			err = nfsv4.ErrInval // a snapshot's file: nothing to wait for
		}
		return nil, err
	}
	return func() <-chan struct{} { return vol.LockGone(ref.File) }, nil
}

// held finds the file fh names among owner's.
func (k *locks4) held(fh nfsv4.FileHandle, owner uint64) (fileRef, *vfs.Volume, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if hd := k.holders[owner]; hd != nil {
		for ref, f := range hd.files {
			if slices.Equal(f.fh, fh) {
				return ref, f.vol, true
			}
		}
	}
	return fileRef{}, nil, false
}

// Holds implements nfsv4.Locker.
func (k *locks4) Holds(fh nfsv4.FileHandle, owner uint64) bool {
	ref, vol, ok := k.held(fh, owner)
	if !ok {
		return false
	}
	return slices.ContainsFunc(vol.FileLocks(ref.File), func(l vfs.Lock) bool {
		return l.Owner == vfs.LockOwner{Protocol: lockProtocol, ID: owner}
	})
}

// Forget implements nfsv4.Locker.
func (k *locks4) Forget(fh nfsv4.FileHandle, owner uint64) {
	ref, vol, ok := k.held(fh, owner)
	if !ok {
		return
	}
	vol.Unlock(ref.File, vfs.LockOwner{Protocol: lockProtocol, ID: owner}, 0, vfs.MaxOffset)
	k.save(owner, ref)
}

// lockRecord4 is an owner's locks on a file, as saved. Volume is the
// volume's name when it was saved; a rename rewrites it (ADR-0052).
type lockRecord4 struct {
	Volume string     `json:"volume"`
	File   int64      `json:"file"`
	Handle []byte     `json:"handle"`
	Owner  uint64     `json:"owner,string"`
	Client []byte     `json:"client"`
	Holder string     `json:"holder"`
	Locks  []vfs.Lock `json:"locks"`
}

func recordKey4(owner uint64, ref fileRef) string {
	return fmt.Sprintf("%d:%d:%x", ref.Volume, ref.File, owner)
}

// save saves an owner's locks on a file as they are now; with none left,
// it forgets the file, and the owner once it has no files.
func (k *locks4) save(owner uint64, ref fileRef) {
	k.mu.Lock()
	hd := k.holders[owner]
	var f held4
	if hd != nil {
		f = hd.files[ref]
	}
	k.mu.Unlock()
	if f.vol == nil {
		return
	}
	var mine []vfs.Lock
	for _, l := range f.vol.FileLocks(ref.File) {
		if l.Owner == (vfs.LockOwner{Protocol: lockProtocol, ID: owner}) {
			mine = append(mine, l)
		}
	}
	k.mu.Lock()
	if len(mine) == 0 {
		delete(hd.files, ref)
		if len(hd.files) == 0 && k.holders[owner] == hd {
			delete(k.holders, owner)
		}
	}
	rec := lockRecord4{Volume: f.vol.Name(), File: ref.File, Handle: f.fh, Owner: owner, Client: hd.client, Holder: hd.holder, Locks: mine}
	k.mu.Unlock()
	if k.keeper == nil {
		return
	}
	if len(mine) == 0 {
		k.keeper.SaveLock(keeper4, recordKey4(owner, ref), nil)
		return
	}
	data, _ := json.Marshal(rec)
	k.keeper.SaveLock(keeper4, recordKey4(owner, ref), data)
}

// restore holds the saved locks again, finding their volumes with volume,
// and returns the clients that held them, for the grace period.
func (k *locks4) restore(ctx context.Context, volume func(string) (*vfs.Volume, error)) ([][]byte, error) {
	if k.keeper == nil {
		return nil, nil
	}
	saved, err := k.keeper.SavedLocks(ctx, keeper4)
	if err != nil {
		return nil, fmt.Errorf("nfs: restoring NFSv4 locks: %w", err)
	}
	var (
		problems []error
		clients  [][]byte
	)
	for key, data := range saved {
		var rec lockRecord4
		if err := json.Unmarshal(data, &rec); err != nil {
			k.keeper.SaveLock(keeper4, key, nil)
			continue
		}
		vol, err := volume(rec.Volume)
		if errors.Is(err, fs.ErrNotExist) {
			k.keeper.SaveLock(keeper4, key, nil)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("nfs: restoring NFSv4 locks: %w", err)
		}
		owner := vfs.LockOwner{Protocol: lockProtocol, ID: rec.Owner}
		for _, l := range rec.Locks {
			l.Owner = owner
			if err := vol.Lock(ctx, rec.File, l, false); err != nil {
				problems = append(problems, fmt.Errorf("nfs: %s's lock on %s #%d: %w", rec.Holder, rec.Volume, rec.File, err))
			}
		}
		k.mu.Lock()
		hd := k.holders[rec.Owner]
		if hd == nil {
			hd = &holder4{client: rec.Client, holder: rec.Holder, files: map[fileRef]held4{}}
			k.holders[rec.Owner] = hd
		}
		ref := fileRef{vol.ID(), rec.File}
		hd.files[ref] = held4{vol, rec.Handle}
		k.restored[rec.Owner] = true
		k.mu.Unlock()
		if nk := recordKey4(rec.Owner, ref); nk != key {
			// Saved under a key of another form, by an earlier version.
			k.keeper.SaveLock(keeper4, key, nil)
			k.keeper.SaveLock(keeper4, nk, data)
		}
		if !slices.ContainsFunc(clients, func(c []byte) bool { return slices.Equal(c, rec.Client) }) {
			clients = append(clients, rec.Client)
		}
	}
	return clients, errors.Join(problems...)
}

// endGrace releases the locks held again at start that their clients did
// not reclaim.
func (k *locks4) endGrace() {
	type gone struct {
		owner uint64
		ref   fileRef
		vol   *vfs.Volume
	}
	var drop []gone
	k.mu.Lock()
	for owner := range k.restored {
		if hd := k.holders[owner]; hd != nil {
			for ref, f := range hd.files {
				drop = append(drop, gone{owner, ref, f.vol})
			}
		}
	}
	k.restored = map[uint64]bool{}
	k.mu.Unlock()
	for _, g := range drop {
		g.vol.Unlock(g.ref.File, vfs.LockOwner{Protocol: lockProtocol, ID: g.owner}, 0, vfs.MaxOffset)
		k.save(g.owner, g.ref)
	}
	if len(drop) > 0 {
		k.h.cfg.Logger.Info("nfs: NFSv4 locks not reclaimed after the restart released", "locks", len(drop))
	}
}

// release drops an owner's locks on a file, for an administrator, and the
// client's state for them.
func (k *locks4) release(file int64, owner uint64) error {
	k.mu.Lock()
	var (
		ref fileRef
		f   held4
	)
	if hd := k.holders[owner]; hd != nil {
		for r, x := range hd.files {
			if r.File == file {
				ref, f = r, x
			}
		}
	}
	k.mu.Unlock()
	if f.vol == nil {
		return fmt.Errorf("nfs: no lock of %d on #%d: %w", owner, file, fs.ErrNotExist)
	}
	f.vol.Unlock(file, vfs.LockOwner{Protocol: lockProtocol, ID: owner}, 0, vfs.MaxOffset)
	k.save(owner, ref)
	if k.srv != nil {
		k.srv.RevokeLocks(f.fh, owner)
	}
	return nil
}
