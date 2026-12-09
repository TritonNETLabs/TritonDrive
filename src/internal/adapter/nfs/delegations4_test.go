package nfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// NFSv4 read delegations at the wire (ADR-0043).

// recalled is a delegation recalled and returned: its file, and the size
// its client saw just before returning it.
type recalled struct {
	fh   []byte
	size uint64
	err  error
}

// returning makes b return each delegation recalled as Linux's client
// does -- GETATTR, then DELEGRETURN, in one COMPOUND -- telling of each.
func (b *back4) returning() <-chan recalled {
	ch := make(chan recalled, 64)
	b.cb.OnRecall = func(c nfs4client.Callback) {
		size, err := b.returnDeleg(c.FH, c.StateID)
		ch <- recalled{c.FH, size, err}
	}
	return ch
}

// returnDeleg returns the delegation sid of fh, after asking its size; from
// any goroutine.
func (b *back4) returnDeleg(fh []byte, sid [16]byte) (uint64, error) {
	cb, slot := b.c.Seq()
	cb.Op(nfsv4.OpPutFH).Opaque(fh)
	e := cb.Op(nfsv4.OpGetAttr)
	e.Uint32(1)
	e.Uint32(1 << nfsv4.AttrSize)
	cb.Op(nfsv4.OpDelegReturn).FixedOpaque(sid[:])
	r, err := b.c.DoSeq(cb, slot)
	if err != nil {
		return 0, err
	}
	var size uint64
	for _, op := range []nfsv4.Op{nfsv4.OpPutFH, nfsv4.OpGetAttr, nfsv4.OpDelegReturn} {
		if st, err := r.Next(op); err != nil || st != nfsv4.OK {
			return 0, fmt.Errorf("%v: %v %v", op, st, err)
		}
		if op == nfsv4.OpGetAttr {
			for n := r.D.Uint32(); n > 0; n-- {
				r.D.Uint32()
			}
			size = binary.BigEndian.Uint64(r.D.Opaque(64))
		}
	}
	return size, nil
}

// wasRecalled waits for the delegation of fh to come back, the file size
// bytes long when it did.
func wasRecalled(t *testing.T, back <-chan recalled, what string, fh []byte, size uint64) {
	t.Helper()
	select {
	case r := <-back:
		if r.err != nil || !bytes.Equal(r.fh, fh) || r.size != size {
			t.Fatalf("%s: returned %+v; want the file's, %d bytes as it was", what, r, size)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: not recalled", what)
	}
}

// via is a context for changes made over protocol.
func via(protocol string) context.Context {
	return vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: protocol})
}

// TestNFSv4Delegations: a client opening a file only to read it, with a
// backchannel, gets a read delegation, kept by the file whichever share's
// handle names it -- not to write, not while another client writes it, not
// for a snapshot's file or a reclaim, and not again soon after a recall. A
// change over another protocol has it back first, the file as it was; one
// never returned is revoked after 5 s. The client's own change recalls
// nothing.
func TestNFSv4Delegations(t *testing.T) {
	e := newEnv(t, time.Minute)
	for _, f := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt"} {
		e.vol.WriteFile(ctx, "media/"+f, []byte("one"), 0o644)
	}
	one := e.v4back("one")
	back := one.returning()
	read := open4{access: 1, owner: "r"}

	op := one.openWith("/media", "a.txt", read)
	if op.st != nfsv4.OK || !op.delegated {
		t.Fatalf("opened to read: %v, delegated %v", op.st, op.delegated)
	}
	if n := e.srv.v4.Stats().Delegations; n != 1 {
		t.Fatalf("%d delegations", n)
	}
	// Through another share's handle: the file's, delegated already.
	e.hosts.set(e.grant(true), adapter.Grant{ID: 8, Share: "all", Volume: e.vol, Root: "/", Writable: true})
	if o := one.openWith("/all/media", "a.txt", read); o.st != nfsv4.OK || o.delegated || bytes.Equal(o.fh, op.fh) {
		t.Fatalf("through another share: %v, delegated %v, the same handle %v", o.st, o.delegated, bytes.Equal(o.fh, op.fh))
	}

	// Changed over SMB: back first, as it was.
	if err := e.vol.WriteFile(via("smb"), "media/a.txt", []byte("two, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	wasRecalled(t, back, "written over SMB", op.fh, 3)
	if o := one.openWith("/media", "a.txt", open4{access: 1, owner: "r2"}); o.st != nfsv4.OK || o.delegated {
		t.Fatalf("just recalled: %v, delegated %v", o.st, o.delegated)
	}

	// Not to write; not while another client writes.
	if o := one.openWith("/media", "b.txt", open4{access: 3, owner: "w"}); o.st != nfsv4.OK || o.delegated {
		t.Fatalf("opened to write: %v, delegated %v", o.st, o.delegated)
	}
	two := e.v4client("two", 2)
	if _, _, st := two.open("/media", "c.txt", open4{access: 2, owner: "w"}); st != nfsv4.OK {
		t.Fatal(st)
	}
	if o := one.openWith("/media", "c.txt", read); o.st != nfsv4.OK || o.delegated {
		t.Fatalf("written by another: %v, delegated %v", o.st, o.delegated)
	}
	// Not a snapshot's file; not a reclaim, whatever it asks.
	s, err := e.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	if o := one.openWith("/media/"+adapter.SnapshotDir+"/"+adapter.SnapshotName(s), "d.txt", read); o.st != nfsv4.OK || o.delegated {
		t.Fatalf("a snapshot's file: %v, delegated %v", o.st, o.delegated)
	}
	if o := one.openWith("/media/d.txt", "", open4{access: 1, owner: "p", previous: true, reclaimRead: true}); o.st != nfsv4.OK || o.delegated {
		t.Fatalf("a reclaim: %v, delegated %v", o.st, o.delegated)
	}

	// Its own write recalls nothing; another protocol's change does.
	own := one.openWith("/media", "e.txt", read)
	if !own.delegated {
		t.Fatal("e.txt not delegated")
	}
	wsid, efh, _ := one.open("/media", "e.txt", open4{access: 3, owner: "w2"})
	if st := one.write(efh, wsid, 0, "mine", 2); st != nfsv4.OK {
		t.Fatal(st)
	}
	select {
	case r := <-back:
		t.Fatalf("its own write recalled %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if err := e.vol.Chmod(via("smb"), "media/e.txt", 0o600); err != nil {
		t.Fatal(err)
	}
	wasRecalled(t, back, "its mode changed over SMB", own.fh, 4)

	// One never returned: revoked after 5 s, and the change made.
	three := e.v4back("three")
	if o := three.openWith("/media", "f.txt", read); !o.delegated {
		t.Fatal("f.txt not delegated")
	}
	start := time.Now()
	if err := e.vol.Chmod(via("smb"), "media/f.txt", 0o600); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 4500*time.Millisecond || d > 7*time.Second {
		t.Errorf("the change waited %v for a delegation never returned", d.Round(time.Millisecond))
	}
	if c, ok := three.cb.Next(time.Second); !ok || c.Op != nfsv4.CBOpRecall {
		t.Errorf("never recalled: %+v", c)
	}
	if st := e.srv.v4.Stats(); st.Revocations != 1 || st.Delegations != 0 {
		t.Errorf("revocations %d, delegations %d", st.Revocations, st.Delegations)
	}
}

// TestNFSv4DelegationsGuard: the server guards the volumes with one guard
// while it runs; a restart's server replaces it, and closing stops it.
func TestNFSv4DelegationsGuard(t *testing.T) {
	var mu sync.Mutex
	live := 0
	e := newEnv(t, time.Minute, func(c *Config) {
		guard := c.Guard
		c.Guard = func(fn vfs.GuardFunc) func() {
			stop := guard(fn)
			mu.Lock()
			live++
			mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					mu.Lock()
					live--
					mu.Unlock()
					stop()
				})
			}
		}
	})
	guards := func() int {
		mu.Lock()
		defer mu.Unlock()
		return live
	}
	if n := guards(); n != 1 {
		t.Fatalf("running: %d guards", n)
	}
	e.restart()
	if n := guards(); n != 1 {
		t.Errorf("restarted: %d guards", n)
	}
	e.srv.Close()
	if n := guards(); n != 0 {
		t.Errorf("closed: %d guards", n)
	}
}

// TestNFSv4DelegationsRecalled: whichever protocol changes a delegated file,
// and however, the delegation comes back first, at once: no change waits
// the 5 s a delegation not returned takes.
func TestNFSv4DelegationsRecalled(t *testing.T) {
	e := newEnv(t, time.Minute)
	one := e.v4back("one")
	back := one.returning()
	tgt := e.target()
	two := e.v4client("two", 2)
	cases := []struct {
		name, file string
		change     func(file string) error
	}{
		{"written over SMB", "smb.txt", func(f string) error {
			return e.vol.WriteFile(via("smb"), "media/"+f, []byte("changed"), 0o644)
		}},
		{"renamed over WebDAV", "dav.txt", func(f string) error {
			return e.vol.Rename(via("webdav"), "media/"+f, "media/moved.txt")
		}},
		{"replaced over SFTP", "sftp.txt", func(f string) error {
			e.vol.WriteFile(via("sftp"), "media/new.txt", []byte("new"), 0o644)
			return e.vol.Rename(via("sftp"), "media/new.txt", "media/"+f)
		}},
		{"written over NFSv3", "v3.txt", func(f string) error {
			w, err := tgt.OpenFile(f, 0o644)
			if err != nil {
				return err
			}
			if _, err := w.Write([]byte("changed")); err != nil {
				return err
			}
			return w.Close()
		}},
		{"removed over NFSv3", "gone.txt", func(f string) error { return tgt.Remove(f) }},
		{"written by another NFSv4 client", "v4.txt", func(f string) error {
			sid, fh, st := two.open("/media", f, open4{access: 2, owner: "w"})
			if st == nfsv4.OK {
				st = two.write(fh, sid, 0, "changed", 0)
			}
			if st != nfsv4.OK {
				return fmt.Errorf("NFSv4: %v", st)
			}
			return nil
		}},
		{"restored from a snapshot", "restored.txt", func(f string) error {
			s, err := e.fs.TakeSnapshot(ctx, "v", "")
			if err != nil {
				return err
			}
			_, err = e.vol.Restore(vfs.WithActor(ctx, vfs.System), s.ID, "media/"+f, true)
			return err
		}},
		{"its volume deleted", "last.txt", func(string) error { return e.fs.DeleteVolume(ctx, "v") }},
	}
	for _, c := range cases {
		e.vol.WriteFile(ctx, "media/"+c.file, []byte("one"), 0o644)
		o := one.openWith("/media", c.file, open4{access: 1, owner: "r"})
		if o.st != nfsv4.OK || !o.delegated {
			t.Fatalf("%s: OPEN %v, delegated %v", c.name, o.st, o.delegated)
		}
		start := time.Now()
		if err := c.change(c.file); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s took %v", c.name, d.Round(time.Millisecond))
		}
		wasRecalled(t, back, c.name, o.fh, 3)
	}
	if st := e.srv.v4.Stats(); st.Revocations != 0 || st.Recalls != uint64(len(cases)) {
		t.Errorf("recalls %d, revocations %d", st.Recalls, st.Revocations)
	}
}
