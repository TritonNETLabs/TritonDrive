// TritonDrive: the operations that change things, through the FS's Writer.
// Upstream answered them all with NFS4ERR_ROFS.

package nfsv4

import (
	"bytes"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/internal/xdr"
)

// stable_how4.
const (
	unstable4 = 0
	dataSync4 = 1
	fileSync4 = 2
)

// changeInfo is a change_info4: a directory's change attribute before and
// after an operation. It is never atomic: others may change the directory
// in between.
type changeInfo struct{ before, after uint64 }

func encodeChangeInfo(e *xdr.Encoder, ci changeInfo) {
	e.Bool(ci.before != 0 && ci.before == ci.after)
	e.Uint64(ci.before)
	e.Uint64(ci.after)
}

// changeOf returns fh's change attribute, or 0 if it cannot be had.
func (cp *compound) changeOf(fh FileHandle) uint64 {
	a, err := cp.s.FS.GetAttr(&cp.req, fh, MakeAttrMask(AttrChange))
	if err != nil || a == nil {
		return 0
	}
	return a.Change
}

// changed forgets the current filehandle's attributes, which an operation
// changed.
func (cp *compound) changed() {
	cp.curAttrs = nil
	cp.curAttrsWant = AttrMask{}
}

func (cp *compound) writer() (Writer, Status) {
	w, ok := cp.s.FS.(Writer)
	if !ok {
		return nil, ErrROFS
	}
	return w, OK
}

// opCreate implements CREATE (RFC 8881 section 18.4): directories and
// symbolic links.
func (cp *compound) opCreate(d *xdr.Decoder, e *xdr.Encoder) Status {
	typ := FileType(d.Uint32())
	var target string
	switch typ {
	case TypeSymlink:
		target = d.String(d.Remaining())
	case TypeBlock, TypeChar:
		d.Uint32()
		d.Uint32()
	}
	name := d.String(d.Remaining())
	attrs, ast := cp.decodeSetAttrs(d)
	if st := decodeErr(d); st != OK {
		return st
	}
	if ast != OK {
		return ast
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	w, st := cp.writer()
	if st != OK {
		return st
	}
	if st := cp.checkName(name); st != OK {
		return st
	}
	switch typ {
	case TypeDir, TypeSymlink:
	case TypeReg:
		return ErrBadType // OPEN makes files
	default:
		return ErrBadType
	}
	dir := cp.curFH
	ci := changeInfo{before: cp.changeOf(dir)}
	fh, set, err := w.Create(&cp.req, dir, name, typ, target, attrs)
	if err != nil {
		return cp.fsErr("Create", err)
	}
	ci.after = cp.changeOf(dir)
	cp.setFH(fh, nil)
	encodeChangeInfo(e, ci)
	encodeBitmap(e, set)
	return OK
}

// opRemove implements REMOVE (RFC 8881 section 18.25).
func (cp *compound) opRemove(d *xdr.Decoder, e *xdr.Encoder) Status {
	name := d.String(d.Remaining())
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	w, st := cp.writer()
	if st != OK {
		return st
	}
	if st := cp.checkName(name); st != OK {
		return st
	}
	ci := changeInfo{before: cp.changeOf(cp.curFH)}
	if err := w.Remove(&cp.req, cp.curFH, name); err != nil {
		return cp.fsErr("Remove", err)
	}
	ci.after = cp.changeOf(cp.curFH)
	cp.changed()
	encodeChangeInfo(e, ci)
	return OK
}

// opRename implements RENAME (RFC 8881 section 18.26): from the saved
// filehandle's directory to the current one's.
func (cp *compound) opRename(d *xdr.Decoder, e *xdr.Encoder) Status {
	from := d.String(d.Remaining())
	to := d.String(d.Remaining())
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	if cp.savedFH == nil {
		return ErrNoFileHandle
	}
	w, st := cp.writer()
	if st != OK {
		return st
	}
	if st := cp.checkName(from); st != OK {
		return st
	}
	if st := cp.checkName(to); st != OK {
		return st
	}
	src, dst := changeInfo{before: cp.changeOf(cp.savedFH)}, changeInfo{before: cp.changeOf(cp.curFH)}
	if err := w.Rename(&cp.req, cp.savedFH, from, cp.curFH, to); err != nil {
		return cp.fsErr("Rename", err)
	}
	src.after, dst.after = cp.changeOf(cp.savedFH), cp.changeOf(cp.curFH)
	cp.changed()
	encodeChangeInfo(e, src)
	encodeChangeInfo(e, dst)
	return OK
}

// opLink implements LINK (RFC 8881 section 18.9): the saved filehandle's
// file gets a name in the current one's directory.
func (cp *compound) opLink(d *xdr.Decoder, e *xdr.Encoder) Status {
	name := d.String(d.Remaining())
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	if cp.savedFH == nil {
		return ErrNoFileHandle
	}
	w, st := cp.writer()
	if st != OK {
		return st
	}
	if st := cp.checkName(name); st != OK {
		return st
	}
	ci := changeInfo{before: cp.changeOf(cp.curFH)}
	if err := w.Link(&cp.req, cp.savedFH, cp.curFH, name); err != nil {
		return cp.fsErr("Link", err)
	}
	ci.after = cp.changeOf(cp.curFH)
	cp.changed()
	encodeChangeInfo(e, ci)
	return OK
}

// opSetAttr implements SETATTR (RFC 8881 section 18.30). Its result holds
// the attributes set even when it fails, which the compound adds.
func (cp *compound) opSetAttr(d *xdr.Decoder, e *xdr.Encoder) Status {
	sid := decodeStateID(d)
	attrs, ast := cp.decodeSetAttrs(d)
	if st := decodeErr(d); st != OK {
		return st
	}
	if ast != OK {
		return ast
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	w, st := cp.writer()
	if st != OK {
		return st
	}
	if attrs.Set.Has(AttrSize) {
		if st := cp.checkWriteStateID(sid); st != OK {
			return st
		}
	}
	set, err := w.SetAttr(&cp.req, cp.curFH, attrs)
	cp.changed()
	if err != nil {
		return cp.fsErr("SetAttr", err)
	}
	encodeBitmap(e, set)
	return OK
}

// opWrite implements WRITE (RFC 8881 section 18.32).
func (cp *compound) opWrite(d *xdr.Decoder, e *xdr.Encoder) Status {
	sid := decodeStateID(d)
	off := d.Uint64()
	stable := d.Uint32()
	data := d.Opaque(cp.s.MaxIO)
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	w, st := cp.writer()
	if st != OK {
		return st
	}
	if stable > fileSync4 {
		return ErrInval
	}
	if st := cp.checkWriteStateID(sid); st != OK {
		return st
	}
	n, committed, err := w.Write(&cp.req, cp.curFH, off, data, stable != unstable4)
	cp.changed()
	if err != nil {
		return cp.fsErr("Write", err)
	}
	e.Uint32(uint32(n))
	if committed {
		e.Uint32(fileSync4)
	} else {
		e.Uint32(unstable4)
	}
	e.FixedOpaque(cp.s.writeVerf[:])
	return OK
}

// opCommit implements COMMIT (RFC 8881 section 18.3).
func (cp *compound) opCommit(d *xdr.Decoder, e *xdr.Encoder) Status {
	d.Uint64() // offset
	d.Uint32() // count: the whole file is committed
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	w, st := cp.writer()
	if st != OK {
		return st
	}
	if err := w.Commit(&cp.req, cp.curFH); err != nil {
		return cp.fsErr("Commit", err)
	}
	cp.changed()
	e.FixedOpaque(cp.s.writeVerf[:])
	return OK
}

// checkWriteStateID validates a stateid used for changing the current
// file's data. Like READ's, it accepts stateids it does not know as the
// anonymous one: a client resends writes with old ones after a restart.
// An open must allow writing, and no other open may deny it.
func (cp *compound) checkWriteStateID(sid stateID) Status {
	m := cp.m
	m.mu.Lock()
	defer m.mu.Unlock()
	st, status := m.lookupStateLocked(cp.cl, sid, cp.curSID)
	switch status {
	case OK:
	case ErrBadStateID, ErrOldStateID:
		st = nil
	default:
		return status
	}
	var o *openState
	switch st := st.(type) {
	case *openState:
		o = st
	case *lockState:
		o = st.open
	case *delegState:
		return ErrOpenMode // read delegations only
	}
	if o != nil {
		if !bytes.Equal(o.fh, cp.curFH) {
			return ErrBadStateID
		}
		if o.access&shareAccessWrite == 0 {
			return ErrOpenMode
		}
	}
	for other := range m.opensByKey[cp.s.objectKey(cp.curFH)] {
		if other != o && other.deny&shareAccessWrite != 0 {
			return ErrLocked
		}
	}
	return OK
}

// ---- Setting attributes -----------------------------------------------------------------

// decodeSetAttrs decodes a fattr4 a client sets. Attributes the server
// does not support are NFS4ERR_ATTRNOTSUPP; those it does but that cannot
// be set, NFS4ERR_INVAL.
func (cp *compound) decodeSetAttrs(d *xdr.Decoder) (*SetAttrs, Status) {
	mask := decodeBitmap(d)
	vals := d.Opaque(1 << 20)
	if d.Err() != nil {
		return nil, ErrBadXDR
	}
	supported := cp.s.fsAttrs.supported(cp.minor)
	for _, a := range mask.All() {
		switch {
		case !supported.Has(a):
			return nil, ErrAttrNotSupp
		case !settableAttrs.Has(a):
			return nil, ErrInval
		}
	}
	sa := &SetAttrs{Set: mask}
	vd := xdr.NewDecoder(vals)
	for _, a := range mask.All() {
		switch a {
		case AttrSize:
			sa.Size = vd.Uint64()
		case AttrACL:
			sa.ACL = decodeACEs(vd)
		case AttrMode:
			sa.Mode = vd.Uint32() & 0o7777
		case AttrOwner:
			sa.Owner = vd.String(maxOpaque)
		case AttrOwnerGroup:
			sa.Group = vd.String(maxOpaque)
		case AttrTimeAccessSet:
			sa.AccessTime = decodeSetTime(vd)
		case AttrTimeModifySet:
			sa.ModTime = decodeSetTime(vd)
		case AttrDACL:
			sa.ACLFlags = vd.Uint32()
			sa.ACL = decodeACEs(vd)
		}
	}
	if vd.Err() != nil || vd.Remaining() != 0 {
		return nil, ErrBadXDR
	}
	if mask.Has(AttrACL) && mask.Has(AttrDACL) {
		return nil, ErrInval
	}
	return sa, OK
}

// decodeSetTime decodes a settime4: zero for the server's time.
func decodeSetTime(d *xdr.Decoder) time.Time {
	if d.Uint32() != 1 { // SET_TO_CLIENT_TIME4
		return time.Time{}
	}
	sec := d.Int64()
	nsec := d.Uint32()
	if nsec >= 1e9 {
		d.SetErr(errBadXDR)
	}
	return time.Unix(sec, int64(nsec))
}

// maxACEs bounds an ACL a client sends.
const maxACEs = 1024

func decodeACEs(d *xdr.Decoder) []ACE {
	n := d.ArrayLen(maxACEs, 16)
	aces := make([]ACE, n)
	for i := range aces {
		aces[i] = ACE{Type: d.Uint32(), Flag: d.Uint32(), AccessMask: d.Uint32(), Who: d.String(maxOpaque)}
	}
	return aces
}

func encodeACEs(e *xdr.Encoder, aces []ACE) {
	e.Uint32(uint32(len(aces)))
	for _, a := range aces {
		e.Uint32(a.Type)
		e.Uint32(a.Flag)
		e.Uint32(a.AccessMask)
		e.String(a.Who)
	}
}

// ---- Exclusive creates ---------------------------------------------------------------------

// exclusiveKey names a file an exclusive OPEN made, and exclusiveRecord its
// verifier: a client resending the OPEN is answered with the file, not
// NFS4ERR_EXIST (RFC 8881 section 18.16.3). Records are kept in memory for
// a while; the session's reply cache answers most resends anyway.
type exclusiveKey struct{ dir, name string }

type exclusiveRecord struct {
	verf [verifierSize]byte
	fh   FileHandle
	at   time.Time
}

// exclusiveFor is how long exclusive creates are remembered.
const exclusiveFor = 10 * time.Minute

type exclusives struct {
	mu   sync.Mutex
	recs map[exclusiveKey]exclusiveRecord
}

func (s *Server) rememberExclusive(dir FileHandle, name string, verf [verifierSize]byte, fh FileHandle) {
	x := &s.excl
	x.mu.Lock()
	defer x.mu.Unlock()
	now := time.Now()
	if x.recs == nil {
		x.recs = map[exclusiveKey]exclusiveRecord{}
	}
	for k, r := range x.recs {
		if now.Sub(r.at) > exclusiveFor {
			delete(x.recs, k)
		}
	}
	x.recs[exclusiveKey{string(dir), name}] = exclusiveRecord{verf: verf, fh: bytes.Clone(fh), at: now}
}

// exclusiveRetry returns the file a resent exclusive create made, or
// ErrExist.
func (s *Server) exclusiveRetry(dir FileHandle, name string, verf [verifierSize]byte) (FileHandle, Status) {
	x := &s.excl
	x.mu.Lock()
	defer x.mu.Unlock()
	r, ok := x.recs[exclusiveKey{string(dir), name}]
	if !ok || r.verf != verf || time.Since(r.at) > exclusiveFor {
		return nil, ErrExist
	}
	return r.fh, OK
}
