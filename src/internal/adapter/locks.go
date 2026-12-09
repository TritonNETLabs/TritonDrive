package adapter

import (
	"context"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// LockKeeper keeps protocols' locks across restarts and lets administrators
// release them (ADR-0030). WebDAV and NFS clients expect their locks to
// last: a WebDAV client holds a token for the lock's timeout, and an NFS
// client holds its locks until it unlocks or reboots. Each protocol saves
// records of its own, under keys of its own, and takes its locks again
// from them when it starts. A record that is a JSON object names its
// volume in a "volume" member: renaming the volume rewrites it (ADR-0052).
// What a protocol keeps of a volume in memory goes by vfs.Volume.ID.
type LockKeeper interface {
	// SaveLock records one of a protocol's locks; nil data forgets it.
	// Records are written soon after, not at once, and before the server
	// closes.
	SaveLock(protocol, key string, data []byte)
	// SavedLocks returns a protocol's records, by key.
	SavedLocks(ctx context.Context, protocol string) (map[string][]byte, error)
	// HandleRelease registers how administrators release one of the
	// protocol's locks: the file's and the owner's, as vfs.FS.Locks shows
	// them.
	HandleRelease(protocol string, release func(ctx context.Context, file int64, owner vfs.LockOwner) error)
}
