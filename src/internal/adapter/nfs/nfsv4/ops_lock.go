// TritonDrive: byte-range locks that conflict, through the FS's Locker.
// Upstream granted every lock, as locks on read-only files never conflict.

package nfsv4

import (
	"bytes"
	"hash/fnv"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/internal/xdr"
)

// LockOwnerOf is the Locker's name for a lock owner: the client's name for
// itself (ClientInfo.OwnerID) and the lock owner's, which both outlive a
// server restart, hashed together.
func LockOwnerOf(client, owner []byte) uint64 {
	h := fnv.New64a()
	h.Write(client)
	h.Write([]byte{0})
	h.Write(owner)
	return h.Sum64()
}

// checkLockRange validates a lock range.
func checkLockRange(off, length uint64) Status {
	if length == 0 {
		return ErrInval
	}
	if length != ^uint64(0) && off+length < off {
		return ErrInval
	}
	return OK
}

// holder says who a lock's client is, for people.
func (cp *compound) holder() string {
	name := cp.req.Cred.MachineName
	if name == "" {
		name = cp.req.RemoteAddr.String()
	}
	return name + " over NFSv4"
}

// opLock implements LOCK (RFC 8881 section 18.10).
func (cp *compound) opLock(d *xdr.Decoder, e *xdr.Encoder) Status {
	lockType := d.Uint32()
	reclaim := d.Bool()
	off := d.Uint64()
	length := d.Uint64()
	newOwner := d.Bool()
	var (
		openSID, lockSID stateID
		lockOwner        []byte
	)
	if newOwner {
		d.Uint32() // open seqid
		openSID = decodeStateID(d)
		d.Uint32() // lock seqid
		d.Uint64() // lock owner's client ID
		lockOwner = d.Opaque(maxOpaque)
	} else {
		lockSID = decodeStateID(d)
		d.Uint32() // lock seqid
	}
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	var write bool
	switch lockType {
	case lockTypeRead, lockTypeReadW:
	case lockTypeWrite, lockTypeWriteW:
		write = true
	default:
		return ErrInval
	}
	if st := checkLockRange(off, length); st != OK {
		return st
	}

	// Find the open, or the lock state, the lock is taken under.
	m := cp.m
	cl := cp.cl
	m.mu.Lock()
	var (
		o *openState
		l *lockState
	)
	if newOwner {
		st, status := m.lookupStateLocked(cl, openSID, cp.curSID)
		if status != OK {
			m.mu.Unlock()
			return status
		}
		var ok bool
		o, ok = st.(*openState)
		if !ok || !bytes.Equal(o.fh, cp.curFH) {
			m.mu.Unlock()
			return ErrBadStateID
		}
		l = cl.locks[lockKey{owner: string(lockOwner), fh: o.key.fh}]
	} else {
		st, status := m.lookupStateLocked(cl, lockSID, cp.curSID)
		if status != OK {
			m.mu.Unlock()
			return status
		}
		var ok bool
		l, ok = st.(*lockState)
		if !ok || !bytes.Equal(l.open.fh, cp.curFH) {
			m.mu.Unlock()
			return ErrBadStateID
		}
		o, lockOwner = l.open, []byte(l.key.owner)
	}
	// A lock needs the access it guards, as POSIX's need the descriptor's.
	if (write && o.access&shareAccessWrite == 0) || (!write && o.access&shareAccessRead == 0) {
		m.mu.Unlock()
		return ErrOpenMode
	}
	if reclaim && !m.mayReclaimLocked(cl) {
		m.mu.Unlock()
		return ErrNoGrace
	}
	owner := LockOwnerOf(cl.info.OwnerID, lockOwner)
	m.mu.Unlock()

	if lk, ok := cp.s.FS.(Locker); ok {
		denied, err := lk.Lock(&cp.req, cp.curFH, Lock{Owner: owner, Holder: cp.holder(), Write: write, Offset: off, Length: length, Reclaim: reclaim})
		if err != nil {
			return cp.fsErr("Lock", err)
		}
		if denied != nil {
			if lockType == lockTypeReadW || lockType == lockTypeWriteW {
				// A blocking lock: its client waits, and is told
				// when the file's locks change (notify_lock.go).
				cp.noteLockWait(lockOwner)
			}
			cp.encodeDenied(e, denied)
			return ErrDenied
		}
		cp.lockGranted(lockOwner)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if l == nil {
		key := lockKey{owner: string(lockOwner), fh: o.key.fh}
		l = cl.locks[key]
		if l == nil {
			if cl.opens[o.key] != o {
				// The file was closed meanwhile; its locks went with it.
				return ErrBadStateID
			}
			l = &lockState{
				other:  m.newOther(),
				client: cl,
				key:    key,
				open:   o,
				owner:  owner,
			}
			cl.locks[key] = l
			m.states[l.other] = l
			o.locks[l] = true
		}
	}
	l.seqid++
	nsid := stateID{seqid: l.seqid, other: l.other}
	cp.curSID = &nsid
	encodeStateID(e, nsid)
	return OK
}

// encodeDenied encodes a LOCK4denied: the lock in the way and its owner,
// by its NFSv4 client's name if it is one's, or else by who holds it.
func (cp *compound) encodeDenied(e *xdr.Encoder, dn *LockDenied) {
	var (
		clientID uint64
		name     = []byte(dn.Holder)
	)
	if dn.Owner != 0 {
		m := cp.m
		m.mu.Lock()
	find:
		for _, cl := range m.clients {
			for _, l := range cl.locks {
				if l.owner == dn.Owner {
					clientID, name = cl.id, []byte(l.key.owner)
					break find
				}
			}
		}
		m.mu.Unlock()
	}
	if len(name) > maxOpaque {
		name = name[:maxOpaque]
	}
	e.Uint64(dn.Offset)
	e.Uint64(dn.Length)
	if dn.Write {
		e.Uint32(lockTypeWrite)
	} else {
		e.Uint32(lockTypeRead)
	}
	e.Uint64(clientID)
	e.Opaque(name)
}

// opLockT implements LOCKT (RFC 8881 section 18.11).
func (cp *compound) opLockT(d *xdr.Decoder, e *xdr.Encoder) Status {
	lockType := d.Uint32()
	off := d.Uint64()
	length := d.Uint64()
	d.Uint64() // lock owner's client ID; the session's is used instead
	lockOwner := d.Opaque(maxOpaque)
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	if lockType < lockTypeRead || lockType > lockTypeWriteW {
		return ErrInval
	}
	if st := checkLockRange(off, length); st != OK {
		return st
	}
	lk, ok := cp.s.FS.(Locker)
	if !ok {
		return OK
	}
	write := lockType == lockTypeWrite || lockType == lockTypeWriteW
	denied, err := lk.TestLock(&cp.req, cp.curFH, Lock{Owner: LockOwnerOf(cp.cl.info.OwnerID, lockOwner), Write: write, Offset: off, Length: length})
	if err != nil {
		return cp.fsErr("TestLock", err)
	}
	if denied != nil {
		cp.encodeDenied(e, denied)
		return ErrDenied
	}
	return OK
}

// opLockU implements LOCKU (RFC 8881 section 18.12).
func (cp *compound) opLockU(d *xdr.Decoder, e *xdr.Encoder) Status {
	d.Uint32() // lock type
	d.Uint32() // seqid
	sid := decodeStateID(d)
	off := d.Uint64()
	length := d.Uint64()
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	if st := checkLockRange(off, length); st != OK {
		return st
	}
	m := cp.m
	m.mu.Lock()
	st, status := m.lookupStateLocked(cp.cl, sid, cp.curSID)
	if status != OK {
		m.mu.Unlock()
		return status
	}
	l, ok := st.(*lockState)
	if !ok || !bytes.Equal(l.open.fh, cp.curFH) {
		m.mu.Unlock()
		return ErrBadStateID
	}
	owner := l.owner
	m.mu.Unlock()
	if lk, ok := cp.s.FS.(Locker); ok {
		if err := lk.Unlock(&cp.req, cp.curFH, owner, off, length); err != nil {
			return cp.fsErr("Unlock", err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l.seqid++
	nsid := stateID{seqid: l.seqid, other: l.other}
	cp.curSID = &nsid
	encodeStateID(e, nsid)
	return OK
}
