package nfs

import (
	"bytes"
	"testing"
	"time"

	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

const (
	procAccess = 4
	stJukebox  = 10008
)

// lookupStatus sends a LOOKUP of name in the folder dir.
func lookupStatus(t *testing.T, tgt *nfsc.Target, dir []byte, name string) uint32 {
	t.Helper()
	st, _ := call(t, tgt, &struct {
		rpc.Header
		Dir  []byte
		Name string
	}{header(procLookup), dir, name})
	return st
}

// accessStatus sends an ACCESS asking to read and look up.
func accessStatus(t *testing.T, tgt *nfsc.Target, fh []byte) uint32 {
	t.Helper()
	st, _ := call(t, tgt, &struct {
		rpc.Header
		FH   []byte
		Mask uint32
	}{header(procAccess), fh, 0x1 | 0x2})
	return st
}

// TestLockedVolume: while a private volume is locked its share refuses NFS
// clients; a share whose clients wait tells them to try again later
// instead, NFS3ERR_JUKEBOX and NFS4ERR_DELAY, and once the volume is open
// they go on with the same handles (ADR-0045, ADR-0046).
func TestLockedVolume(t *testing.T) {
	f, store := vfstest.New(t)
	key, _ := keys.NewLocal("", bytes.Repeat([]byte{7}, 32))
	if _, err := f.CreatePrivateVolume(ctx, "p", "standard", 0, key); err != nil {
		t.Fatal(err)
	}
	vol, err := f.Volume(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	vol.MkdirAll(ctx, "media", 0o755)
	vol.WriteFile(ctx, "media/a.txt", []byte("hello"), 0o644)
	e := &env{t: t, fs: f, store: store, vol: vol, hosts: &hosts{}, obs: &adaptertest.Recorder{}, idle: time.Minute}
	refused := e.grant(true)
	waiting := refused
	waiting.Volume = vol.WaitWhileLocked()
	e.hosts.set(refused)
	e.start()

	tgt := e.target()
	root := lookup(t, tgt, "/")
	fh := lookup(t, tgt, "a.txt")
	c := e.v4client("one", 2)
	v4 := func() nfsv4.Status {
		r := c.compound(func(b *nfs4client.Compound) { at(b, "/media/a.txt"); b.Op(nfsv4.OpGetFH) })
		return c.status(r, nfsv4.OpPutRootFH, nfsv4.OpLookup, nfsv4.OpLookup, nfsv4.OpGetFH)
	}
	if st := v4(); st != nfsv4.OK {
		t.Fatalf("open, NFSv4: %v", st)
	}

	if err := f.LockVolume(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if st, _ := getattr(t, tgt, root); st != stAcces {
		t.Fatalf("locked: GETATTR %d", st)
	}
	if st := lookupStatus(t, tgt, root, "a.txt"); st != stAcces { // not NOENT, which clients remember
		t.Fatalf("locked: LOOKUP %d", st)
	}
	r := c.compound(func(b *nfs4client.Compound) { at(b, "/media") })
	if st := c.status(r, nfsv4.OpPutRootFH, nfsv4.OpLookup); st != nfsv4.ErrAccess {
		t.Fatalf("locked, NFSv4: %v", st)
	}

	e.hosts.set(waiting)
	if st, _ := getattr(t, tgt, root); st != stJukebox {
		t.Fatalf("locked, waiting: GETATTR %d", st)
	}
	if st, _ := write(t, tgt, fh, 0, []byte("HELLO"), 2); st != stJukebox {
		t.Fatalf("locked, waiting: WRITE %d", st)
	}
	if st := lookupStatus(t, tgt, root, "a.txt"); st != stJukebox {
		t.Fatalf("locked, waiting: LOOKUP %d", st)
	}
	if st := accessStatus(t, tgt, fh); st != stJukebox { // not ACCESS granting nothing
		t.Fatalf("locked, waiting: ACCESS %d", st)
	}
	r = c.compound(func(b *nfs4client.Compound) { at(b, "/media") })
	if st := c.status(r, nfsv4.OpPutRootFH, nfsv4.OpLookup); st != nfsv4.ErrDelay {
		t.Fatalf("locked, waiting, NFSv4: %v", st)
	}

	if err := f.OpenVolume(ctx, "p", key); err != nil {
		t.Fatal(err)
	}
	if st, a := getattr(t, tgt, root); st != stOK || !a.IsDir() {
		t.Fatalf("open again: GETATTR %d", st)
	}
	if st, _ := write(t, tgt, fh, 0, []byte("HELLO"), 2); st != stOK {
		t.Fatalf("open again: WRITE %d", st)
	}
	if st := lookupStatus(t, tgt, root, "a.txt"); st != stOK {
		t.Fatalf("open again: LOOKUP %d", st)
	}
	if st := lookupStatus(t, tgt, root, "nosuch"); st != 2 { // NOENT
		t.Fatalf("open again: LOOKUP of nothing %d", st)
	}
	if st := accessStatus(t, tgt, fh); st != stOK {
		t.Fatalf("open again: ACCESS %d", st)
	}
	if st := v4(); st != nfsv4.OK {
		t.Fatalf("open again, NFSv4: %v", st)
	}
	if b, _ := vol.ReadFile(ctx, "media/a.txt"); string(b) != "HELLO" {
		t.Fatalf("a.txt = %q", b)
	}
}
