package nfs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// NFSv4 at the wire (ADR-0031), with the fork's test client: what the
// kernel tests cannot reach, and everything without root.

// enc and dec are the test client's XDR encoder and decoder.
type enc interface {
	Uint32(uint32)
	Uint64(uint64)
	Bool(bool)
	String(string)
	Opaque([]byte)
	FixedOpaque([]byte)
}

type dec interface {
	Uint32() uint32
	Uint64() uint64
	Bool() bool
	String(int) string
	Opaque(int) []byte
	FixedOpaque(int) []byte
	Err() error
}

// client4 is an NFSv4 client of an env's server, with a session.
type client4 struct {
	t     *testing.T
	c     *nfs4client.Client
	owner string
}

// v4client connects as the client named owner, with the minor version.
func (e *env) v4client(owner string, minor uint32) *client4 {
	e.t.Helper()
	nc, err := net.Dial("tcp", e.addr)
	if err != nil {
		e.t.Fatal(err)
	}
	c := nfs4client.New(nc)
	c.MinorVersion = minor
	e.t.Cleanup(func() { c.Close() })
	if err := c.Setup(owner, false); err != nil {
		e.t.Fatal(err)
	}
	return &client4{t: e.t, c: c, owner: owner}
}

// stateid is a stateid4, as sent.
type stateid [16]byte

// compound runs a COMPOUND after a SEQUENCE.
func (c *client4) compound(build func(b *nfs4client.Compound)) *nfs4client.Result {
	c.t.Helper()
	b, slot := c.c.Seq()
	build(b)
	r, err := c.c.DoSeq(b, slot)
	if err != nil {
		c.t.Fatal(err)
	}
	return r
}

// at appends PUTROOTFH and a LOOKUP for each element of p, returning the
// operations.
func at(b *nfs4client.Compound, p string) []nfsv4.Op {
	b.Op(nfsv4.OpPutRootFH)
	ops := []nfsv4.Op{nfsv4.OpPutRootFH}
	for _, el := range strings.Split(strings.Trim(p, "/"), "/") {
		if el != "" {
			b.Op(nfsv4.OpLookup).String(el)
			ops = append(ops, nfsv4.OpLookup)
		}
	}
	return ops
}

// ok reads results that must all succeed.
func (c *client4) ok(r *nfs4client.Result, ops ...nfsv4.Op) {
	c.t.Helper()
	for _, op := range ops {
		if st, err := r.Next(op); err != nil || st != nfsv4.OK {
			c.t.Fatalf("%v: %v, %v", op, st, err)
		}
	}
}

// status reads results up to the last, which it returns the status of.
func (c *client4) status(r *nfs4client.Result, ops ...nfsv4.Op) nfsv4.Status {
	c.t.Helper()
	c.ok(r, ops[:len(ops)-1]...)
	st, err := r.Next(ops[len(ops)-1])
	if err != nil {
		c.t.Fatal(err)
	}
	return st
}

// fh returns the handle of p.
func (c *client4) fh(p string) []byte {
	c.t.Helper()
	var ops []nfsv4.Op
	r := c.compound(func(b *nfs4client.Compound) { ops = at(b, p); b.Op(nfsv4.OpGetFH) })
	c.ok(r, ops...)
	c.ok(r, nfsv4.OpGetFH)
	return r.D.Opaque(128)
}

// open4 is how an OPEN is asked.
type open4 struct {
	access, deny uint32
	owner        string
	create       bool
	how          uint32  // createhow4's mode
	verf         [8]byte // for an exclusive create
	mode         int     // the mode to create with; -1 for none
	truncate     bool    // a size of 0 among the attributes
	claimFH      bool    // CLAIM_FH on the current filehandle, not CLAIM_NULL
	previous     bool    // CLAIM_PREVIOUS: a reclaim
	reclaimRead  bool    // of a read delegation too
}

// fattrMode encodes a fattr4 setting the mode, or nothing for -1.
func fattrMode(e enc, mode int) { fattrSet(e, false, mode) }

// fattrSet encodes a fattr4 setting the size to 0 if truncate, and the
// mode unless it is -1.
func fattrSet(e enc, truncate bool, mode int) {
	var w0, w1 uint32
	var vals []byte
	if truncate {
		w0 = 1 << nfsv4.AttrSize
		vals = append(vals, 0, 0, 0, 0, 0, 0, 0, 0)
	}
	if mode >= 0 {
		w1 = 1 << (nfsv4.AttrMode - 32)
		vals = append(vals, 0, 0, byte(mode>>8), byte(mode))
	}
	e.Uint32(2)
	e.Uint32(w0)
	e.Uint32(w1)
	e.Opaque(vals)
}

// open appends an OPEN of name in the current folder (or, claiming by
// handle, of the current file).
func (o open4) put(b *nfs4client.Compound, name string) {
	e := b.Op(nfsv4.OpOpen)
	e.Uint32(0)
	e.Uint32(o.access)
	e.Uint32(o.deny)
	e.Uint64(0)
	e.String(o.owner)
	if o.create {
		e.Uint32(1)
		e.Uint32(o.how)
		switch o.how {
		case 0, 1:
			fattrSet(e, o.truncate, o.mode)
		case 3:
			e.FixedOpaque(o.verf[:])
			fattrSet(e, o.truncate, o.mode)
		}
	} else {
		e.Uint32(0)
	}
	switch {
	case o.previous:
		e.Uint32(1) // CLAIM_PREVIOUS
		if o.reclaimRead {
			e.Uint32(1) // OPEN_DELEGATE_READ
		} else {
			e.Uint32(0) // no delegation
		}
	case o.claimFH:
		e.Uint32(4)
	default:
		e.Uint32(0)
		e.String(name)
	}
}

// readOpen reads an OPEN's result after its status: the stateid.
func readOpen(d dec) stateid {
	var s stateid
	copy(s[:], d.FixedOpaque(16))
	d.Bool()
	d.Uint64()
	d.Uint64()
	d.Uint32()
	for n := d.Uint32(); n > 0; n-- {
		d.Uint32()
	}
	d.Uint32() // no delegation
	return s
}

// open opens name in the folder dir, returning the stateid and the file's
// handle; the status if it fails.
func (c *client4) open(dir, name string, o open4) (stateid, []byte, nfsv4.Status) {
	c.t.Helper()
	var ops []nfsv4.Op
	r := c.compound(func(b *nfs4client.Compound) {
		ops = at(b, dir)
		o.put(b, name)
		b.Op(nfsv4.OpGetFH)
	})
	if st := c.status(r, append(ops, nfsv4.OpOpen)...); st != nfsv4.OK {
		return stateid{}, nil, st
	}
	sid := readOpen(r.D)
	c.ok(r, nfsv4.OpGetFH)
	return sid, r.D.Opaque(128), nfsv4.OK
}

// on runs ops on the file fh: PUTFH, then what build appends.
func (c *client4) on(fh []byte, build func(b *nfs4client.Compound)) *nfs4client.Result {
	c.t.Helper()
	r := c.compound(func(b *nfs4client.Compound) {
		b.Op(nfsv4.OpPutFH).Opaque(fh)
		build(b)
	})
	c.ok(r, nfsv4.OpPutFH)
	return r
}

func (c *client4) write(fh []byte, sid stateid, off uint64, data string, stable uint32) nfsv4.Status {
	c.t.Helper()
	r := c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpWrite)
		e.FixedOpaque(sid[:])
		e.Uint64(off)
		e.Uint32(stable)
		e.Opaque([]byte(data))
	})
	return c.status(r, nfsv4.OpWrite)
}

func (c *client4) read(fh []byte, sid stateid, off uint64, n uint32) (string, nfsv4.Status) {
	c.t.Helper()
	r := c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpRead)
		e.FixedOpaque(sid[:])
		e.Uint64(off)
		e.Uint32(n)
	})
	if st := c.status(r, nfsv4.OpRead); st != nfsv4.OK {
		return "", st
	}
	r.D.Bool()
	return string(r.D.Opaque(1 << 20)), nfsv4.OK
}

// lock4 is a LOCK asked for.
type lock4 struct {
	write          bool
	wait           bool // READW_LT or WRITEW_LT: a blocking lock
	reclaim        bool
	off, length    uint64
	open           stateid // with owner: a new lock owner
	owner          string
	lock           stateid // else: an existing lock state
	existingLocker bool
}

// denied4 is a LOCK4denied.
type denied4 struct {
	off, length uint64
	write       bool
	client      uint64
	owner       string
}

func readDenied(d dec) denied4 {
	return denied4{off: d.Uint64(), length: d.Uint64(), write: d.Uint32() == 2, client: d.Uint64(), owner: string(d.Opaque(1024))}
}

func (c *client4) lock(fh []byte, l lock4) (stateid, denied4, nfsv4.Status) {
	c.t.Helper()
	r := c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpLock)
		typ := uint32(1)
		if l.write {
			typ = 2
		}
		if l.wait {
			typ += 2
		}
		e.Uint32(typ)
		e.Bool(l.reclaim)
		e.Uint64(l.off)
		e.Uint64(l.length)
		e.Bool(!l.existingLocker)
		if l.existingLocker {
			e.FixedOpaque(l.lock[:])
			e.Uint32(0)
		} else {
			e.Uint32(0)
			e.FixedOpaque(l.open[:])
			e.Uint32(0)
			e.Uint64(c.c.ClientID)
			e.String(l.owner)
		}
	})
	st := c.status(r, nfsv4.OpLock)
	var sid stateid
	var dn denied4
	switch st {
	case nfsv4.OK:
		copy(sid[:], r.D.FixedOpaque(16))
	case nfsv4.ErrDenied:
		dn = readDenied(r.D)
	}
	return sid, dn, st
}

func (c *client4) unlock(fh []byte, lock stateid, off, length uint64) nfsv4.Status {
	c.t.Helper()
	r := c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpLockU)
		e.Uint32(2)
		e.Uint32(0)
		e.FixedOpaque(lock[:])
		e.Uint64(off)
		e.Uint64(length)
	})
	return c.status(r, nfsv4.OpLockU)
}

// change returns fh's change attribute.
func (c *client4) change(fh []byte) uint64 {
	c.t.Helper()
	r := c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpGetAttr)
		e.Uint32(1)
		e.Uint32(1 << nfsv4.AttrChange)
	})
	c.ok(r, nfsv4.OpGetAttr)
	for n := r.D.Uint32(); n > 0; n-- {
		r.D.Uint32()
	}
	r.D.Uint32() // values' length
	return r.D.Uint64()
}

// list lists a folder's names with READDIR.
func (c *client4) list(p string) []string {
	c.t.Helper()
	var ops []nfsv4.Op
	r := c.compound(func(b *nfs4client.Compound) {
		ops = at(b, p)
		e := b.Op(nfsv4.OpReadDir)
		e.Uint64(0)
		e.Uint64(0)
		e.Uint32(8192)
		e.Uint32(32768)
		e.Uint32(0) // no attributes
	})
	c.ok(r, append(ops, nfsv4.OpReadDir)...)
	r.D.Uint64()
	var names []string
	for r.D.Bool() {
		r.D.Uint64()
		names = append(names, r.D.String(1024))
		r.D.Uint32() // empty bitmap
		r.D.Opaque(0)
	}
	return names
}

// TestNFSv4Shares: the pseudo-root holds the shares the client's network
// may use, by name; a share's handles are NFSv3's; taking the share off the
// network makes them stale.
func TestNFSv4Shares(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("hello"), 0o644)
	c := e.v4client("one", 2)

	if names := c.list("/"); !slices.Equal(names, []string{"media"}) {
		t.Fatalf("the pseudo-root lists %q", names)
	}
	if names := c.list("/media"); !slices.Contains(names, "a.txt") || !slices.Contains(names, "sub") || slices.Contains(names, ".snapshots") {
		t.Fatalf("the share lists %q", names)
	}
	r := c.compound(func(b *nfs4client.Compound) { at(b, "/nosuch") })
	if st := c.status(r, nfsv4.OpPutRootFH, nfsv4.OpLookup); st != nfsv4.ErrNoEnt {
		t.Fatalf("an unknown share: %v", st)
	}
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	fh := c.fh("/media/a.txt")
	if !bytes.Equal(fh, encodeHandle(7, a.ID)) {
		t.Fatalf("the handle %x is not NFSv3's", fh)
	}
	// Up from the share's folder is the pseudo-root.
	r = c.compound(func(b *nfs4client.Compound) {
		at(b, "/media")
		b.Op(nfsv4.OpLookupp)
		b.Op(nfsv4.OpGetFH)
	})
	c.ok(r, nfsv4.OpPutRootFH, nfsv4.OpLookup, nfsv4.OpLookupp, nfsv4.OpGetFH)
	if got := r.D.Opaque(128); !bytes.Equal(got, rootHandle) {
		t.Fatalf("the share's parent is %x", got)
	}

	e.hosts.set()
	if names := c.list("/"); len(names) != 0 {
		t.Fatalf("with no shares, the pseudo-root lists %q", names)
	}
	r = c.compound(func(b *nfs4client.Compound) { b.Op(nfsv4.OpPutFH).Opaque(fh) })
	if st := c.status(r, nfsv4.OpPutFH); st != nfsv4.ErrStale {
		t.Fatalf("a handle of a share taken away: %v", st)
	}
}

// TestNFSv4Changes: files made by OPEN, written unstably and committed,
// read back; folders, links and renames; SETATTR; every change moves the
// change attribute.
func TestNFSv4Changes(t *testing.T) {
	e := newEnv(t, time.Minute)
	c := e.v4client("one", 2)
	dir := c.fh("/media")
	before := c.change(dir)

	sid, fh, st := c.open("/media", "new.txt", open4{access: 3, owner: "o1", create: true, how: 0, mode: 0o600})
	if st != nfsv4.OK {
		t.Fatalf("OPEN create: %v", st)
	}
	if c.change(dir) == before {
		t.Error("the folder's change attribute did not move")
	}
	ch := c.change(fh)
	if st := c.write(fh, sid, 0, "hello, ", 0); st != nfsv4.OK {
		t.Fatalf("WRITE: %v", st)
	}
	if st := c.write(fh, sid, 7, "world", 0); st != nfsv4.OK {
		t.Fatalf("WRITE: %v", st)
	}
	if c.change(fh) == ch {
		t.Error("the file's change attribute did not move with unstable writes")
	}
	if got, st := c.read(fh, sid, 0, 100); got != "hello, world" || st != nfsv4.OK {
		t.Fatalf("READ before COMMIT: %q, %v", got, st)
	}
	r := c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpCommit)
		e.Uint64(0)
		e.Uint32(0)
	})
	c.ok(r, nfsv4.OpCommit)
	if b, err := e.vol.ReadFile(ctx, "media/new.txt"); string(b) != "hello, world" || err != nil {
		t.Fatalf("the volume has %q, %v", b, err)
	}
	if fi, _ := e.vol.Stat(ctx, "media/new.txt"); fi.Mode.Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode)
	}

	// SETATTR: truncate and chmod.
	r = c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpSetAttr)
		e.FixedOpaque(sid[:])
		e.Uint32(2)
		e.Uint32(1 << nfsv4.AttrSize)
		e.Uint32(1 << (nfsv4.AttrMode - 32))
		e.Opaque([]byte{0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0x01, 0xa4})
	})
	c.ok(r, nfsv4.OpSetAttr)
	if b, _ := e.vol.ReadFile(ctx, "media/new.txt"); string(b) != "hello" {
		t.Errorf("after SETATTR size: %q", b)
	}
	// Writes not yet committed go first, so they cannot undo a truncation.
	c.write(fh, sid, 5, " there", 0)
	r = c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpSetAttr)
		e.FixedOpaque(sid[:])
		e.Uint32(1)
		e.Uint32(1 << nfsv4.AttrSize)
		e.Opaque([]byte{0, 0, 0, 0, 0, 0, 0, 5})
	})
	c.ok(r, nfsv4.OpSetAttr)
	if got, _ := c.read(fh, sid, 0, 100); got != "hello" {
		t.Errorf("after truncating over unstable writes: %q", got)
	}
	if b, _ := e.vol.ReadFile(ctx, "media/new.txt"); string(b) != "hello" {
		t.Errorf("the volume after truncating over unstable writes: %q", b)
	}
	if fi, _ := e.vol.Stat(ctx, "media/new.txt"); fi.Mode.Perm() != 0o644 {
		t.Errorf("after SETATTR mode: %v", fi.Mode)
	}

	// A folder, a link, a hard link, a rename and a removal.
	r = c.on(dir, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpCreate)
		e.Uint32(uint32(nfsv4.TypeDir))
		e.String("d")
		fattrMode(e, 0o750)
		b.Op(nfsv4.OpPutFH).Opaque(dir)
		e = b.Op(nfsv4.OpCreate)
		e.Uint32(uint32(nfsv4.TypeSymlink))
		e.String("d/x")
		e.String("ln")
		fattrMode(e, -1)
		b.Op(nfsv4.OpPutFH).Opaque(fh)
		b.Op(nfsv4.OpSaveFH)
		b.Op(nfsv4.OpPutFH).Opaque(dir)
		b.Op(nfsv4.OpLink).String("hard.txt")
	})
	skipCreate := func() { // the change info and the attributes set
		r.D.Bool()
		r.D.Uint64()
		r.D.Uint64()
		for n := r.D.Uint32(); n > 0; n-- {
			r.D.Uint32()
		}
	}
	c.ok(r, nfsv4.OpCreate)
	skipCreate()
	c.ok(r, nfsv4.OpPutFH, nfsv4.OpCreate)
	skipCreate()
	c.ok(r, nfsv4.OpPutFH, nfsv4.OpSaveFH, nfsv4.OpPutFH, nfsv4.OpLink)
	if fi, err := e.vol.Stat(ctx, "media/d"); err != nil || !fi.IsDir || fi.Mode.Perm() != 0o750 {
		t.Errorf("the folder: %+v, %v", fi, err)
	}
	if tgt, _ := e.vol.Readlink(ctx, "media/ln"); tgt != "d/x" {
		t.Errorf("the link's target %q", tgt)
	}
	if fi, _ := e.vol.Stat(ctx, "media/hard.txt"); fi.Links != 2 {
		t.Errorf("the hard link: %+v", fi)
	}
	r = c.on(dir, func(b *nfs4client.Compound) {
		b.Op(nfsv4.OpSaveFH)
		e := b.Op(nfsv4.OpRename)
		e.String("hard.txt")
		e.String("moved.txt")
		b.Op(nfsv4.OpRemove).String("new.txt")
	})
	c.ok(r, nfsv4.OpSaveFH, nfsv4.OpRename)
	for range 2 {
		r.D.Bool()
		r.D.Uint64()
		r.D.Uint64()
	}
	c.ok(r, nfsv4.OpRemove)
	if b, err := e.vol.ReadFile(ctx, "media/moved.txt"); string(b) != "hello" || err != nil {
		t.Errorf("moved: %q, %v", b, err)
	}
	if _, err := e.vol.Stat(ctx, "media/new.txt"); err == nil {
		t.Error("new.txt is still there")
	}
}

// TestNFSv4Creates: GUARDED4 and exclusive creates refuse a file that is
// there -- but for a resent exclusive create, with the same verifier.
func TestNFSv4Creates(t *testing.T) {
	e := newEnv(t, time.Minute)
	c := e.v4client("one", 2)
	excl := open4{access: 3, owner: "o", create: true, how: 3, verf: [8]byte{1, 2, 3}, mode: -1}
	_, fh, st := c.open("/media", "x", excl)
	if st != nfsv4.OK {
		t.Fatalf("an exclusive create: %v", st)
	}
	if _, again, st := c.open("/media", "x", excl); st != nfsv4.OK || !bytes.Equal(again, fh) {
		t.Fatalf("the same create resent: %v", st)
	}
	excl.verf[0] = 9
	if _, _, st := c.open("/media", "x", excl); st != nfsv4.ErrExist {
		t.Fatalf("another exclusive create: %v", st)
	}
	if _, _, st := c.open("/media", "x", open4{access: 1, owner: "o", create: true, how: 1, mode: 0o644}); st != nfsv4.ErrExist {
		t.Fatalf("a guarded create: %v", st)
	}
	if _, _, st := c.open("/media", "x", open4{access: 1, owner: "o", create: true, how: 0, mode: 0o644}); st != nfsv4.OK {
		t.Fatalf("an unchecked create of a file that is there: %v", st)
	}
	// One with a size of 0 truncates it, as O_TRUNC does.
	e.vol.WriteFile(ctx, "media/x", []byte("content"), 0o644)
	if _, _, st := c.open("/media", "x", open4{access: 3, owner: "o", create: true, how: 0, mode: 0o644, truncate: true}); st != nfsv4.OK {
		t.Fatalf("an unchecked create truncating: %v", st)
	}
	if fi, _ := e.vol.Stat(ctx, "media/x"); fi.Size != 0 {
		t.Fatalf("after an unchecked create truncating: %d bytes", fi.Size)
	}
}

// TestNFSv4ShareReservations: an open that denies others writing keeps
// another client's writing open out, not its reading one.
func TestNFSv4ShareReservations(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("hello"), 0o644)
	one, two := e.v4client("one", 2), e.v4client("two", 2)
	sid, fh, st := one.open("/media", "a.txt", open4{access: 1, deny: 2, owner: "o"})
	if st != nfsv4.OK {
		t.Fatal(st)
	}
	if _, _, st := two.open("/media", "a.txt", open4{access: 3, owner: "o"}); st != nfsv4.ErrShareDenied {
		t.Fatalf("opening for writing: %v", st)
	}
	if _, _, st := two.open("/media", "a.txt", open4{access: 1, owner: "o"}); st != nfsv4.OK {
		t.Fatalf("opening for reading: %v", st)
	}
	if st := two.write(fh, stateid{}, 0, "x", 2); st != nfsv4.ErrLocked {
		t.Fatalf("writing with the anonymous stateid: %v", st)
	}
	if st := one.write(fh, sid, 0, "x", 2); st != nfsv4.ErrOpenMode {
		t.Fatalf("writing through a reading open: %v", st)
	}
	r := one.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpClose)
		e.Uint32(0)
		e.FixedOpaque(sid[:])
	})
	one.ok(r, nfsv4.OpClose)
	if _, _, st := two.open("/media", "a.txt", open4{access: 3, owner: "o"}); st != nfsv4.OK {
		t.Fatalf("opening for writing once closed: %v", st)
	}
}

// TestNFSv4Locks: locks are the lock table's; a refused LOCK and LOCKT say
// what refuses them -- another client's lock owner, or another protocol's
// holder; a lock needs its open's access; a lock state with locks is not
// freed; reclaims outside a grace period are refused.
func TestNFSv4Locks(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	one, two := e.v4client("one", 2), e.v4client("two", 2)
	osid, fh, _ := one.open("/media", "a.txt", open4{access: 3, owner: "o"})
	tsid, _, _ := two.open("/media", "a.txt", open4{access: 3, owner: "o"})
	rsid, _, _ := two.open("/media", "a.txt", open4{access: 1, owner: "reader"})

	lsid, _, st := one.lock(fh, lock4{write: true, off: 0, length: 5, open: osid, owner: "lo1"})
	if st != nfsv4.OK {
		t.Fatalf("LOCK: %v", st)
	}
	held := e.vol.FileLocks(a.ID)
	if len(held) != 1 || held[0].Owner.Protocol != "nfs" || held[0].End != 4 || held[0].Kind != vfs.ExclusiveLock || held[0].Owner.ID != nfsv4.LockOwnerOf([]byte("one"), []byte("lo1")) {
		t.Fatalf("held = %+v", held)
	}
	_, dn, st := two.lock(fh, lock4{write: false, off: 3, length: 10, open: tsid, owner: "lo2"})
	if st != nfsv4.ErrDenied || dn != (denied4{0, 5, true, one.c.ClientID, "lo1"}) {
		t.Fatalf("a conflicting LOCK: %v %+v", st, dn)
	}
	r := two.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpLockT)
		e.Uint32(1)
		e.Uint64(4)
		e.Uint64(1)
		e.Uint64(two.c.ClientID)
		e.String("lo2")
	})
	if st := two.status(r, nfsv4.OpLockT); st != nfsv4.ErrDenied || readDenied(r.D).owner != "lo1" {
		t.Fatalf("LOCKT: %v", st)
	}
	if _, _, st := two.lock(fh, lock4{write: true, off: 0, length: 1, open: rsid, owner: "lo3"}); st != nfsv4.ErrOpenMode {
		t.Fatalf("a write lock through a reading open: %v", st)
	}
	if _, _, st := two.lock(fh, lock4{write: true, reclaim: true, off: 6, length: 1, open: tsid, owner: "lo2"}); st != nfsv4.ErrNoGrace {
		t.Fatalf("a reclaim with no grace period: %v", st)
	}

	// A lock state that holds locks is not freed; unlocked, it is.
	r = one.compound(func(b *nfs4client.Compound) { b.Op(nfsv4.OpFreeStateID).FixedOpaque(lsid[:]) })
	if st := one.status(r, nfsv4.OpFreeStateID); st != nfsv4.ErrLocksHeld {
		t.Fatalf("FREE_STATEID of a lock held: %v", st)
	}
	if st := one.unlock(fh, lsid, 0, ^uint64(0)); st != nfsv4.OK {
		t.Fatalf("LOCKU: %v", st)
	}
	if held := e.vol.FileLocks(a.ID); len(held) != 0 {
		t.Fatalf("after LOCKU: %+v", held)
	}
	r = one.compound(func(b *nfs4client.Compound) { b.Op(nfsv4.OpFreeStateID).FixedOpaque(lsid[:]) })
	one.ok(r, nfsv4.OpFreeStateID)

	// Another protocol's lock refuses, by its holder.
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.SharedLock, Start: 6, End: 9, Holder: "alice over SMB"}, false)
	if _, dn, st := one.lock(fh, lock4{write: true, off: 8, length: 1, open: osid, owner: "lo1"}); st != nfsv4.ErrDenied || dn != (denied4{6, 4, false, 0, "alice over SMB"}) {
		t.Fatalf("over SMB's lock: %v %+v", st, dn)
	}
	if got, st := one.read(fh, osid, 6, 2); st != nfsv4.OK || got != "67" {
		t.Fatalf("reading under SMB's shared lock: %q, %v", got, st)
	}
	if st := one.write(fh, osid, 7, "x", 2); st != nfsv4.ErrAccess {
		t.Fatalf("writing under SMB's shared lock: %v", st)
	}
	// A client's lock and NLM's bind each other.
	nlm := vfs.LockOwner{Protocol: "nfs", ID: 42}
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: nlm, Kind: vfs.ExclusiveLock, Start: 0, End: 0, Holder: "linux over NFS"}, false)
	if _, dn, st := one.lock(fh, lock4{write: false, off: 0, length: 1, open: osid, owner: "lo1"}); st != nfsv4.ErrDenied || dn.owner != "linux over NFS" {
		t.Fatalf("over NLM's lock: %v %+v", st, dn)
	}
}

// TestNFSv4ExtendedAttributes: GETXATTR, SETXATTR, LISTXATTRS and
// REMOVEXATTR name the volume's user.* attributes without the namespace;
// NFSv4.1 has none of them.
func TestNFSv4ExtendedAttributes(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("x"), 0o644)
	e.vol.SetXattr(ctx, "media/a.txt", "user.dos", []byte("from SMB"), vfs.XattrAny)
	c := e.v4client("one", 2)
	fh := c.fh("/media/a.txt")

	setx := func(option uint32, name, value string) nfsv4.Status {
		r := c.on(fh, func(b *nfs4client.Compound) {
			e := b.Op(nfsv4.OpSetXattr)
			e.Uint32(option)
			e.String(name)
			e.Opaque([]byte(value))
		})
		return c.status(r, nfsv4.OpSetXattr)
	}
	getx := func(name string) (string, nfsv4.Status) {
		r := c.on(fh, func(b *nfs4client.Compound) { b.Op(nfsv4.OpGetXattr).String(name) })
		st := c.status(r, nfsv4.OpGetXattr)
		if st != nfsv4.OK {
			return "", st
		}
		return string(r.D.Opaque(1 << 16)), st
	}
	if v, st := getx("dos"); v != "from SMB" || st != nfsv4.OK {
		t.Fatalf("GETXATTR: %q, %v", v, st)
	}
	if st := setx(0, "color", "blue"); st != nfsv4.OK {
		t.Fatalf("SETXATTR: %v", st)
	}
	if v, err := e.vol.GetXattr(ctx, "media/a.txt", "user.color"); string(v) != "blue" || err != nil {
		t.Fatalf("the volume's: %q, %v", v, err)
	}
	if st := setx(1, "color", "red"); st != nfsv4.ErrExist {
		t.Fatalf("SETXATTR4_CREATE of one there: %v", st)
	}
	if st := setx(2, "size", "big"); st != nfsv4.ErrNoXattr {
		t.Fatalf("SETXATTR4_REPLACE of one not there: %v", st)
	}
	if _, st := getx("nosuch"); st != nfsv4.ErrNoXattr {
		t.Fatalf("GETXATTR of one not there: %v", st)
	}
	// LISTXATTRS, in pages.
	var names []string
	for cookie := uint64(0); ; {
		r := c.on(fh, func(b *nfs4client.Compound) {
			e := b.Op(nfsv4.OpListXattrs)
			e.Uint64(cookie)
			e.Uint32(28) // room for one name a time
		})
		c.ok(r, nfsv4.OpListXattrs)
		cookie = r.D.Uint64()
		n := r.D.Uint32()
		if n > 1 {
			t.Fatalf("a page of %d names, in room for one", n)
		}
		for ; n > 0; n-- {
			names = append(names, r.D.String(255))
		}
		if r.D.Bool() {
			break
		}
	}
	if !slices.Equal(names, []string{"color", "dos"}) {
		t.Fatalf("LISTXATTRS: %q", names)
	}
	r := c.on(fh, func(b *nfs4client.Compound) { b.Op(nfsv4.OpRemoveXattr).String("color") })
	c.ok(r, nfsv4.OpRemoveXattr)
	if _, err := e.vol.GetXattr(ctx, "media/a.txt", "user.color"); err == nil {
		t.Fatal("REMOVEXATTR left it")
	}

	old := e.v4client("old", 1)
	r = old.on(fh, func(b *nfs4client.Compound) { b.Op(nfsv4.OpGetXattr).String("dos") })
	if st := old.status(r, nfsv4.OpIllegal); st != nfsv4.ErrOpIllegal {
		t.Fatalf("GETXATTR over NFSv4.1: %v", st)
	}
}

// TestNFSv4ReadOnly: a share read-only for the client's network, and a
// snapshot, refuse changes with NFS4ERR_ROFS, and ACCESS says so.
func TestNFSv4ReadOnly(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.WriteFile(ctx, "media/a.txt", []byte("x"), 0o644)
	e.hosts.set(e.grant(false))
	c := e.v4client("one", 2)
	if _, _, st := c.open("/media", "a.txt", open4{access: 3, owner: "o"}); st != nfsv4.ErrROFS {
		t.Fatalf("opening for writing: %v", st)
	}
	if _, _, st := c.open("/media", "b.txt", open4{access: 3, owner: "o", create: true, mode: 0o644}); st != nfsv4.ErrROFS {
		t.Fatalf("creating: %v", st)
	}
	fh := c.fh("/media/a.txt")
	r := c.on(fh, func(b *nfs4client.Compound) { b.Op(nfsv4.OpAccess).Uint32(0xff) })
	c.ok(r, nfsv4.OpAccess)
	r.D.Uint32()
	if got := r.D.Uint32(); got&(nfsv4.AccessModify|nfsv4.AccessExtend|nfsv4.AccessXattrWrite) != 0 || got&nfsv4.AccessRead == 0 {
		t.Fatalf("ACCESS on a read-only share: %#x", got)
	}
	// A refused SETATTR still says what it set: nothing.
	r = c.on(fh, func(b *nfs4client.Compound) {
		e := b.Op(nfsv4.OpSetAttr)
		e.FixedOpaque(make([]byte, 16))
		fattrMode(e, 0o600)
	})
	if st := c.status(r, nfsv4.OpSetAttr); st != nfsv4.ErrROFS {
		t.Fatalf("SETATTR on a read-only share: %v", st)
	}
	if n := r.D.Uint32(); n != 0 || r.D.Err() != nil {
		t.Fatalf("the refused SETATTR's attributes set: %d words, %v", n, r.D.Err())
	}
}

// TestNFSv4LeasesAndGrace: a client that stops renewing its lease loses
// its locks; after a restart, saved locks are held again and their client
// reclaims them in the grace period, which ends with its RECLAIM_COMPLETE;
// locks nobody reclaimed then go.
func TestNFSv4LeasesAndGrace(t *testing.T) {
	keep := &adaptertest.Keeper{}
	e := newEnv(t, time.Minute, func(c *Config) { c.Keeper = keep; c.Lease = 2 * time.Second })
	restore := func() {
		t.Helper()
		if err := e.srv.Restore(ctx, func(string) (*vfs.Volume, error) { return e.vol, nil }); err != nil {
			t.Fatal(err)
		}
	}
	restore()
	e.vol.WriteFile(ctx, "media/a.txt", []byte("0123456789"), 0o644)
	a, _ := e.vol.Stat(ctx, "media/a.txt")

	// A client that goes silent.
	c := e.v4client("quiet", 2)
	osid, fh, _ := c.open("/media", "a.txt", open4{access: 3, owner: "o"})
	if _, _, st := c.lock(fh, lock4{write: true, length: 1, open: osid, owner: "lo"}); st != nfsv4.OK {
		t.Fatal(st)
	}
	for deadline := time.Now().Add(10 * time.Second); len(e.vol.FileLocks(a.ID)) != 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a silent client kept its lock")
		}
	}
	if keep.Count("nfs4") != 0 {
		t.Fatal("its record stayed")
	}

	// Two lock owners of one client hold locks; the server restarts.
	c = e.v4client("lin", 2)
	osid, fh, _ = c.open("/media", "a.txt", open4{access: 3, owner: "o"})
	c.lock(fh, lock4{write: true, off: 0, length: 1, open: osid, owner: "kept"})
	c.lock(fh, lock4{write: true, off: 5, length: 1, open: osid, owner: "lost"})
	if keep.Count("nfs4") != 2 {
		t.Fatalf("%d records", keep.Count("nfs4"))
	}
	var rec lockRecord4
	for _, data := range must(keep.SavedLocks(ctx, "nfs4")) {
		json.Unmarshal(data, &rec)
	}
	if string(rec.Client) != "lin" || rec.Holder != "testclient over NFSv4" {
		t.Fatalf("a record: %+v", rec)
	}
	// The server restarts: the lock table starts empty.
	for _, l := range e.vol.FileLocks(a.ID) {
		e.vol.Unlock(a.ID, l.Owner, 0, vfs.MaxOffset)
	}
	e.restart()
	restore()
	if !e.srv.v4.InGrace() || len(e.vol.FileLocks(a.ID)) != 2 {
		t.Fatalf("after the restart: grace %v, locks %+v", e.srv.v4.InGrace(), e.vol.FileLocks(a.ID))
	}

	// Another client may not reclaim; this one may, what it held.
	other := e.v4client("other", 2)
	osid2, _, _ := other.open("/media", "a.txt", open4{access: 3, owner: "o"})
	if _, _, st := other.lock(fh, lock4{write: true, reclaim: true, off: 3, length: 1, open: osid2, owner: "x"}); st != nfsv4.ErrNoGrace {
		t.Fatalf("a reclaim by a client that held nothing: %v", st)
	}
	if _, dn, st := other.lock(fh, lock4{write: true, off: 0, length: 1, open: osid2, owner: "x"}); st != nfsv4.ErrDenied || dn.owner != "testclient over NFSv4" {
		t.Fatalf("a lock over one held again: %v %+v", st, dn)
	}
	c = e.v4client("lin", 2)
	r := c.compound(func(b *nfs4client.Compound) {
		b.Op(nfsv4.OpPutFH).Opaque(fh)
		open4{access: 3, owner: "o", previous: true}.put(b, "")
	})
	c.ok(r, nfsv4.OpPutFH, nfsv4.OpOpen)
	osid = readOpen(r.D)
	if _, _, st := c.lock(fh, lock4{write: true, reclaim: true, off: 0, length: 1, open: osid, owner: "kept"}); st != nfsv4.OK {
		t.Fatalf("the reclaim: %v", st)
	}
	r = c.compound(func(b *nfs4client.Compound) { b.Op(nfsv4.OpReclaimComplete).Bool(false) })
	c.ok(r, nfsv4.OpReclaimComplete)
	// At once, not after the lease time.
	for deadline := time.Now().Add(500 * time.Millisecond); e.srv.v4.InGrace(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the grace period went on after every client reclaimed")
		}
	}
	waitFor(t, "the unreclaimed lock to go", func() bool { return len(e.vol.FileLocks(a.ID)) == 1 })
	if held := e.vol.FileLocks(a.ID); held[0].Start != 0 || held[0].Owner.ID != nfsv4.LockOwnerOf([]byte("lin"), []byte("kept")) {
		t.Fatalf("held = %+v", held)
	}
	// The lock goes from the table first, its record just after.
	waitFor(t, "the unreclaimed lock's record to go", func() bool { return keep.Count("nfs4") == 1 })
}

// TestNFSv4ListingPages: a folder listed a page at a time gives every name
// once, though names come and go between pages.
func TestNFSv4ListingPages(t *testing.T) {
	e := newEnv(t, time.Minute)
	var want []string
	for i := range 30 {
		name := fmt.Sprintf("f%02d", i)
		e.vol.WriteFile(ctx, "media/"+name, nil, 0o644)
		want = append(want, name)
	}
	e.vol.Link(ctx, "media/f00", "media/f00-again") // two names, one id
	want = append(want, "f00-again", "sub")
	c := e.v4client("one", 2)
	dir := c.fh("/media")
	var got []string
	for cookie, page := uint64(0), 0; ; page++ {
		r := c.on(dir, func(b *nfs4client.Compound) {
			e := b.Op(nfsv4.OpReadDir)
			e.Uint64(cookie)
			e.Uint64(0)
			e.Uint32(0)
			e.Uint32(200)
			e.Uint32(0)
		})
		c.ok(r, nfsv4.OpReadDir)
		r.D.Uint64()
		n := 0
		for r.D.Bool() {
			cookie = r.D.Uint64()
			got = append(got, r.D.String(1024))
			r.D.Uint32()
			r.D.Opaque(0)
			n++
		}
		if r.D.Bool() {
			break
		}
		if n == 0 || page > 40 {
			t.Fatalf("page %d: %d names", page, n)
		}
		if page == 1 {
			// Removing what was listed moves nothing that was not.
			e.vol.Remove(ctx, "media/f01")
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("listed %q, want %q", got, want)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
