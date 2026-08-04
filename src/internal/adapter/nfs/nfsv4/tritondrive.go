// TritonDrive: what upstream, a read-only server, does not have -- changes,
// byte-range locks that can conflict, a grace period after a restart,
// revoked locks, extended attributes (RFC 8276) and ACLs. See README.md.

package nfsv4

import (
	"time"
)

// Constants upstream's tables lack.
const (
	// ErrNoXattr and ErrXattr2Big are RFC 8276's statuses.
	ErrNoXattr   Status = 10095
	ErrXattr2Big Status = 10096

	// AttrXattrSupport is RFC 8276's xattr_support attribute.
	AttrXattrSupport Attr = 82
)

func init() {
	statusNames[ErrNoXattr] = "NFS4ERR_NOXATTR"
	statusNames[ErrXattr2Big] = "NFS4ERR_XATTR2BIG"
	attrNames[AttrXattrSupport] = "xattr_support"
}

// ACCESS bits for extended attributes (RFC 8276).
const (
	AccessXattrRead  uint32 = 0x40
	AccessXattrWrite uint32 = 0x80
	AccessXattrList  uint32 = 0x100
)

// ACE types, flags and ACL support bits (RFC 8881 section 6.2.1).
const (
	ACEAllow uint32 = 0
	ACEDeny  uint32 = 1

	// ACEIdentifierGroup marks an entry whose Who is a group.
	ACEIdentifierGroup uint32 = 0x40

	aclSupportAllow = 0x1
	aclSupportDeny  = 0x2
)

// ACE is an access control entry (nfsace4): its type, flags and rights
// have NFSv4's values.
type ACE struct {
	Type       uint32
	Flag       uint32
	AccessMask uint32
	// Who is "OWNER@", "GROUP@", "EVERYONE@", or a user's or (with
	// ACEIdentifierGroup) a group's id.
	Who string
}

// SetAttrs are attributes a client sets: with SETATTR, or on what OPEN or
// CREATE makes. Set says which are given, of these.
type SetAttrs struct {
	Set          AttrMask
	Size         uint64
	Mode         uint32
	Owner, Group string
	// AccessTime and ModTime are the times to set (time_access_set,
	// time_modify_set); zero is the server's time now.
	AccessTime, ModTime time.Time
	// ACL is the ACL to set, from the acl or the dacl attribute; ACLFlags
	// are dacl's flags.
	ACL      []ACE
	ACLFlags uint32
}

// settableAttrs are the attributes clients may set.
var settableAttrs = MakeAttrMask(AttrSize, AttrMode, AttrOwner, AttrOwnerGroup, AttrTimeAccessSet, AttrTimeModifySet, AttrACL, AttrDACL)

// writeOnlyAttrs are settable but never read.
var writeOnlyAttrs = MakeAttrMask(AttrTimeAccessSet, AttrTimeModifySet)

// Writer is an optional interface for an FS clients may change. Without
// it, the server is read-only.
type Writer interface {
	// Create makes a directory (TypeDir) or a symbolic link (TypeSymlink,
	// to target) named name in dir, with attrs, and returns its handle and
	// which attrs it set. Other types are ErrBadType.
	Create(r *Request, dir FileHandle, name string, typ FileType, target string, attrs *SetAttrs) (FileHandle, AttrMask, error)
	// CreateFile makes a regular file named name in dir, with attrs. If
	// one exists, exclusive fails with ErrExist; otherwise CreateFile
	// returns it as it is, with created false.
	CreateFile(r *Request, dir FileHandle, name string, exclusive bool, attrs *SetAttrs) (fh FileHandle, created bool, set AttrMask, err error)
	// Remove removes the file or empty directory name from dir.
	Remove(r *Request, dir FileHandle, name string) error
	// Rename moves from in fromDir to to in toDir, replacing what is
	// there; ErrXDev across filesystems.
	Rename(r *Request, fromDir FileHandle, from string, toDir FileHandle, to string) error
	// Link gives the file fh another name, name in dir.
	Link(r *Request, fh, dir FileHandle, name string) error
	// SetAttr sets attrs on fh and returns which it set.
	SetAttr(r *Request, fh FileHandle, attrs *SetAttrs) (AttrMask, error)
	// Write writes p to fh at off. With stable it is stored when Write
	// returns, and committed reports it.
	Write(r *Request, fh FileHandle, off uint64, p []byte, stable bool) (n int, committed bool, err error)
	// Commit stores fh's writes.
	Commit(r *Request, fh FileHandle) error
}

// Xattrer is an optional interface for an FS with extended attributes
// (RFC 8276). Names are without a namespace: "foo" is a Linux client's
// "user.foo".
type Xattrer interface {
	// GetXattr returns fh's attribute name; ErrNoXattr if none.
	GetXattr(r *Request, fh FileHandle, name string) ([]byte, error)
	// ListXattrs returns the names of fh's attributes.
	ListXattrs(r *Request, fh FileHandle) ([]string, error)
	// SetXattr sets fh's attribute name. With create it fails with
	// ErrExist if there is one; with replace, ErrNoXattr if there is none.
	SetXattr(r *Request, fh FileHandle, name string, value []byte, create, replace bool) error
	// RemoveXattr removes fh's attribute name; ErrNoXattr if none.
	RemoveXattr(r *Request, fh FileHandle, name string) error
}

// MaxXattrSize bounds an extended attribute's value.
const MaxXattrSize = 64 << 10

// Lock is a byte-range lock a client asks for.
type Lock struct {
	// Owner is the lock owner: the client's own name for itself
	// (ClientInfo.OwnerID) and the lock owner's, hashed together
	// (LockOwnerOf), so a client finds its locks again after a restart.
	Owner uint64
	// Holder says who holds it, for people.
	Holder string
	Write  bool
	// Offset and Length are the range; a Length of all ones reaches to the
	// end of the file, however far it grows.
	Offset, Length uint64
	// Reclaim reports a lock held before the server restarted.
	Reclaim bool
}

// LockDenied is a lock that refuses another.
type LockDenied struct {
	Offset, Length uint64
	Write          bool
	// Owner is its owner as Lock.Owner, if an NFSv4 client's; Holder
	// says who it is otherwise.
	Owner  uint64
	Holder string
}

// Locker is an optional interface for an FS whose byte-range locks can
// conflict. Without it every lock is granted, as upstream does.
type Locker interface {
	// Lock takes l on fh, or reports a lock refusing it.
	Lock(r *Request, fh FileHandle, l Lock) (*LockDenied, error)
	// TestLock reports a lock that would refuse l, without taking it.
	TestLock(r *Request, fh FileHandle, l Lock) (*LockDenied, error)
	// Unlock releases owner's locks on fh over the range.
	Unlock(r *Request, fh FileHandle, owner uint64, offset, length uint64) error
	// Holds reports whether owner holds a lock on fh.
	Holds(fh FileHandle, owner uint64) bool
	// Forget releases every lock of owner on fh: its client closed the
	// file, or the server dropped the client's state. It is called from
	// the server's own work, without a request.
	Forget(fh FileHandle, owner uint64)
}

// Grace starts the grace period after a restart (RFC 8881 section 8.4.2):
// the clients named, by ClientInfo.OwnerID, held locks before it and may
// reclaim them. It ends when each has said RECLAIM_COMPLETE, or after
// LeaseTime; then end runs. Lock reclaims are refused at other times
// (NFS4ERR_NO_GRACE). Call it before serving; with no clients, it calls
// end at once.
func (s *Server) Grace(clients [][]byte, end func()) {
	s.init()
	m := s.state
	m.mu.Lock()
	m.grace = map[string]bool{}
	for _, c := range clients {
		m.grace[string(c)] = true
	}
	m.graceEnd = end
	m.mu.Unlock()
	if len(clients) == 0 {
		m.endGrace()
		return
	}
	m.graceTimer = time.AfterFunc(s.LeaseTime, m.endGrace)
}

// InGrace reports whether the grace period is still on.
func (s *Server) InGrace() bool {
	s.init()
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.grace != nil
}

// endGrace ends the grace period, if it is on.
func (m *stateManager) endGrace() {
	m.mu.Lock()
	end := m.graceEnd
	on := m.grace != nil
	m.grace, m.graceEnd = nil, nil
	if m.graceTimer != nil {
		m.graceTimer.Stop()
	}
	m.mu.Unlock()
	if on && end != nil {
		end()
	}
}

// mayReclaimLocked reports whether cl may reclaim locks now.
func (m *stateManager) mayReclaimLocked(cl *client) bool {
	return m.grace != nil && m.grace[cl.ownerKey] && !cl.reclaimComplete
}

// reclaimedLocked notes cl's RECLAIM_COMPLETE, ending the grace period
// when every client it waits for has said it. It reports whether it ended.
func (m *stateManager) reclaimedLocked(cl *client) bool {
	if m.grace == nil || !m.grace[cl.ownerKey] {
		return false
	}
	delete(m.grace, cl.ownerKey)
	return len(m.grace) == 0
}

// RevokeLocks forgets owner's lock state on fh, whose locks an
// administrator released, and reports whether there was any. The client
// is not told, as an NFSv3 client is not when its NLM locks are released:
// it finds the state gone when it next uses it. Told with
// SEQ4_STATUS_ADMIN_STATE_REVOKED, Linux clients (6.6) test only their
// open states, and reopen their files for as long as the flag stays.
func (s *Server) RevokeLocks(fh FileHandle, owner uint64) bool {
	s.init()
	m := s.state
	m.mu.Lock()
	defer m.mu.Unlock()
	found := false
	for _, cl := range m.clients {
		for key, l := range cl.locks {
			if l.owner == owner && key.fh == string(fh) {
				delete(m.states, l.other)
				delete(cl.locks, key)
				delete(l.open.locks, l)
				found = true
			}
		}
	}
	return found
}
