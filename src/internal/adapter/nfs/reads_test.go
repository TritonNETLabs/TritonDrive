package nfs

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/willscott/go-nfs-client/nfs/rpc"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Finding entries for NFS (ADR-0039): a request finds a handle's path once,
// reads entries by id, and names by their folder's id, so what a request
// reads of the store does not grow with how deep the entry is.

// procLookup is NFSv3's LOOKUP.
const procLookup = 3

// readCounter counts the store's reads that find entries: by id, by name
// in a folder, and up from an entry to the volume's root.
type readCounter struct {
	meta.Store
	byID, byName, up atomic.Int64
}

func (s *readCounter) Get(ctx context.Context, id int64) (meta.Inode, error) {
	s.byID.Add(1)
	return s.Store.Get(ctx, id)
}

func (s *readCounter) Lookup(ctx context.Context, parent int64, name string) (meta.Inode, error) {
	s.byName.Add(1)
	return s.Store.Lookup(ctx, parent, name)
}

func (s *readCounter) NamesUp(ctx context.Context, id int64) (int64, [][]meta.Name, error) {
	s.up.Add(1)
	return s.Store.NamesUp(ctx, id)
}

// wrap is a vfs.Options change that puts the counter in front of the store.
func (s *readCounter) wrap(o *vfs.Options) {
	o.WrapMeta = func(m meta.Store) meta.Store {
		s.Store = m
		return s
	}
}

// reads is how many reads of each kind there were since the last call.
type reads struct{ up, byID, byName int64 }

func (s *readCounter) since() reads {
	return reads{s.up.Swap(0), s.byID.Swap(0), s.byName.Swap(0)}
}

// readsTree makes a file at two depths, returning their folders.
func readsTree(t *testing.T, e *env) []string {
	t.Helper()
	dirs := []string{"media/one", "media/a/b/c/d/e/six"}
	for _, d := range dirs {
		if err := e.vol.MkdirAll(ctx, d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := e.vol.WriteFile(ctx, d+"/f.txt", []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dirs
}

// linuxAttrs encodes the GETATTR bitmap Linux's client sends after a
// LOOKUP, or to check a file again.
func linuxAttrs(e enc) {
	m := nfsv4.MakeAttrMask(nfsv4.AttrType, nfsv4.AttrChange, nfsv4.AttrSize, nfsv4.AttrFSID, nfsv4.AttrFileID,
		nfsv4.AttrMode, nfsv4.AttrNumLinks, nfsv4.AttrOwner, nfsv4.AttrOwnerGroup, nfsv4.AttrRawDev,
		nfsv4.AttrSpaceUsed, nfsv4.AttrTimeAccess, nfsv4.AttrTimeMetadata, nfsv4.AttrTimeModify, nfsv4.AttrMountedOnFileID)
	var w [3]uint32
	for _, a := range m.All() {
		w[a/32] |= 1 << (a % 32)
	}
	e.Uint32(3)
	for _, x := range w {
		e.Uint32(x)
	}
}

// skipAttrs reads a GETATTR's result.
func skipAttrs(d dec) {
	for n := d.Uint32(); n > 0; n-- {
		d.Uint32()
	}
	d.Opaque(1 << 16)
}

// TestNFSv4ReadsByID: over NFSv4, LOOKUP with Linux's GETATTR, checking a
// file again, and reading an open file each find their handle once in a
// COMPOUND, and read the same of the store for a file six folders down as
// for one at the top. GETATTR uses PUTFH's or LOOKUP's attributes.
func TestNFSv4ReadsByID(t *testing.T) {
	var count readCounter
	e := newEnvOn(t, time.Minute, count.wrap)
	c := e.v4client("reads", 2)
	var got [][3]reads
	for _, dir := range readsTree(t, e) {
		p := "/" + dir
		dfh, ffh := c.fh(p), c.fh(p+"/f.txt")
		var each [3]reads

		count.since()
		r := c.on(dfh, func(b *nfs4client.Compound) {
			b.Op(nfsv4.OpLookup).String("f.txt")
			b.Op(nfsv4.OpGetFH)
			linuxAttrs(b.Op(nfsv4.OpGetAttr))
		})
		c.ok(r, nfsv4.OpLookup, nfsv4.OpGetFH)
		if fh := r.D.Opaque(128); !bytes.Equal(fh, ffh) {
			t.Fatalf("%s: LOOKUP found %x, want %x", p, fh, ffh)
		}
		c.ok(r, nfsv4.OpGetAttr)
		each[0] = count.since()

		r = c.on(ffh, func(b *nfs4client.Compound) { linuxAttrs(b.Op(nfsv4.OpGetAttr)) })
		c.ok(r, nfsv4.OpGetAttr)
		each[1] = count.since()

		read := func() {
			r := c.on(ffh, func(b *nfs4client.Compound) {
				b.Op(nfsv4.OpAccess).Uint32(nfsv4.AccessRead)
				e := b.Op(nfsv4.OpRead)
				e.FixedOpaque(make([]byte, 16)) // the anonymous stateid
				e.Uint64(0)
				e.Uint32(100)
			})
			c.ok(r, nfsv4.OpAccess)
			r.D.Uint32()
			r.D.Uint32()
			c.ok(r, nfsv4.OpRead)
			r.D.Bool()
			if data := r.D.Opaque(100); string(data) != "hello" {
				t.Fatalf("%s: read %q", p, data)
			}
		}
		read() // opens the file, by its path
		count.since()
		read()
		each[2] = count.since()
		got = append(got, each)
	}
	for i, what := range []string{"LOOKUP and GETATTR", "PUTFH and GETATTR", "PUTFH, ACCESS and READ"} {
		top, deep := got[0][i], got[1][i]
		if top != deep {
			t.Errorf("%s: %+v at the top, %+v six folders down; want the same", what, top, deep)
		}
		if deep.up != 1 {
			t.Errorf("%s found the handle's path %d times; want once a COMPOUND", what, deep.up)
		}
	}
	if l := got[1][0]; l.byID+l.byName > 2 {
		t.Errorf("LOOKUP and GETATTR read %+v; want the folder by id and the name in it", l)
	}
	if g := got[1][1]; g.byID != 1 || g.byName != 0 {
		t.Errorf("PUTFH and GETATTR read %+v; want the file by id, once", g)
	}
}

// TestNFSv3ReadsByID: over NFSv3, GETATTR and LOOKUP read the same of the
// store for a file six folders down as for one at the top, finding the
// handle's path once.
func TestNFSv3ReadsByID(t *testing.T) {
	var count readCounter
	e := newEnvOn(t, time.Minute, count.wrap)
	dirs := readsTree(t, e)
	tgt := e.target()
	var got [][2]reads
	for _, dir := range dirs {
		rel := dir[len("media/"):]
		dfh, ffh := lookup(t, tgt, rel), lookup(t, tgt, rel+"/f.txt")
		var each [2]reads
		count.since()
		if st, _ := getattr(t, tgt, ffh); st != stOK {
			t.Fatalf("GETATTR of %s: %d", rel, st)
		}
		each[0] = count.since()
		st, _ := call(t, tgt, &struct {
			rpc.Header
			FH   []byte
			Name string
		}{header(procLookup), dfh, "f.txt"})
		if st != stOK {
			t.Fatalf("LOOKUP in %s: %d", rel, st)
		}
		each[1] = count.since()
		got = append(got, each)
	}
	for i, what := range []string{"GETATTR", "LOOKUP"} {
		top, deep := got[0][i], got[1][i]
		if top != deep {
			t.Errorf("%s: %+v at the top, %+v six folders down; want the same", what, top, deep)
		}
		if deep.up != 1 {
			t.Errorf("%s found the handle's path %d times; want once", what, deep.up)
		}
	}
	if l := got[1][1]; l.byName != 1 {
		t.Errorf("LOOKUP read %+v; want one name in its folder", l)
	}
}

// TestNFSv4NamesChangedInACompound: a COMPOUND that renames onto a name it
// looked up earlier finds the renamed file there afterwards, not the one
// the rename replaced.
func TestNFSv4NamesChangedInACompound(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.vol.MkdirAll(ctx, "media/d1", 0o755)
	e.vol.MkdirAll(ctx, "media/d2", 0o755)
	e.vol.WriteFile(ctx, "media/d1/x.txt", []byte("new"), 0o644)
	e.vol.WriteFile(ctx, "media/d2/y.txt", []byte("old"), 0o644)
	c := e.v4client("names", 2)
	d1, d2, x := c.fh("/media/d1"), c.fh("/media/d2"), c.fh("/media/d1/x.txt")
	r := c.compound(func(b *nfs4client.Compound) {
		b.Op(nfsv4.OpPutFH).Opaque(d2)
		b.Op(nfsv4.OpLookup).String("y.txt")
		b.Op(nfsv4.OpPutFH).Opaque(d1)
		b.Op(nfsv4.OpSaveFH)
		b.Op(nfsv4.OpPutFH).Opaque(d2)
		e := b.Op(nfsv4.OpRename)
		e.String("x.txt")
		e.String("y.txt")
		b.Op(nfsv4.OpPutFH).Opaque(d2)
		b.Op(nfsv4.OpLookup).String("y.txt")
		b.Op(nfsv4.OpGetFH)
	})
	c.ok(r, nfsv4.OpPutFH, nfsv4.OpLookup, nfsv4.OpPutFH, nfsv4.OpSaveFH, nfsv4.OpPutFH, nfsv4.OpRename)
	for range 2 { // source and target change_info4
		r.D.Bool()
		r.D.Uint64()
		r.D.Uint64()
	}
	if st := c.status(r, nfsv4.OpPutFH, nfsv4.OpLookup); st != nfsv4.OK {
		t.Fatalf("looking the name up again after the rename: %v; want the renamed file", st)
	}
	c.ok(r, nfsv4.OpGetFH)
	if fh := r.D.Opaque(128); !bytes.Equal(fh, x) {
		t.Fatalf("after the rename, y.txt is %x; want the renamed file %x", fh, x)
	}
}

// TestShareFSForgetsNames: what a request found by path is dropped when it
// removes or renames, so a name made again is found anew.
func TestShareFSForgetsNames(t *testing.T) {
	e := newEnv(t, time.Minute)
	for _, change := range []struct {
		what string
		do   func(sf *shareFS) error
	}{
		{"remove", func(sf *shareFS) error { return sf.Remove("a.txt") }},
		{"rename onto", func(sf *shareFS) error {
			if err := e.vol.WriteFile(ctx, "media/b.txt", []byte("b"), 0o644); err != nil {
				return err
			}
			return sf.Rename("b.txt", "a.txt")
		}},
	} {
		sf := e.srv.h.fs(ctx, e.grant(true)) // a request's
		if err := e.vol.WriteFile(ctx, "media/a.txt", []byte("first"), 0o644); err != nil {
			t.Fatal(err)
		}
		first, err := sf.stat("a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if err := change.do(sf); err != nil {
			t.Fatalf("%s: %v", change.what, err)
		}
		if _, err := e.vol.Stat(ctx, "media/a.txt"); errors.Is(err, fs.ErrNotExist) {
			if err := e.vol.WriteFile(ctx, "media/a.txt", []byte("again"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		now, err := e.vol.Stat(ctx, "media/a.txt")
		if err != nil {
			t.Fatal(err)
		}
		got, err := sf.stat("a.txt")
		if err != nil || got.ID != now.ID || got.ID == first.ID {
			t.Errorf("after %s, a.txt is #%d, %v; want #%d, not #%d", change.what, got.ID, err, now.ID, first.ID)
		}
		e.vol.Remove(ctx, "media/a.txt")
	}
}

// TestEntryFromBeforeAWriteKeepsTheFileOpen: NFSv4 serves a client's
// requests at once, and each reads the file's entry before it takes the
// open file. So one may carry the size and time from before a write
// another request made through the file. That is no change made
// elsewhere: the open file stays, with what it holds, rather than be
// closed -- merging and committing -- and opened again (ADR-0054). A
// change made elsewhere still opens it again.
func TestEntryFromBeforeAWriteKeepsTheFileOpen(t *testing.T) {
	for _, logged := range []bool{false, true} {
		name := "commits"
		if logged {
			name = "write log"
		}
		t.Run(name, func(t *testing.T) {
			var opts func(*vfs.Options)
			if logged {
				dir := t.TempDir()
				opts = func(o *vfs.Options) { o.WriteLog = &vfs.LogOptions{Dir: dir, Tick: time.Hour} }
			}
			e := newEnvOn(t, time.Hour, opts)
			if err := e.vol.WriteFile(ctx, "media/f", bytes.Repeat([]byte("a"), 3000), 0o644); err != nil {
				t.Fatal(err)
			}
			h := e.srv.h
			sf := h.fs(ctx, e.grant(true))
			stale, err := sf.stat("f")
			if err != nil {
				t.Fatal(err)
			}
			// A stable write through the open file, inside it: logged with
			// the write log.
			if _, _, err := h.writeAt(ctx, sf, "f", []byte("bb"), 10, true); err != nil {
				t.Fatal(err)
			}
			if now, _ := sf.stat("f"); now.ModTime.Equal(stale.ModTime) {
				t.Fatal("the write left the file's time as it was: nothing to tell apart")
			}
			opened := func(e vfs.Entry) *vfs.File {
				t.Helper()
				of, err := h.open(sf, "f", e, false)
				if err != nil {
					t.Fatal(err)
				}
				defer of.mu.Unlock()
				return of.f
			}
			before := opened(stale)
			if got := opened(stale); got != before {
				t.Fatal("the entry from before the write opened the file again")
			}
			buf := make([]byte, 4)
			if _, err := h.ReadAt(ctx, sf, []string{"f"}, buf, 9); err != nil || string(buf) != "abba" {
				t.Fatalf("read back %q, %v", buf, err)
			}
			if st, ok := e.fs.LogStats(); logged && (!ok || st.Merges != 0) {
				t.Fatalf("write log: %+v, %v; want the write still logged", st, ok)
			}

			// Another handle changes the file: that opens it again.
			w, err := e.vol.OpenFile(ctx, "media/f", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.WriteAt(bytes.Repeat([]byte("c"), 4000), 0); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			now, err := sf.stat("f")
			if err != nil {
				t.Fatal(err)
			}
			if opened(now) == before {
				t.Fatal("a change made elsewhere left the old open file")
			}
		})
	}
}
