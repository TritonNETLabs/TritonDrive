// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package nfsv4

import (
	"bytes"
	"slices"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/internal/xdr"
)

// ACE values for the permissions field of read delegations.
const (
	ace4AccessAllowed = 0
)

func (cp *compound) opOpen(d *xdr.Decoder, e *xdr.Encoder) Status {
	d.Uint32() // seqid; unused in NFSv4.1
	access := d.Uint32()
	deny := d.Uint32()
	d.Uint64() // open owner's client ID; the session's is used instead
	owner := d.Opaque(maxOpaque)
	openType := d.Uint32()
	var (
		createMode uint32
		cattrs     = &SetAttrs{}
		cattrsSt   = OK
		verf       [verifierSize]byte
	)
	switch openType {
	case opentypeNoCreate:
	case opentypeCreate:
		createMode = d.Uint32()
		switch createMode {
		case createUnchecked, createGuarded:
			cattrs, cattrsSt = cp.decodeSetAttrs(d)
		case createExclusive:
			copy(verf[:], d.FixedOpaque(verifierSize))
		case createExclusive4:
			copy(verf[:], d.FixedOpaque(verifierSize))
			cattrs, cattrsSt = cp.decodeSetAttrs(d)
		default:
			d.SetErr(errBadXDR)
		}
	default:
		d.SetErr(errBadXDR)
	}
	claimType := d.Uint32()
	var (
		name     string
		delegSID stateID
	)
	switch claimType {
	case claimNull, claimDelegatePrev:
		// component4 has no XDR length bound. The request is bounded.
		name = d.String(d.Remaining())
	case claimPrevious:
		// After a server restart, the client reclaims its opens. They
		// are accepted as new ones would be: only share reservations
		// conflict, and Linux and macOS clients deny nothing. If the
		// client is reclaiming a delegation, the policy decides afresh
		// whether it gets one.
		d.Uint32() // delegation type being reclaimed
	case claimDelegateCur:
		delegSID = decodeStateID(d)
		name = d.String(d.Remaining())
	case claimFH, claimDelegPrevFH:
	case claimDelegCurFH:
		delegSID = decodeStateID(d)
	default:
		d.SetErr(errBadXDR)
	}
	if st := decodeErr(d); st != OK {
		return st
	}
	if cattrsSt != OK {
		return cattrsSt
	}
	if st := cp.needFH(); st != OK {
		return st
	}

	want := access & shareAccessWantDelegMask
	access &^= shareAccessWantDelegMask | shareAccessWantFlagsMask
	if access == 0 || access > shareAccessBoth || deny > shareAccessBoth {
		return ErrInval
	}
	w, writable := cp.s.FS.(Writer)
	if (access&shareAccessWrite != 0 || openType == opentypeCreate) && !writable {
		return ErrROFS
	}
	switch claimType {
	case claimDelegatePrev, claimDelegPrevFH:
		// Reclaiming delegations across a client restart isn't
		// supported (and not used by Linux or macOS).
		return ErrNotSupp
	}

	byName := claimType == claimNull || claimType == claimDelegateCur
	if openType == opentypeCreate && claimType != claimNull {
		return ErrInval
	}

	epoch := cp.m.invalEpochNow()
	var (
		fh      FileHandle
		attrs   *Attrs
		dirFH   FileHandle
		cinfo   changeInfo
		attrset AttrMask
	)
	if byName {
		if st := cp.checkName(name); st != OK {
			return st
		}
		dirFH = cp.curFH
		if openType == opentypeCreate {
			// TritonDrive: OPEN makes files (RFC 8881 section 18.16.3).
			// UNCHECKED4 opens one that is there, truncating it if
			// asked; the others refuse it, but for a retry of an
			// exclusive create that made it.
			exclusive := createMode != createUnchecked
			cinfo.before = cp.changeOf(dirFH)
			var (
				created bool
				err     error
			)
			fh, created, attrset, err = w.CreateFile(&cp.req, dirFH, name, exclusive, cattrs)
			if err != nil {
				st := cp.fsErr("CreateFile", err)
				if st == ErrExist && (createMode == createExclusive || createMode == createExclusive4) {
					fh, st = cp.s.exclusiveRetry(dirFH, name, verf)
					if st == OK {
						// The name must still be the file made.
						if got, _, err := cp.s.FS.Lookup(&cp.req, dirFH, name); err != nil || !bytes.Equal(got, fh) {
							st = ErrExist
						}
					}
				}
				if st != OK {
					return st
				}
			} else if created && exclusive && createMode != createGuarded {
				cp.s.rememberExclusive(dirFH, name, verf, fh)
			}
			if !created {
				attrset = AttrMask{}
				if createMode == createUnchecked && cattrs.Set.Has(AttrSize) {
					set, err := w.SetAttr(&cp.req, fh, &SetAttrs{Set: MakeAttrMask(AttrSize), Size: cattrs.Size})
					if err != nil {
						return cp.fsErr("SetAttr", err)
					}
					attrset = set
				}
			}
			cinfo.after = cp.changeOf(dirFH)
		} else {
			var err error
			fh, attrs, err = cp.s.FS.Lookup(&cp.req, dirFH, name)
			if err != nil {
				return cp.fsErr("Lookup", err)
			}
		}
	} else {
		fh = cp.curFH
		if cp.curAttrs != nil && cp.curAttrsWant.ContainsAll(openAttrsWant) {
			attrs = cp.curAttrs
			epoch = cp.curAttrsEpoch
		}
	}
	if attrs == nil {
		a, err := cp.s.FS.GetAttr(&cp.req, fh, openAttrsWant)
		if err != nil {
			return cp.fsErr("GetAttr", err)
		}
		if a == nil {
			return ErrServerFault
		}
		attrs = a
	}
	switch attrs.Type {
	case TypeReg:
	case TypeDir:
		return ErrIsDir
	case TypeSymlink:
		return ErrSymlink
	default:
		return ErrWrongType
	}

	m := cp.m
	cl := cp.cl
	delegClaim := claimType == claimDelegateCur || claimType == claimDelegCurFH
	key := openKey{owner: string(owner), fh: string(fh)}
	objKey := cp.s.objectKey(fh)
	m.mu.Lock()
	if delegClaim {
		// The client is converting opens it did locally under a
		// delegation into real opens, typically while returning the
		// delegation.
		st, status := m.lookupStateLocked(cl, delegSID, nil)
		if status != OK {
			m.mu.Unlock()
			return status
		}
		if ds, ok := st.(*delegState); !ok || !bytes.Equal(ds.fh, fh) {
			m.mu.Unlock()
			return ErrBadStateID
		}
	}
	if m.shareConflictLocked(objKey, key, cl, access, deny) {
		m.mu.Unlock()
		return ErrShareDenied
	}
	_, isReopen := cl.opens[key]
	m.mu.Unlock()

	// Tell the Opener about new open states only, so its Open and Close
	// calls balance.
	opener, _ := cp.s.FS.(Opener)
	if opener != nil && !isReopen {
		if err := opener.Open(&cp.req, fh, attrs, access); err != nil {
			return cp.fsErr("Open", err)
		}
	} else if opener != nil && access&shareAccessWrite != 0 {
		// A reopen for writing is checked again.
		if err := opener.Open(&cp.req, fh, attrs, access); err != nil {
			return cp.fsErr("Open", err)
		}
		defer opener.Close(fh)
	}

	// TritonDrive: read delegations go with opens for reading only, and
	// not to reclaims after a restart, whose files may have changed
	// meanwhile unrecalled.
	var policy Delegation
	dg, isDelegator := cp.s.FS.(Delegator)
	readOnly := access&shareAccessWrite == 0 && claimType != claimPrevious
	if isDelegator && readOnly && !delegClaim && want != shareAccessWantNoDeleg && want != shareAccessWantCancel {
		policy = dg.Delegate(&cp.req, fh, attrs)
	}

	m.mu.Lock()
	if m.shareConflictLocked(objKey, key, cl, access, deny) {
		// Another open came in meanwhile.
		m.mu.Unlock()
		if opener != nil && !isReopen {
			opener.Close(fh)
		}
		return ErrShareDenied
	}
	o := cl.opens[key]
	if o == nil {
		o = &openState{
			other:  m.newOther(),
			client: cl,
			key:    key,
			fh:     slices.Clone(fh),
			objKey: objKey,
			locks:  make(map[*lockState]bool),
		}
		cl.opens[key] = o
		m.states[o.other] = o
		set := m.opensByKey[objKey]
		if set == nil {
			set = make(map[*openState]bool)
			m.opensByKey[objKey] = set
		}
		set[o] = true
	} else if opener != nil && !isReopen {
		// A concurrent OPEN by the same owner created it meanwhile.
		defer opener.Close(fh)
	}
	o.seqid++
	o.access |= access
	o.deny |= deny
	sid := stateID{seqid: o.seqid, other: o.other}

	var deleg *delegState
	var why uint32
	switch {
	case want == shareAccessWantCancel:
		why = wndCancelled
	case !isDelegator:
		why = wndNotSuppFtype
	default:
		why = wndNotWanted
	}
	if policy.Grant {
		deleg, why = cp.grantDelegLocked(fh, objKey, false, policy, epoch)
	}
	m.mu.Unlock()

	if openType == opentypeCreate {
		// What OPEN made or changed has other attributes than those
		// fetched before.
		cp.setFH(fh, nil)
	} else {
		cp.setFHEpoch(fh, attrs, epoch)
		cp.curAttrsWant = cp.fetched(openAttrsWant)
	}
	cp.curSID = &sid
	cp.s.debugf("nfsv4: client %#x opened %x (claim %d, owner %x): stateid %v", cl.id, fh, claimType, owner, sid)

	encodeStateID(e, sid)
	encodeChangeInfo(e, cinfo)
	e.Uint32(cp.openResultFlags())
	encodeBitmap(e, attrset)
	switch {
	case deleg != nil:
		e.Uint32(delegRead)
		encodeStateID(e, deleg.stateID())
		e.Bool(false) // recall
		e.Uint32(ace4AccessAllowed)
		e.Uint32(0) // flag
		e.Uint32(0) // access mask: none implied; clients use ACCESS
		e.String("EVERYONE@")
	case want != 0 && cp.minor >= 1:
		e.Uint32(delegNoneExt)
		e.Uint32(why)
		if why == wndContention || why == wndResource {
			e.Bool(false) // server won't push or signal
		}
	default:
		e.Uint32(delegNone)
	}
	return OK
}

// shareConflictLocked reports whether an open of key by cl, for access and
// denying deny, conflicts with another open's share reservation on the
// object objKey (TritonDrive).
func (m *stateManager) shareConflictLocked(objKey string, key openKey, cl *client, access, deny uint32) bool {
	for o := range m.opensByKey[objKey] {
		if o.client == cl && o.key == key {
			continue
		}
		if o.deny&access != 0 || o.access&deny != 0 {
			return true
		}
	}
	return false
}

// openAttrsWant is the attribute mask used to fetch attributes for OPEN
// and delegation decisions.
var openAttrsWant = MakeAttrMask(AttrType, AttrChange, AttrSize, AttrFileID, AttrMode, AttrOwner, AttrOwnerGroup, AttrTimeModify)

// grantDelegLocked grants a read delegation on fh, whose object is key, to
// the compound's client if possible. It returns the delegation, or nil and
// a why_no_delegation4 reason. epoch is the invalidation epoch from before
// the object's attributes were fetched.
func (cp *compound) grantDelegLocked(fh FileHandle, key string, isDir bool, policy Delegation, epoch uint64) (*delegState, uint32) {
	m := cp.m
	cl := cp.cl
	if m.clientBackchannelLocked(cl) == nil {
		return nil, wndResource
	}
	if m.recallingAll > 0 || m.recalling[key] > 0 || m.invalidatedSinceLocked(key, epoch) || m.heldOffLocked(key) {
		return nil, wndContention
	}
	// TritonDrive: not while it's open for writing, its writes not
	// yet stored.
	for o := range m.opensByKey[key] {
		if o.access&shareAccessWrite != 0 {
			return nil, wndContention
		}
	}
	for d := range m.delegsByKey[key] {
		if d.client == cl {
			// Already delegated to this client.
			return nil, wndNotWanted
		}
	}
	// TritonDrive: counted first, then no change recalling nothing
	// may be in progress (RecallKeys).
	m.delegs.Add(1)
	if m.quiet.Load() > 0 {
		m.delegs.Add(-1)
		return nil, wndContention
	}
	d := &delegState{
		other:     m.newOther(),
		client:    cl,
		fh:        slices.Clone(fh),
		isDir:     isDir,
		key:       key,
		grantSess: cp.sess.id,
		grantSlot: cp.slotID,
		grantSeq:  cp.seqID,
		done:      make(chan struct{}),
	}
	m.states[d.other] = d
	cl.delegs[d.other] = d
	set := m.delegsByKey[key]
	if set == nil {
		set = make(map[*delegState]bool)
		m.delegsByKey[key] = set
	}
	set[d] = true
	if policy.MaxAge > 0 {
		d.timer = timeAfterFunc(policy.MaxAge, func() { m.startRecall(d) })
	}
	cp.grants = append(cp.grants, d)
	cp.s.debugf("nfsv4: granted delegation on %x (dir=%v) to client %#x", fh, isDir, cl.id)
	return d, 0
}

func (cp *compound) opClose(d *xdr.Decoder, e *xdr.Encoder) Status {
	d.Uint32() // seqid
	sid := decodeStateID(d)
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	m := cp.m
	m.mu.Lock()
	st, status := m.lookupStateLocked(cp.cl, sid, cp.curSID)
	if status != OK {
		m.mu.Unlock()
		return status
	}
	o, ok := st.(*openState)
	if !ok || !bytes.Equal(o.fh, cp.curFH) {
		m.mu.Unlock()
		return ErrBadStateID
	}
	forgets := m.removeOpenLocked(o)
	m.mu.Unlock()
	m.forget(forgets)
	if op, ok := cp.s.FS.(Opener); ok {
		op.Close(o.fh)
	}
	cp.curSID = &invalidStateID
	encodeStateID(e, invalidStateID)
	return OK
}

// removeOpenLocked discards an open state and its lock states, returning
// the locks to release.
func (m *stateManager) removeOpenLocked(o *openState) []lockForget {
	var forgets []lockForget
	for l := range o.locks {
		delete(m.states, l.other)
		delete(o.client.locks, l.key)
		forgets = append(forgets, lockForget{o.fh, l.owner})
	}
	delete(m.states, o.other)
	delete(o.client.opens, o.key)
	if set := m.opensByKey[o.objKey]; set != nil {
		delete(set, o)
		if len(set) == 0 {
			delete(m.opensByKey, o.objKey)
		}
	}
	return forgets
}

func (cp *compound) opOpenDowngrade(d *xdr.Decoder, e *xdr.Encoder) Status {
	sid := decodeStateID(d)
	d.Uint32() // seqid
	access := d.Uint32() &^ (shareAccessWantDelegMask | shareAccessWantFlagsMask)
	deny := d.Uint32()
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	m := cp.m
	m.mu.Lock()
	defer m.mu.Unlock()
	st, status := m.lookupStateLocked(cp.cl, sid, cp.curSID)
	if status != OK {
		return status
	}
	o, ok := st.(*openState)
	if !ok || !bytes.Equal(o.fh, cp.curFH) {
		return ErrBadStateID
	}
	if access == 0 || access&^o.access != 0 || deny&^o.deny != 0 {
		return ErrInval
	}
	o.access = access
	o.deny = deny
	o.seqid++
	nsid := stateID{seqid: o.seqid, other: o.other}
	cp.curSID = &nsid
	encodeStateID(e, nsid)
	return OK
}

func (cp *compound) opTestStateID(d *xdr.Decoder, e *xdr.Encoder) Status {
	n := d.ArrayLen(1024, 16)
	sids := make([]stateID, n)
	for i := range sids {
		sids[i] = decodeStateID(d)
	}
	if st := decodeErr(d); st != OK {
		return st
	}
	m := cp.m
	m.mu.Lock()
	defer m.mu.Unlock()
	e.Uint32(uint32(n))
	for _, sid := range sids {
		var status Status
		if sid == anonStateID || sid == bypassStateID || sid == currentStateID {
			status = ErrBadStateID
		} else {
			_, status = m.lookupStateLocked(cp.cl, sid, nil)
		}
		e.Uint32(uint32(status))
	}
	return OK
}

func (cp *compound) opFreeStateID(d *xdr.Decoder, e *xdr.Encoder) Status {
	sid := decodeStateID(d)
	if st := decodeErr(d); st != OK {
		return st
	}
	m := cp.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if sid == currentStateID && cp.curSID != nil {
		sid = *cp.curSID
	}
	st, ok := m.states[sid.other]
	if !ok {
		return ErrBadStateID
	}
	switch st := st.(type) {
	case *delegState:
		if st.client != cp.cl {
			return ErrBadStateID
		}
		if !st.revoked {
			return ErrLocksHeld
		}
		delete(m.states, st.other)
		delete(st.client.revoked, st.other)
	case *lockState:
		if st.client != cp.cl {
			return ErrBadStateID
		}
		if lk, ok := cp.s.FS.(Locker); ok && lk.Holds(st.open.fh, st.owner) {
			return ErrLocksHeld
		}
		delete(m.states, st.other)
		delete(st.client.locks, st.key)
		delete(st.open.locks, st)
	case *openState:
		if st.client != cp.cl {
			return ErrBadStateID
		}
		return ErrLocksHeld
	}
	return OK
}

func (cp *compound) opDelegReturn(d *xdr.Decoder, e *xdr.Encoder) Status {
	sid := decodeStateID(d)
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	m := cp.m
	m.mu.Lock()
	defer m.mu.Unlock()
	st, status := m.lookupStateLocked(cp.cl, sid, cp.curSID)
	switch status {
	case OK:
	case ErrBadStateID, ErrOldStateID:
		// Returning a delegation the server doesn't know (typically
		// one from before a server restart, which can't be
		// reclaimed) has nothing to undo, so it succeeds. The macOS
		// client (as of macOS 26) wedges the file if it fails.
		cp.s.debugf("nfsv4: client %#x returned unknown delegation %v for %x (%v); ignoring", cp.cl.id, sid, cp.curFH, status)
		return OK
	default:
		return status
	}
	ds, ok := st.(*delegState)
	if !ok || !bytes.Equal(ds.fh, cp.curFH) {
		return ErrBadStateID
	}
	m.removeDelegLocked(ds)
	return OK
}

// opGetDirDelegation implements GET_DIR_DELEGATION (RFC 8881 section
// 18.39). Notifications aren't supported: the delegation is simply recalled
// when the directory changes.
func (cp *compound) opGetDirDelegation(d *xdr.Decoder, e *xdr.Encoder) Status {
	d.Bool() // signal when available
	decodeBitmap(d)
	d.Int64() // child attr delay
	d.Uint32()
	d.Int64() // dir attr delay
	d.Uint32()
	decodeBitmap(d) // child attributes
	decodeBitmap(d) // dir attributes
	if st := decodeErr(d); st != OK {
		return st
	}
	if st := cp.needFH(); st != OK {
		return st
	}
	a, st := cp.getAttrs(openAttrsWant)
	if st != OK {
		return st
	}
	epoch := cp.curAttrsEpoch
	if a.Type != TypeDir {
		return ErrNotDir
	}
	var policy Delegation
	if dg, ok := cp.s.FS.(Delegator); ok {
		policy = dg.Delegate(&cp.req, cp.curFH, a)
	}
	var deleg *delegState
	if policy.Grant {
		key := cp.s.objectKey(cp.curFH)
		cp.m.mu.Lock()
		deleg, _ = cp.grantDelegLocked(cp.curFH, key, true, policy, epoch)
		cp.m.mu.Unlock()
	}
	if deleg == nil {
		e.Uint32(gddUnavail)
		e.Bool(false) // won't signal availability
		return OK
	}
	e.Uint32(gddOK)
	e.Uint64(0) // cookie verifier
	encodeStateID(e, deleg.stateID())
	// The Linux client decodes these bitmaps into a single word, so
	// they must have exactly length 1 or 0.
	encodeOneWordBitmap(e, 0) // notifications
	encodeOneWordBitmap(e, 0) // child attributes
	encodeOneWordBitmap(e, 0) // dir attributes
	return OK
}

func encodeOneWordBitmap(e *xdr.Encoder, w uint32) {
	e.Uint32(1)
	e.Uint32(w)
}
