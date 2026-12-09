package nfs

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// NFSv4 callbacks (ADR-0043): lock notices, and delegations recalled
// before a change, at the wire.

// back4 is an NFSv4 client with a backchannel, whose callbacks are
// recorded.
type back4 struct {
	*client4
	cb *nfs4client.Recorder
}

// v4back connects as the client named owner, at NFSv4.2, with a
// backchannel.
func (e *env) v4back(owner string) *back4 {
	e.t.Helper()
	nc, err := net.Dial("tcp", e.addr)
	if err != nil {
		e.t.Fatal(err)
	}
	c := nfs4client.New(nc)
	c.MinorVersion = 2
	rec := nfs4client.NewRecorder()
	c.Callback = rec.Handle
	e.t.Cleanup(func() { c.Close() })
	if err := c.Setup(owner, true); err != nil {
		e.t.Fatal(err)
	}
	return &back4{client4: &client4{t: e.t, c: c, owner: owner}, cb: rec}
}

// opened4 is an OPEN's result.
type opened4 struct {
	st    nfsv4.Status
	sid   stateid
	fh    []byte
	flags uint32  // rflags
	deleg stateid // the read delegation granted, if any
	// delegated reports a read delegation; why is the reason for none
	// the client asked for (why_no_delegation4).
	delegated bool
	why       uint32
}

// openWith opens name in the folder dir, returning the whole result.
func (c *client4) openWith(dir, name string, o open4) opened4 {
	c.t.Helper()
	var ops []nfsv4.Op
	r := c.compound(func(b *nfs4client.Compound) {
		ops = at(b, dir)
		o.put(b, name)
		b.Op(nfsv4.OpGetFH)
	})
	var res opened4
	if res.st = c.status(r, append(ops, nfsv4.OpOpen)...); res.st != nfsv4.OK {
		return res
	}
	d := r.D
	copy(res.sid[:], d.FixedOpaque(16))
	d.Bool()
	d.Uint64()
	d.Uint64()
	res.flags = d.Uint32()
	for n := d.Uint32(); n > 0; n-- {
		d.Uint32()
	}
	switch d.Uint32() {
	case 1: // OPEN_DELEGATE_READ
		res.delegated = true
		copy(res.deleg[:], d.FixedOpaque(16))
		d.Bool()      // recall
		d.Uint32()    // ace type
		d.Uint32()    // flag
		d.Uint32()    // mask
		d.String(128) // who
	case 3: // OPEN_DELEGATE_NONE_EXT
		res.why = d.Uint32()
		if res.why == 1 || res.why == 2 {
			d.Bool()
		}
	}
	c.ok(r, nfsv4.OpGetFH)
	res.fh = r.D.Opaque(128)
	return res
}

// TestNFSv4LockNotices: a client waiting for a lock is told when one of
// the file's locks goes, whichever protocol held it -- another protocol's,
// another NFSv4 client's, one that lapsed -- naming its file and its own
// lock owner, as Linux's client matches them. A lock asked for without
// waiting is not told of, and OPEN says notices may come.
func TestNFSv4LockNotices(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	one := e.v4back("one")
	op := one.openWith("/media", "a.txt", open4{access: 3, owner: "o"})
	if op.st != nfsv4.OK || op.flags&0x20 == 0 {
		t.Fatalf("OPEN: %v, flags %#x lack OPEN4_RESULT_MAY_NOTIFY_LOCK", op.st, op.flags)
	}
	fh := op.fh
	told := func(what string) {
		t.Helper()
		c, ok := one.cb.Next(3 * time.Second)
		if !ok {
			t.Fatalf("%s: no CB_NOTIFY_LOCK", what)
		}
		if c.Op != nfsv4.CBOpNotifyLock || !bytes.Equal(c.FH, fh) || c.ClientID != one.c.ClientID || string(c.Owner) != "lo1" {
			t.Fatalf("%s: callback %+v", what, c)
		}
	}
	notTold := func(what string) {
		t.Helper()
		if c, ok := one.cb.Next(300 * time.Millisecond); ok {
			t.Fatalf("%s: told %+v", what, c)
		}
	}

	// Waiting for SMB's lock.
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 9, Holder: "alice over SMB"}, false); err != nil {
		t.Fatal(err)
	}
	if _, dn, st := one.lock(fh, lock4{write: true, wait: true, off: 0, length: 1, open: op.sid, owner: "lo1"}); st != nfsv4.ErrDenied || dn.owner != "alice over SMB" {
		t.Fatalf("a blocking LOCK under SMB's lock: %v %+v", st, dn)
	}
	notTold("before SMB's lock goes")
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	told("SMB's lock released")
	notices := func(want uint64) {
		t.Helper()
		// Counted once the client has answered.
		deadline := time.Now().Add(2 * time.Second)
		for e.srv.v4.Stats().LockNotices != want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if n := e.srv.v4.Stats().LockNotices; n != want {
			t.Errorf("LockNotices = %d, want %d", n, want)
		}
	}
	notices(1)
	lsid, _, st := one.lock(fh, lock4{write: true, wait: true, off: 0, length: 1, open: op.sid, owner: "lo1"})
	if st != nfsv4.OK {
		t.Fatalf("LOCK once told: %v", st)
	}
	one.unlock(fh, lsid, 0, ^uint64(0))
	lsid[0], lsid[1], lsid[2], lsid[3] = 0, 0, 0, 0 // the current seqid, whatever it is

	// Asked for without waiting: not told.
	e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 9}, false)
	if _, _, st := one.lock(fh, lock4{write: true, off: 0, length: 1, existingLocker: true, lock: lsid}); st != nfsv4.ErrDenied {
		t.Fatalf("a LOCK under SMB's lock: %v", st)
	}
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	notTold("a lock that did not wait")

	// Waiting for another NFSv4 client's lock.
	two := e.v4client("two", 2)
	tsid, _, _ := two.open("/media", "a.txt", open4{access: 3, owner: "o"})
	tl, _, st := two.lock(fh, lock4{write: true, off: 0, length: 5, open: tsid, owner: "lo2"})
	if st != nfsv4.OK {
		t.Fatalf("two's LOCK: %v", st)
	}
	if _, _, st := one.lock(fh, lock4{write: false, wait: true, off: 2, length: 1, existingLocker: true, lock: lsid}); st != nfsv4.ErrDenied {
		t.Fatalf("a blocking LOCK under two's: %v", st)
	}
	notTold("before two unlocks")
	two.unlock(fh, tl, 0, ^uint64(0))
	told("two unlocked")

	// Waiting for a lock that lapses: told within a second or so.
	e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: vfs.LockOwner{Protocol: "webdav", ID: 3}, Kind: vfs.WriteLock, Start: 0, End: vfs.MaxOffset, Expires: time.Now().Add(time.Second)}, false)
	if _, _, st := one.lock(fh, lock4{write: true, wait: true, off: 0, length: 1, existingLocker: true, lock: lsid}); st != nfsv4.ErrDenied {
		t.Fatalf("a blocking LOCK under WebDAV's lock: %v", st)
	}
	told("WebDAV's lock lapsed")

	// A client without a backchannel waits by asking again: it is told
	// nothing, and nothing fails.
	three := e.v4client("three", 1)
	hsid, _, _ := three.open("/media", "a.txt", open4{access: 3, owner: "o"})
	e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 9}, false)
	if _, _, st := three.lock(fh, lock4{write: true, wait: true, off: 0, length: 1, open: hsid, owner: "lo3"}); st != nfsv4.ErrDenied {
		t.Fatalf("three's blocking LOCK: %v", st)
	}
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	time.Sleep(200 * time.Millisecond)
	notices(3)
}
