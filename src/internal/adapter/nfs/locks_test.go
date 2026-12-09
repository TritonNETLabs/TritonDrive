package nfs

import (
	"testing"
	"time"

	"github.com/willscott/go-nfs-client/nfs/rpc"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestOtherProtocolsLocks: another protocol's lock refuses NFS reads and
// writes over its range, and renaming or deleting its file, with
// NFS3ERR_ACCES (ADR-0028).
func TestOtherProtocolsLocks(t *testing.T) {
	e := newEnv(t, time.Minute)
	if err := e.vol.WriteFile(ctx, "media/a.txt", []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, _ := e.vol.Stat(ctx, "media/a.txt")
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 4}, false); err != nil {
		t.Fatal(err)
	}
	tgt := e.target()
	root, fh := lookup(t, tgt, "/"), lookup(t, tgt, "a.txt")
	read := func(off uint64, n uint32) uint32 {
		st, _ := call(t, tgt, &struct {
			rpc.Header
			FH     []byte
			Offset uint64
			Count  uint32
		}{header(procRead), fh, off, n})
		return st
	}
	if st := read(0, 5); st != stAcces {
		t.Fatalf("a read of the locked range: %d", st)
	}
	if st := read(6, 5); st != stOK {
		t.Fatalf("a read past the lock: %d", st)
	}
	if st, _ := write(t, tgt, fh, 3, []byte("x"), 2); st != stAcces {
		t.Fatalf("a write in the locked range: %d", st)
	}
	if st, _ := write(t, tgt, fh, 6, []byte("W"), 2); st != stOK {
		t.Fatalf("a write past the lock: %d", st)
	}
	remove := func() uint32 {
		st, _ := call(t, tgt, &struct {
			rpc.Header
			Dir  []byte
			Name string
		}{header(12), root, "a.txt"})
		return st
	}
	if st, _ := call(t, tgt, &struct {
		rpc.Header
		FromDir []byte
		From    string
		ToDir   []byte
		To      string
	}{header(14), root, "a.txt", root, "b.txt"}); st != stAcces {
		t.Fatalf("a rename: %d", st)
	}
	if st := remove(); st != stAcces {
		t.Fatalf("a delete: %d", st)
	}
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	if st := remove(); st != stOK {
		t.Fatalf("a delete once unlocked: %d", st)
	}
}
