// TritonDrive: a client waiting for a lock is told when it may be free
// (CB_NOTIFY_LOCK, RFC 8881 section 20.11), whoever held it (ADR-0043).
// Without it, Linux's client asks again, backing off to 30 s.

package nfsv4

import (
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/internal/xdr"
)

// openResultMayNotifyLock is OPEN4_RESULT_MAY_NOTIFY_LOCK: the server may
// tell the client when a lock it waits for may be free.
const openResultMayNotifyLock = 0x20

// LockWatcher is an optional interface for a Locker: it says when a lock
// on a file goes, however it goes -- the server's own unlocks, and those
// of whoever else takes the FS's locks -- so a client waiting for a lock
// is told to try again (CB_NOTIFY_LOCK) instead of asking again later.
type LockWatcher interface {
	// WatchLocks returns a function the server calls after the request,
	// from its own work, for a channel closed once one of fh's locks goes:
	// released, or lapsed. It is closed already if fh has none.
	WatchLocks(r *Request, fh FileHandle) (gone func() <-chan struct{}, err error)
}

// maxLockWaits bounds the waiting locks a client is told of. Beyond them,
// it asks again by itself, as without notices.
const maxLockWaits = 256

// lockWaitKey is a waiting lock: its client, lock owner and file.
type lockWaitKey struct {
	client uint64
	owner  string
	fh     string
}

// lockWait is a client's refused blocking lock (READW_LT or WRITEW_LT),
// whose client is told once one of its file's locks goes.
type lockWait struct {
	key    lockWaitKey
	client *client
	until  time.Time     // forgotten after; guarded by the state manager's lock
	stop   chan struct{} // closed when forgotten other than by its notice
}

// openResultFlags are OPEN's result flags.
func (cp *compound) openResultFlags() uint32 {
	flags := uint32(openResultLocktypePOSIX)
	if _, ok := cp.s.FS.(LockWatcher); ok && cp.minor >= 1 {
		flags |= openResultMayNotifyLock
	}
	return flags
}

// noteLockWait records that the compound's client waits for its lock
// owner's lock on the current file, refused. It is kept for the lease
// time, or until the lock is granted, and each refusal keeps it longer.
func (cp *compound) noteLockWait(owner []byte) {
	w, ok := cp.s.FS.(LockWatcher)
	if !ok || cp.minor < 1 {
		return
	}
	m := cp.m
	key := lockWaitKey{client: cp.cl.id, owner: string(owner), fh: string(cp.curFH)}
	until := time.Now().Add(m.s.LeaseTime)
	m.mu.Lock()
	if lw := m.lockWaits[key]; lw != nil {
		lw.until = until
		m.mu.Unlock()
		return
	}
	full := len(cp.cl.lockWaits) >= maxLockWaits
	m.mu.Unlock()
	if full {
		return
	}
	gone, err := w.WatchLocks(&cp.req, cp.curFH)
	if err != nil {
		return
	}
	if !m.s.addWork() {
		return // server closed
	}
	lw := &lockWait{key: key, client: cp.cl, until: until, stop: make(chan struct{})}
	m.mu.Lock()
	if m.lockWaits[key] != nil || m.clients[cp.cl.id] != cp.cl {
		// Another refusal recorded it meanwhile, or the client went.
		m.mu.Unlock()
		m.s.wg.Done()
		return
	}
	m.lockWaits[key] = lw
	cp.cl.lockWaits[lw] = true
	m.mu.Unlock()
	go func() {
		defer m.s.wg.Done()
		m.awaitLock(lw, gone)
	}()
}

// lockGranted forgets the wait of the compound's client for its lock
// owner's lock on the current file, now granted.
func (cp *compound) lockGranted(owner []byte) {
	m := cp.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.lockWaits) == 0 {
		return
	}
	if lw := m.lockWaits[lockWaitKey{client: cp.cl.id, owner: string(owner), fh: string(cp.curFH)}]; lw != nil {
		m.forgetLockWaitLocked(lw)
		close(lw.stop)
	}
}

// forgetLockWaitLocked forgets lw.
func (m *stateManager) forgetLockWaitLocked(lw *lockWait) {
	delete(m.lockWaits, lw.key)
	delete(lw.client.lockWaits, lw)
}

// awaitLock waits for one of lw's file's locks to go, then tells its
// client. Each second it asks for the channel again, which notices locks
// that lapsed.
func (m *stateManager) awaitLock(lw *lockWait, gone func() <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-gone():
			m.mu.Lock()
			current := m.lockWaits[lw.key] == lw
			if current {
				m.forgetLockWaitLocked(lw)
			}
			m.mu.Unlock()
			if current {
				m.notifyLock(lw)
			}
			return
		case <-lw.stop:
			return
		case <-m.s.ctx.Done():
			return
		case now := <-t.C:
			m.mu.Lock()
			expired := now.After(lw.until)
			if expired && m.lockWaits[lw.key] == lw {
				m.forgetLockWaitLocked(lw)
			}
			m.mu.Unlock()
			if expired {
				return
			}
		}
	}
}

// notifyLock sends CB_NOTIFY_LOCK for lw, naming its file and its lock
// owner as the client gave them: Linux's client wakes the waiter whose
// owner and file match. A client without a backchannel, or one that does
// not answer, asks again by itself.
func (m *stateManager) notifyLock(lw *lockWait) {
	ctx := m.s.ctx
	for attempt := 0; attempt < 3; attempt++ {
		m.mu.Lock()
		sess := m.clientBackchannelLocked(lw.client)
		m.mu.Unlock()
		if sess == nil {
			return
		}
		st, err := m.callback(ctx, sess, nil, func(e *xdr.Encoder) {
			e.Uint32(uint32(CBOpNotifyLock))
			e.Opaque([]byte(lw.key.fh))
			e.Uint64(lw.key.client) // lock_owner4's clientid
			e.Opaque([]byte(lw.key.owner))
		})
		if err == nil && st != ErrDelay {
			m.s.stats.lockNotices.Add(1)
			if st != OK {
				m.s.debugf("nfsv4: CB_NOTIFY_LOCK to client %#x: %v", lw.key.client, st)
			}
			return
		}
		t := time.NewTimer(100 * time.Millisecond)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return
		}
	}
}
