package nfs

import (
	"context"
	"encoding/binary"
	"errors"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
)

// NFSv4 read delegations (ADR-0043). A client opening a file only to read
// it is promised it will be told before the file changes, and meanwhile
// caches the file without asking again. Every change to the volumes,
// whichever protocol makes it, first has the delegations of the files it
// touches recalled (vfs.FS.Guard, Config.Guard) -- but the changing client's
// own, as it knows -- waiting at most recallTimeout, then revoking them; a
// file recalled is not delegated again for recallHoldoff. A file is keyed by
// its inode, whichever share's handle names it. Folders, snapshots and the
// pseudo-root are not delegated.

const (
	// recallTimeout is the longest a change waits for a delegation to
	// come back.
	recallTimeout = 5 * time.Second
	// recallHoldoff is how long a file recalled is not delegated again:
	// one changing often would otherwise make each change wait.
	recallHoldoff = time.Minute
)

var (
	_ nfsv4.Delegator   = (*fs4)(nil)
	_ nfsv4.ObjectKeyer = (*fs4)(nil)
)

// inodeKey is a live entry's object key: its inode.
func inodeKey(id int64) string {
	var b [9]byte
	b[0] = 'i'
	binary.BigEndian.PutUint64(b[1:], uint64(id))
	return string(b[:])
}

// ObjectKey implements nfsv4.ObjectKeyer: a live entry's inode, whichever
// share's handle names it; for anything else -- a snapshot's entry, a
// snapshots folder, the pseudo-root -- the handle, which no change guards.
func (f *fs4) ObjectKey(fh nfsv4.FileHandle) string {
	if hd, ok := decodeAnyHandle(fh); ok && !hd.folder && hd.snap == 0 {
		return inodeKey(hd.inode)
	}
	return "h" + string(fh)
}

// Delegate implements nfsv4.Delegator: a live file is delegated, when
// changes are guarded. The server asks only for opens to read, and grants
// only when no other client has the file open to write, it was not recalled
// lately, and the client has a backchannel to recall it by.
func (f *fs4) Delegate(r *nfsv4.Request, fh nfsv4.FileHandle, attrs *nfsv4.Attrs) nfsv4.Delegation {
	if !f.delegate || attrs.Type != nfsv4.TypeReg {
		return nfsv4.Delegation{}
	}
	hd, ok := decodeAnyHandle(fh)
	if !ok || hd.folder || hd.snap != 0 {
		return nfsv4.Delegation{}
	}
	return nfsv4.Delegation{Grant: true}
}

// clientKey is the context key of the NFSv4 client a change is made for.
type clientKey struct{}

// withClient4 is ctx for changes made for r's client: they do not recall
// its own delegations.
func withClient4(ctx context.Context, r *nfsv4.Request) context.Context {
	if r.Client == nil {
		return ctx
	}
	return context.WithValue(ctx, clientKey{}, r.Client.ID)
}

// guard recalls the delegations of the files ids -- every file, for nil --
// before a change, but those of the NFSv4 client making it (vfs.GuardFunc).
func (s *Server) guard(ctx context.Context, ids []int64) (func(), error) {
	if done, ok := s.v4.QuietChange(); ok {
		return done, nil
	}
	except, _ := ctx.Value(clientKey{}).(uint64)
	var release func()
	var err error
	if ids == nil {
		release, err = s.v4.RecallAll(ctx, except)
	} else {
		keys := make([]string, len(ids))
		for i, id := range ids {
			keys[i] = inodeKey(id)
		}
		release, err = s.v4.RecallKeys(ctx, except, keys...)
	}
	if errors.Is(err, nfsv4.ErrServerClosed) {
		// Stopping: no client is promised anything any more.
		return func() {}, nil
	}
	return release, err
}
