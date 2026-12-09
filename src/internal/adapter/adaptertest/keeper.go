package adaptertest

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Keeper is an adapter.LockKeeper in memory: what a protocol saves is there
// for a server started again with the same Keeper.
type Keeper struct {
	mu        sync.Mutex
	saved     map[string]map[string][]byte
	writes    map[string]int
	releasers map[string]func(ctx context.Context, file int64, owner vfs.LockOwner) error
}

// SaveLock implements adapter.LockKeeper.
func (k *Keeper) SaveLock(protocol, key string, data []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.writes == nil {
		k.writes = map[string]int{}
	}
	k.writes[protocol]++
	if k.saved == nil {
		k.saved = map[string]map[string][]byte{}
	}
	if k.saved[protocol] == nil {
		k.saved[protocol] = map[string][]byte{}
	}
	if data == nil {
		delete(k.saved[protocol], key)
		return
	}
	k.saved[protocol][key] = append([]byte(nil), data...)
}

// Writes is how many records a protocol saved or forgot.
func (k *Keeper) Writes(protocol string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.writes[protocol]
}

// SavedLocks implements adapter.LockKeeper.
func (k *Keeper) SavedLocks(ctx context.Context, protocol string) (map[string][]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return maps.Clone(k.saved[protocol]), nil
}

// HandleRelease implements adapter.LockKeeper.
func (k *Keeper) HandleRelease(protocol string, release func(ctx context.Context, file int64, owner vfs.LockOwner) error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.releasers == nil {
		k.releasers = map[string]func(context.Context, int64, vfs.LockOwner) error{}
	}
	k.releasers[protocol] = release
}

// Release releases a lock as an administrator would.
func (k *Keeper) Release(ctx context.Context, file int64, owner vfs.LockOwner) error {
	k.mu.Lock()
	release := k.releasers[owner.Protocol]
	k.mu.Unlock()
	if release == nil {
		return fmt.Errorf("no releaser for %s: %w", owner.Protocol, fs.ErrInvalid)
	}
	return release(ctx, file, owner)
}

// Count returns how many locks a protocol has saved.
func (k *Keeper) Count(protocol string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.saved[protocol])
}
