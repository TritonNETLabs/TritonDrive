// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package nfsv4

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/internal/xdr"
)

const (
	cbCompoundProc = 1
	cbVersion      = 1

	// cbCallTimeout bounds one callback round trip.
	cbCallTimeout = 15 * time.Second

	// recentInvalidations is how many recent Recall starts and releases
	// are remembered, to avoid granting delegations based on attributes
	// fetched before an object changed.
	recentInvalidations = 1024
)

// timeAfterFunc is time.AfterFunc, replaceable in tests.
var timeAfterFunc = time.AfterFunc

// Recall recalls the delegations clients hold for the objects fhs and
// prevents new delegations for them from being granted until release is
// called. An FS that grants delegations for objects that can change must
// change them only between Recall and release:
//
//	release, err := srv.Recall(ctx, fileFH, dirFH)
//	if err != nil {
//		return err
//	}
//	defer release()
//	// ... change the file, and the directory's entries ...
//
// The order matters. Clients send their final GETATTR for a delegated
// object when returning the delegation and, still trusting their
// delegation at that moment, record the new change attribute without
// discarding their cached data. So clients must return their delegations
// before the object changes; after release, they notice the new change
// attribute (which the FS must report) and discard their stale caches.
//
// Recall returns once all delegations for fhs have been returned by their
// clients, or revoked from clients that didn't return them within the
// lease time. If ctx is done first, Recall returns ctx's error, and
// delegations aren't blocked; the caller should retry before changing
// anything.
//
// Objects with no delegations outstanding (including all objects of an FS
// that doesn't implement Delegator) are handled quickly, without
// contacting any clients.
func (s *Server) Recall(ctx context.Context, fhs ...FileHandle) (release func(), err error) {
	s.init()
	keys := make([]string, len(fhs))
	for i, fh := range fhs {
		keys[i] = s.objectKey(fh)
	}
	rel, err := s.RecallKeys(ctx, 0, keys...)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(rel) }, nil
}

// RecallKeys is Recall for objects by their ObjectKeyer keys (TritonDrive),
// sparing the delegations of the client whose ClientInfo.ID is except (0
// for none): a client's own change doesn't recall its delegations, as it
// knows of the change; and blocking it on a recall of its own delegation,
// which it may only return once the change is answered, could deadlock.
// Objects recalled from other clients aren't delegated again for
// RecallHoldoff after release, which must be called once.
//
// While no delegation is held, it costs a few atomic operations and no
// lock, allocating nothing.
func (s *Server) RecallKeys(ctx context.Context, except uint64, keys ...string) (release func(), err error) {
	s.init()
	if done, ok := s.QuietChange(); ok {
		return done, nil
	}
	m := s.state
	var ds []*delegState
	m.mu.Lock()
	for _, key := range keys {
		m.noteInvalidationLocked(key)
		m.recalling[key]++
		for d := range m.delegsByKey[key] {
			if except != 0 && d.client.id == except {
				continue
			}
			ds = append(ds, d)
		}
	}
	m.mu.Unlock()

	var once sync.Once
	release = func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			var now time.Time
			if len(ds) > 0 && s.RecallHoldoff > 0 {
				now = time.Now()
				m.pruneRecalledLocked(now)
			}
			for _, key := range keys {
				// Requests that fetched attributes before now
				// must not be granted delegations.
				m.noteInvalidationLocked(key)
				if m.recalling[key]--; m.recalling[key] <= 0 {
					delete(m.recalling, key)
				}
				if !now.IsZero() {
					m.recalled[key] = now
				}
			}
		})
	}

	for _, d := range ds {
		m.startRecall(d)
	}
	for _, d := range ds {
		select {
		case <-d.done:
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		case <-s.ctx.Done():
			release()
			return nil, ErrServerClosed
		}
	}
	return release, nil
}

// QuietChange is RecallKeys for a change made while no delegation is held
// (TritonDrive), before its keys are known: ok, and done to call once the
// change is made; or false, and the caller recalls with RecallKeys.
func (s *Server) QuietChange() (done func(), ok bool) {
	s.init()
	m := s.state
	m.quiet.Add(1)
	if m.delegs.Load() == 0 {
		return m.quietDone, true
	}
	m.quiet.Add(-1)
	return nil, false
}

// RecallAll is RecallKeys for every object (TritonDrive): for an FS whose
// objects all change at once, such as one put in place of another.
func (s *Server) RecallAll(ctx context.Context, except uint64) (release func(), err error) {
	s.init()
	m := s.state
	var ds []*delegState
	m.mu.Lock()
	m.invalEpoch.Add(1)
	m.recallingAll++
	for _, set := range m.delegsByKey {
		for d := range set {
			if except == 0 || d.client.id != except {
				ds = append(ds, d)
			}
		}
	}
	m.mu.Unlock()
	var once sync.Once
	release = func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.invalEpoch.Add(1)
			m.recallingAll--
		})
	}
	for _, d := range ds {
		m.startRecall(d)
	}
	for _, d := range ds {
		select {
		case <-d.done:
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		case <-s.ctx.Done():
			release()
			return nil, ErrServerClosed
		}
	}
	return release, nil
}

// objectKey is fh's object's key (ObjectKeyer).
func (s *Server) objectKey(fh FileHandle) string {
	if k, ok := s.FS.(ObjectKeyer); ok {
		return k.ObjectKey(fh)
	}
	return string(fh)
}

// maxRecalled bounds the objects remembered as recalled: past it, those
// whose holdoff has ended are forgotten.
const maxRecalled = 4096

// pruneRecalledLocked forgets objects whose holdoff has ended, once there
// are many.
func (m *stateManager) pruneRecalledLocked(now time.Time) {
	if len(m.recalled) < maxRecalled {
		return
	}
	for key, t := range m.recalled {
		if now.Sub(t) >= m.s.RecallHoldoff {
			delete(m.recalled, key)
		}
	}
}

// heldOffLocked reports whether key was recalled too recently to be
// delegated again (RecallHoldoff).
func (m *stateManager) heldOffLocked(key string) bool {
	t, ok := m.recalled[key]
	if !ok {
		return false
	}
	if time.Since(t) < m.s.RecallHoldoff {
		return true
	}
	delete(m.recalled, key)
	return false
}

func (m *stateManager) invalEpochNow() uint64 { return m.invalEpoch.Load() }

func (m *stateManager) noteInvalidationLocked(key string) {
	e := m.invalEpoch.Add(1)
	m.invalRing[e%recentInvalidations] = invalRecord{epoch: e, key: key}
}

// invalidatedSinceLocked reports whether key may have been invalidated
// after epoch. TritonDrive: an invalidation not recorded -- of a change
// that recalled nothing, or of everything -- counts for every key.
func (m *stateManager) invalidatedSinceLocked(key string, epoch uint64) bool {
	now := m.invalEpoch.Load()
	if now == epoch {
		return false
	}
	if now-epoch >= recentInvalidations {
		return true // too many to check; be conservative
	}
	for e := epoch + 1; e <= now; e++ {
		if r := m.invalRing[e%recentInvalidations]; r.epoch != e || r.key == key {
			return true
		}
	}
	return false
}

type invalRecord struct {
	epoch uint64
	key   string
}

// startRecall starts recalling d in the background, if it isn't already
// being recalled.
func (m *stateManager) startRecall(d *delegState) {
	m.mu.Lock()
	if d.recalling || d.revoked || isClosed(d.done) {
		m.mu.Unlock()
		return
	}
	d.recalling = true
	m.mu.Unlock()
	if !m.s.addWork() {
		return // server closed
	}
	m.s.stats.recalls.Add(1)
	go func() {
		defer m.s.wg.Done()
		m.recall(d)
	}()
}

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// recall sends CB_RECALL for d until the client acknowledges it, then
// waits for the client to return the delegation. If the client doesn't
// return it within the lease time, the delegation is revoked.
func (m *stateManager) recall(d *delegState) {
	s := m.s
	ctx := s.ctx
	start := time.Now()
	// deadline is when to give up waiting for the client to return the
	// delegation. It's set once a CB_RECALL has been sent, so recalls
	// queued behind others to the same client aren't penalized.
	var deadline time.Time
	// TritonDrive: hard is when to give up, whatever happened, with a
	// RecallTimeout: the change waiting may wait that long at most.
	var hard time.Time
	if s.RecallTimeout > 0 {
		hard = start.Add(s.RecallTimeout)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, hard)
		defer cancel()
	}
	revoke := func(why string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if !isClosed(d.done) {
			s.logf("nfsv4: revoking delegation from client %#x (%s): %s", d.client.id, d.client.info.ImplName, why)
			m.revokeDelegLocked(d)
		}
	}
	wait := func(dur time.Duration) bool {
		t := time.NewTimer(dur)
		defer t.Stop()
		select {
		case <-d.done:
			return false
		case <-ctx.Done():
			// At the hard deadline, the loop revokes it.
			return !hard.IsZero() && s.ctx.Err() == nil
		case <-t.C:
			return true
		}
	}

	for attempt := 0; ; attempt++ {
		if isClosed(d.done) || s.ctx.Err() != nil {
			return
		}
		now := time.Now()
		if !hard.IsZero() && !now.Before(hard) {
			revoke(fmt.Sprintf("not returned within %v", s.RecallTimeout))
			return
		}
		if !deadline.IsZero() && now.After(deadline) {
			revoke("not returned within the lease time")
			return
		}
		if deadline.IsZero() && now.Sub(start) > s.LeaseTime {
			revoke("no working callback channel")
			return
		}
		m.mu.Lock()
		sess := m.clientBackchannelLocked(d.client)
		leaseExpired := now.Sub(d.client.lastRenew) > s.LeaseTime
		m.mu.Unlock()
		if sess == nil {
			if leaseExpired {
				// A courtesy client, gone for now. Don't make
				// the FS wait for it.
				revoke("client's lease expired")
				return
			}
			// The client may reconnect and bind a new backchannel.
			if !wait(time.Second) {
				return
			}
			continue
		}
		st, err := m.sendRecall(ctx, sess, d)
		if deadline.IsZero() && (err == nil || attempt >= 2) {
			deadline = time.Now().Add(s.LeaseTime)
		}
		switch {
		case err != nil:
			s.debugf("nfsv4: CB_RECALL to client %#x: %v", d.client.id, err)
			if !wait(time.Second) {
				return
			}
		case st == OK:
			// Acknowledged. Wait for DELEGRETURN.
			if wait(time.Until(deadline)) {
				revoke("not returned after recall")
			}
			return
		case st == ErrDelay:
			if !wait(100 * time.Millisecond) {
				return
			}
		case st == ErrBadHandle || st == ErrBadStateID:
			// The client doesn't know about the delegation. Either
			// it hasn't processed the reply granting it yet, or
			// it already returned it and the DELEGRETURN is in
			// flight. Give it a moment either way.
			if !wait(250 * time.Millisecond) {
				return
			}
			m.mu.Lock()
			replySent := d.replySent
			m.mu.Unlock()
			if replySent && attempt >= 4 {
				revoke(fmt.Sprintf("client doesn't recognize it (%v)", st))
				return
			}
		default:
			s.debugf("nfsv4: CB_RECALL to client %#x: %v", d.client.id, st)
			if !wait(time.Second) {
				return
			}
		}
	}
}

// sendRecall sends one CB_COMPOUND with CB_SEQUENCE and CB_RECALL for d
// over sess's backchannel. It returns the status of the compound.
func (m *stateManager) sendRecall(ctx context.Context, sess *session, d *delegState) (Status, error) {
	m.mu.Lock()
	replySent := d.replySent
	m.mu.Unlock()
	var refer *referringCall
	if !replySent {
		// The reply granting the delegation may not have reached
		// the client yet. Tell it which request to wait for.
		refer = &referringCall{sess: d.grantSess, seq: d.grantSeq, slot: d.grantSlot}
	}
	return m.callback(ctx, sess, refer, func(e *xdr.Encoder) {
		e.Uint32(uint32(CBOpRecall))
		encodeStateID(e, d.stateID())
		e.Bool(false) // truncate
		e.Opaque(d.fh)
	})
}

// referringCall is a request a callback may overtake, for CB_SEQUENCE's
// referring call list: the client waits for its reply first.
type referringCall struct {
	sess      sessionID
	seq, slot uint32
}

// callback sends one CB_COMPOUND over sess's backchannel: CB_SEQUENCE,
// referring to refer if it is set, then the operation op encodes. It
// returns the status of the compound. TritonDrive: recalls and lock
// notices share it.
func (m *stateManager) callback(ctx context.Context, sess *session, refer *referringCall, op func(e *xdr.Encoder)) (Status, error) {
	c := m.backConn(sess)
	if c == nil {
		return 0, errConnClosed
	}
	sess.cbMu.Lock()
	defer sess.cbMu.Unlock()

	seq := sess.cbSeq + 1
	var e xdr.Encoder
	e.String("")         // tag
	e.Uint32(sess.minor) // minorversion
	e.Uint32(0)          // callback_ident (unused in 4.1)
	e.Uint32(2)          // two operations
	e.Uint32(uint32(CBOpSequence))
	e.FixedOpaque(sess.id[:])
	e.Uint32(seq)
	e.Uint32(0) // slot
	e.Uint32(0) // highest slot
	e.Bool(false)
	if refer != nil {
		e.Uint32(1)
		e.FixedOpaque(refer.sess[:])
		e.Uint32(1)
		e.Uint32(refer.seq)
		e.Uint32(refer.slot)
	} else {
		e.Uint32(0)
	}
	op(&e)

	cctx, cancel := context.WithTimeout(ctx, cbCallTimeout)
	defer cancel()
	res, err := c.call(cctx, sess.cbProg, cbVersion, cbCompoundProc, sess.cbCred, e.Bytes())
	if err != nil {
		return 0, err
	}
	rd := xdr.NewDecoder(res)
	status := Status(rd.Uint32())
	rd.Opaque(maxOpaque) // tag
	n := rd.Uint32()
	if err := rd.Err(); err != nil {
		return 0, err
	}
	if n == 0 {
		return status, nil
	}
	if op := CBOp(rd.Uint32()); op != CBOpSequence {
		return 0, fmt.Errorf("unexpected first callback result %v", op)
	}
	seqStatus := Status(rd.Uint32())
	switch seqStatus {
	case OK, ErrRetryUncachedRep, ErrSeqMisordered:
		// The slot's sequence ID advanced (or we lost track of it);
		// use the next one either way.
		sess.cbSeq = seq
	}
	if seqStatus != OK {
		if seqStatus == ErrRetryUncachedRep || seqStatus == ErrSeqMisordered {
			return ErrDelay, nil
		}
		return seqStatus, nil
	}
	if rd.Err() != nil {
		return 0, errors.New("short CB_SEQUENCE result")
	}
	return status, nil
}
