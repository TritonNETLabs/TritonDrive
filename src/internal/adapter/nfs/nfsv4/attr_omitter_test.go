package nfsv4_test

import (
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
)

// wantsFS records what GetAttr is asked for, and fills in an ACL when the
// ACL is asked for.
type wantsFS struct {
	nfsv4.FS
	mu    sync.Mutex
	wants []nfsv4.AttrMask
}

func (fs *wantsFS) GetAttr(r *nfsv4.Request, fh nfsv4.FileHandle, want nfsv4.AttrMask) (*nfsv4.Attrs, error) {
	fs.mu.Lock()
	fs.wants = append(fs.wants, want)
	fs.mu.Unlock()
	a, err := fs.FS.GetAttr(r, fh, want)
	if err == nil && want.Has(nfsv4.AttrACL) {
		with := *a
		with.ACL = []nfsv4.ACE{{AccessMask: 1, Who: "EVERYONE@"}}
		a = &with
	}
	return a, err
}

// asked returns what GetAttr was asked for since the last call.
func (fs *wantsFS) asked() []nfsv4.AttrMask {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	w := fs.wants
	fs.wants = nil
	return w
}

// omittingFS is a wantsFS whose GetAttr and Lookup leave out only ACLs.
type omittingFS struct{ *wantsFS }

func (omittingFS) OmittedAttrs() nfsv4.AttrMask {
	return nfsv4.MakeAttrMask(nfsv4.AttrACL, nfsv4.AttrDACL)
}

// linuxGetAttr are the attributes Linux's client asks for when it checks a
// file again.
var linuxGetAttr = []nfsv4.Attr{
	nfsv4.AttrType, nfsv4.AttrChange, nfsv4.AttrSize, nfsv4.AttrFSID, nfsv4.AttrFileID, nfsv4.AttrMode,
	nfsv4.AttrNumLinks, nfsv4.AttrOwner, nfsv4.AttrOwnerGroup, nfsv4.AttrRawDev, nfsv4.AttrSpaceUsed,
	nfsv4.AttrTimeAccess, nfsv4.AttrTimeMetadata, nfsv4.AttrTimeModify, nfsv4.AttrMountedOnFileID,
}

// TestAttrOmitter (TritonDrive): with an FS that returns every attribute but
// ACLs whatever it is asked, a GETATTR after PUTFH or LOOKUP reuses what
// they fetched; one asking for the ACL fetches it. Without, GETATTR after
// PUTFH asks the FS again, as before.
func TestAttrOmitter(t *testing.T) {
	tree := newTestTree()
	file := tree.Handle("/hello.txt")
	getattr := func(c *nfs4client.Client, lookup bool, attrs ...nfsv4.Attr) {
		t.Helper()
		b, slot := c.Seq()
		if lookup {
			lookupPath(b, "hello.txt")
		} else {
			b.Op(nfsv4.OpPutFH).Opaque(file)
		}
		encodeBitmap(b.Op(nfsv4.OpGetAttr), attrs...)
		r, err := c.DoSeq(b, slot)
		if err != nil {
			t.Fatal(err)
		}
		if lookup {
			skipLookups(t, r, 1)
		} else {
			must(t, r, nfsv4.OpPutFH)
		}
		must(t, r, nfsv4.OpGetAttr)
		skipBitmap(r.D)
		r.D.Opaque(1 << 16)
		if err := r.D.Err(); err != nil {
			t.Fatal(err)
		}
	}

	plain := &wantsFS{FS: tree}
	c := newSessionClient(t, &nfsv4.Server{FS: plain, ACLs: true}, false)
	plain.asked()
	getattr(c, false, linuxGetAttr...)
	if w := plain.asked(); len(w) != 2 {
		t.Errorf("without AttrOmitter, PUTFH and GETATTR asked GetAttr %d times; want 2", len(w))
	}

	omits := omittingFS{&wantsFS{FS: tree}}
	c = newSessionClient(t, &nfsv4.Server{FS: omits, ACLs: true}, false)
	omits.asked()
	getattr(c, false, linuxGetAttr...)
	if w := omits.asked(); len(w) != 1 {
		t.Errorf("PUTFH and a GETATTR without the ACL asked GetAttr %d times; want 1, PUTFH's", len(w))
	}
	getattr(c, false, nfsv4.AttrType, nfsv4.AttrACL)
	if w := omits.asked(); len(w) != 2 || !w[1].Has(nfsv4.AttrACL) {
		t.Errorf("PUTFH and a GETATTR of the ACL asked GetAttr for %v; want PUTFH's, then the ACL", w)
	}
	getattr(c, true, linuxGetAttr...)
	if w := omits.asked(); len(w) != 0 {
		t.Errorf("a GETATTR after LOOKUP asked GetAttr for %v; want nothing: LOOKUP's will do", w)
	}
	getattr(c, true, nfsv4.AttrType, nfsv4.AttrACL)
	if w := omits.asked(); len(w) != 1 || !w[0].Has(nfsv4.AttrACL) {
		t.Errorf("a GETATTR of the ACL after LOOKUP asked GetAttr for %v; want the ACL, which LOOKUP's lack", w)
	}
}
