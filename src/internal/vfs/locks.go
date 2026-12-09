package vfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Locks across protocols (ADR-0028). Every protocol's locks on a file live
// here, in memory, by the file's id: SMB's byte-range locks, which Samba
// hands the mount as POSIX locks, and WebDAV's write locks. A lock binds
// every other protocol, as locks do on Windows: an exclusive lock refuses
// others' reads and writes over its range, a shared lock or a WebDAV lock
// their writes, and any lock refuses others' renames and deletes of its
// file, or of a folder it is in. Within a protocol its own server decides
// -- Samba among SMB clients, the WebDAV handler among WebDAV clients --
// so nothing is refused for a lock the same protocol holds.
//
// Who acts is the context's actor's protocol (Actor.Protocol); an actor
// without one is held to every lock. Locks go when their owner releases
// them or they expire, and all of them when the server restarts.

// MaxOffset ends a lock that reaches to the end of the file, however far
// the file grows.
const MaxOffset = math.MaxInt64

// LockKind is what a lock keeps others from.
type LockKind uint8

const (
	// SharedLock refuses others' writes and exclusive locks.
	SharedLock LockKind = iota + 1
	// ExclusiveLock refuses others' reads, writes and locks.
	ExclusiveLock
	// WriteLock, WebDAV's, refuses others' writes and locks, not their
	// reads.
	WriteLock
)

// LockOwner is who holds a lock: a protocol, and one of its clients.
type LockOwner struct {
	Protocol string
	ID       uint64
}

// Lock is a lock on the bytes Start to End of a file, both included.
type Lock struct {
	Owner      LockOwner
	Kind       LockKind
	Start, End int64
	// Expires, if set, is when the lock lapses by itself.
	Expires time.Time
	// Holder says who holds it, for people: a user, a client host.
	Holder string
	// Since is when it was taken; Lock sets it if it is zero.
	Since time.Time
}

// HeldLock is a lock on a file, with the file's id.
type HeldLock struct {
	File int64
	Lock
}

func (l Lock) overlaps(start, end int64) bool { return l.Start <= end && start <= l.End }

func (l Lock) live(now time.Time) bool { return l.Expires.IsZero() || now.Before(l.Expires) }

// conflicts reports whether held keeps want from being granted.
func conflicts(held, want Lock) bool {
	return held.Owner != want.Owner && held.overlaps(want.Start, want.End) &&
		(held.Kind != SharedLock || want.Kind != SharedLock)
}

// maxLocks bounds one file's locks.
const maxLocks = 4096

const lockShards = 32

// ErrTooManyLocks means a file has as many locks as it may have.
var ErrTooManyLocks = errors.New("too many locks on the file")

// lockTable is the lock manager, one per FS: file ids are unique across
// volumes.
type lockTable struct {
	now    func() time.Time
	files  atomic.Int64 // files with locks; none means nothing to check
	shards [lockShards]lockShard
}

type lockShard struct {
	mu    sync.Mutex
	files map[int64]*fileLocks
}

// fileLocks are one file's locks.
type fileLocks struct {
	locks []Lock
	gone  chan struct{} // closed when a lock goes, for those waiting
}

func (t *lockTable) shard(id int64) *lockShard { return &t.shards[uint64(id)%lockShards] }

// signal returns a channel closed when one of the file's locks goes.
func (fl *fileLocks) signal() <-chan struct{} {
	if fl.gone == nil {
		fl.gone = make(chan struct{})
	}
	return fl.gone
}

func (fl *fileLocks) wake() {
	if fl.gone != nil {
		close(fl.gone)
		fl.gone = nil
	}
}

// remove takes owner's locks off the bytes start to end, splitting those
// that reach beyond them. It reports whether anything went.
func (fl *fileLocks) remove(owner LockOwner, start, end int64) bool {
	var kept []Lock
	changed := false
	for _, l := range fl.locks {
		if l.Owner != owner || !l.overlaps(start, end) {
			kept = append(kept, l)
			continue
		}
		changed = true
		if l.Start < start {
			left := l
			left.End = start - 1
			kept = append(kept, left)
		}
		if l.End > end {
			right := l
			right.Start = end + 1
			kept = append(kept, right)
		}
	}
	if changed {
		fl.locks = kept
	}
	return changed
}

// open locks the shard of a file and returns its live locks, nil if it has
// none. The caller unlocks s.
func (t *lockTable) open(id int64) (s *lockShard, fl *fileLocks) {
	s = t.shard(id)
	s.mu.Lock()
	if fl = s.files[id]; fl == nil {
		return s, nil
	}
	now := t.now()
	kept := fl.locks[:0]
	for _, l := range fl.locks {
		if l.live(now) {
			kept = append(kept, l)
		}
	}
	if len(kept) < len(fl.locks) {
		clear(fl.locks[len(kept):])
		fl.locks = kept
		fl.wake()
	}
	if len(fl.locks) == 0 {
		t.drop(s, id, fl)
		return s, nil
	}
	return s, fl
}

// drop forgets a file without locks. Called with s.mu held.
func (t *lockTable) drop(s *lockShard, id int64, fl *fileLocks) {
	fl.wake()
	delete(s.files, id)
	t.files.Add(-1)
}

func (t *lockTable) lock(ctx context.Context, id int64, l Lock, wait bool) error {
	if l.Start < 0 || l.End < l.Start || l.Kind < SharedLock || l.Kind > WriteLock {
		return fs.ErrInvalid
	}
	if l.Since.IsZero() {
		l.Since = t.now()
	}
	for {
		s, fl := t.open(id)
		var conflict bool
		if fl != nil {
			for _, h := range fl.locks {
				if conflicts(h, l) {
					conflict = true
					break
				}
			}
		}
		if !conflict {
			if fl == nil {
				if s.files == nil {
					s.files = map[int64]*fileLocks{}
				}
				fl = &fileLocks{}
				s.files[id] = fl
				t.files.Add(1)
			}
			if len(fl.locks)+2 > maxLocks {
				s.mu.Unlock()
				return ErrTooManyLocks
			}
			// The owner's own locks over the range give way to the new one,
			// as POSIX locks do: a shared lock over an exclusive one turns
			// it shared.
			if fl.remove(l.Owner, l.Start, l.End) {
				fl.wake()
			}
			fl.locks = append(fl.locks, l)
			s.mu.Unlock()
			return nil
		}
		if !wait {
			s.mu.Unlock()
			return ErrLockConflict
		}
		ch := fl.signal()
		s.mu.Unlock()
		// A lock in the way may also expire; look again now and then.
		select {
		case <-ch:
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (t *lockTable) unlock(id int64, owner LockOwner, start, end int64) {
	if t.files.Load() == 0 {
		return
	}
	s, fl := t.open(id)
	defer s.mu.Unlock()
	if fl == nil || !fl.remove(owner, start, end) {
		return
	}
	fl.wake()
	if len(fl.locks) == 0 {
		t.drop(s, id, fl)
	}
}

// check refuses I/O by protocol on the bytes start to end -- a write if
// write is set -- that another protocol's lock forbids.
func (t *lockTable) check(id int64, protocol string, start, end int64, write bool) error {
	if t.files.Load() == 0 || end < start {
		return nil
	}
	s, fl := t.open(id)
	defer s.mu.Unlock()
	if fl != nil {
		for _, l := range fl.locks {
			if l.Owner.Protocol != protocol && l.overlaps(start, end) && (write || l.Kind == ExclusiveLock) {
				return ErrLockConflict
			}
		}
	}
	return nil
}

// heldOther reports whether a protocol other than protocol holds a lock on
// the file.
func (t *lockTable) heldOther(id int64, protocol string) bool {
	if t.files.Load() == 0 {
		return false
	}
	s, fl := t.open(id)
	defer s.mu.Unlock()
	if fl != nil {
		for _, l := range fl.locks {
			if l.Owner.Protocol != protocol {
				return true
			}
		}
	}
	return false
}

// lockedByOthers lists the files with a lock held by a protocol other than
// protocol.
func (t *lockTable) lockedByOthers(protocol string) []int64 {
	if t.files.Load() == 0 {
		return nil
	}
	var ids []int64
	for i := range t.shards {
		s := &t.shards[i]
		s.mu.Lock()
		var candidates []int64
		for id := range s.files {
			candidates = append(candidates, id)
		}
		s.mu.Unlock()
		for _, id := range candidates {
			if t.heldOther(id, protocol) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// all lists every live lock, by file.
func (t *lockTable) all() []HeldLock {
	if t.files.Load() == 0 {
		return nil
	}
	var out []HeldLock
	for i := range t.shards {
		s := &t.shards[i]
		s.mu.Lock()
		var ids []int64
		for id := range s.files {
			ids = append(ids, id)
		}
		s.mu.Unlock()
		for _, id := range ids {
			out = append(out, t.of(id)...)
		}
	}
	return out
}

// of lists a file's live locks.
func (t *lockTable) of(id int64) []HeldLock {
	if t.files.Load() == 0 {
		return nil
	}
	s, fl := t.open(id)
	defer s.mu.Unlock()
	if fl == nil {
		return nil
	}
	out := make([]HeldLock, len(fl.locks))
	for i, l := range fl.locks {
		out[i] = HeldLock{File: id, Lock: l}
	}
	return out
}

// Locks lists every lock held on the filesystem's files, by every
// protocol (ADR-0030).
func (f *FS) Locks() []HeldLock { return f.filelocks.all() }

// ---- The volume's side ------------------------------------------------------

// Lock takes a lock on the file with id id (Entry.ID). The owner's own
// locks over the range give way to it, as POSIX locks do; anyone else's
// that conflict -- any exclusive or WebDAV lock, or a shared one when l is
// not shared -- refuse it with ErrLockConflict or, if wait is set, make it
// wait until they go or ctx ends. A snapshot's files take locks without
// effect: nobody can change them.
func (v *Volume) Lock(ctx context.Context, id int64, l Lock, wait bool) error {
	if v.at != nil {
		return nil
	}
	if err := v.fs.filelocks.lock(ctx, id, l, wait); err != nil {
		return &fs.PathError{Op: "lock", Path: fmt.Sprintf("#%d", id), Err: err}
	}
	return nil
}

// Unlock releases owner's locks on the bytes start to end of the file with
// id id, splitting any that reach beyond them; Unlock(id, owner, 0,
// MaxOffset) releases them all.
func (v *Volume) Unlock(id int64, owner LockOwner, start, end int64) {
	if v.at == nil {
		v.fs.filelocks.unlock(id, owner, start, end)
	}
}

// LockGone returns a channel closed once one of the locks on the file with
// id id goes -- released, given way to, or found lapsed -- and closed
// already if the file has none: a lock refused may then be free. NFSv4
// clients waiting for one are told so (ADR-0043). A lock that lapses is
// found when the file's locks are next looked at, as by another call.
func (v *Volume) LockGone(id int64) <-chan struct{} {
	t := &v.fs.filelocks
	if v.at == nil && t.files.Load() != 0 {
		s, fl := t.open(id)
		defer s.mu.Unlock()
		if fl != nil {
			return fl.signal()
		}
	}
	return closedSignal
}

// closedSignal is a closed channel: there is nothing to wait for.
var closedSignal = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// Conflict returns a lock someone other than l's owner holds that would
// refuse l -- as Lock would -- and false if there is none.
func (v *Volume) Conflict(id int64, l Lock) (Lock, bool) {
	for _, h := range v.FileLocks(id) {
		if conflicts(h, l) {
			return h, true
		}
	}
	return Lock{}, false
}

// FileLocks lists the locks on the file with id id.
func (v *Volume) FileLocks(id int64) []Lock {
	if v.at != nil {
		return nil
	}
	held := v.fs.filelocks.of(id)
	out := make([]Lock, len(held))
	for i, h := range held {
		out[i] = h.Lock
	}
	return out
}

// TestLock returns a lock someone other than l's owner holds that would
// refuse I/O of l's kind over l's range -- a read for a shared lock, a
// write otherwise -- and false if there is none. A WebDAV lock refuses
// writes, not reads.
func (v *Volume) TestLock(id int64, l Lock) (Lock, bool) {
	t := &v.fs.filelocks
	if v.at != nil || t.files.Load() == 0 {
		return Lock{}, false
	}
	s, fl := t.open(id)
	defer s.mu.Unlock()
	if fl != nil {
		for _, h := range fl.locks {
			if h.Owner != l.Owner && h.overlaps(l.Start, l.End) && (l.Kind != SharedLock || h.Kind == ExclusiveLock) {
				return h, true
			}
		}
	}
	return Lock{}, false
}

// CheckLocks returns ErrLockConflict if another protocol's lock refuses
// ctx's actor reading -- or, with write, writing -- the bytes start to end
// of the file with id id: what reads and writes through a handle would
// meet, for protocols that must answer before they read.
func (v *Volume) CheckLocks(ctx context.Context, id, start, end int64, write bool) error {
	if v.at != nil {
		return nil
	}
	return v.fs.filelocks.check(id, ActorOf(ctx).Protocol, start, end, write)
}

// mayRemove refuses ctx's actor renaming or deleting n, found at p, while
// another protocol holds a lock on it or, for a directory, on anything
// below it.
func (v *Volume) mayRemove(ctx context.Context, n meta.Inode, p string) error {
	t := &v.fs.filelocks
	if t.files.Load() == 0 {
		return nil
	}
	protocol := ActorOf(ctx).Protocol
	if n.Kind != meta.Dir {
		if t.heldOther(n.ID, protocol) {
			return ErrLockConflict
		}
		return nil
	}
	for _, id := range t.lockedByOthers(protocol) {
		ps, err := v.PathsOf(ctx, id)
		if err != nil {
			continue // gone, or in another volume
		}
		for _, q := range ps {
			if p == "/" || strings.HasPrefix(q, p+"/") {
				return ErrLockConflict
			}
		}
	}
	return nil
}

// ---- Changes ------------------------------------------------------------------

// Change tells of a change, after it is made, for caches outside the
// package: the mount's kernel caches (ADR-0028).
type Change struct {
	// Protocol is the protocol of the actor who made it.
	Protocol string
	// Inode is the file or directory whose attributes changed -- and its
	// content too, if Content is set -- or that is gone; 0 for none.
	Inode   int64
	Content bool
	// Dir and Name are the directory entry that appeared, went or now
	// names something else; Dir is 0 for none.
	Dir  int64
	Name string
	// Removed reports that Dir's entry Name went: a name of Inode, which
	// IsDir says is a directory. Gone reports that Inode went with it, for
	// good: a directory, or a file's last name.
	Removed, IsDir, Gone bool
	// OldDir and OldName are, for a rename, the entry's old name: Dir and
	// Name are its new one, and Inode the entry (ADR-0030).
	OldDir  int64
	OldName string
}

// unlinked is the change of n's name going.
func unlinked(n meta.Inode) Change {
	return Change{Dir: n.Parent, Name: n.Name, Inode: n.ID, Removed: true, IsDir: n.Kind == meta.Dir, Gone: n.Kind == meta.Dir || n.Links <= 1}
}

// feed hands changes to those who watch.
type feed struct {
	mu   sync.Mutex
	next int
	fns  map[int]func(Change)
	list atomic.Pointer[[]func(Change)]
}

// Watch calls fn with every change to a volume of the filesystem, after it
// is made, on the goroutine that made it; fn must return quickly. Changes
// to many entries at once -- a volume deleted, a namespace imported -- are
// not told. The returned function stops the calls.
func (f *FS) Watch(fn func(Change)) (stop func()) {
	f.feed.mu.Lock()
	defer f.feed.mu.Unlock()
	if f.feed.fns == nil {
		f.feed.fns = map[int]func(Change){}
	}
	id := f.feed.next
	f.feed.next++
	f.feed.fns[id] = fn
	f.feed.publish()
	return func() {
		f.feed.mu.Lock()
		defer f.feed.mu.Unlock()
		delete(f.feed.fns, id)
		f.feed.publish()
	}
}

// publish makes the watchers' list current. Called with mu held.
func (fd *feed) publish() {
	list := make([]func(Change), 0, len(fd.fns))
	for i := range fd.next {
		if fn, ok := fd.fns[i]; ok {
			list = append(list, fn)
		}
	}
	fd.list.Store(&list)
}

// tell hands the changes made with ctx to the watchers.
func (f *FS) tell(ctx context.Context, cs ...Change) {
	l := f.feed.list.Load()
	if l == nil || len(*l) == 0 {
		return
	}
	protocol := ActorOf(ctx).Protocol
	for _, c := range cs {
		c.Protocol = protocol
		for _, fn := range *l {
			fn(c)
		}
	}
}
