package vfs

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// ---- Private volumes (ADR-0045) ----------------------------------------------------

// A private volume's files' keys are wrapped by the volume's own key, not
// the master key. The node does not keep that key: the server opens it
// with a member's password, a service token or a recovery key, and gives it
// to the filesystem (OpenVolume), which holds it in the key ring until the
// volume is locked (LockVolume) or the node stops. Until then every read
// and change of the volume's files fails with ErrVolumeLocked. What works
// on blocks and metadata alone goes on: repair, scrubs, uploads to the
// clouds, the snapshot schedule, quotas.

// ErrVolumeLocked means a private volume is not open: its key is not held,
// so its files can be neither read nor changed. It matches fs.ErrPermission,
// so every protocol refuses as it refuses access.
var ErrVolumeLocked = fmt.Errorf("volume is locked: %w", fs.ErrPermission)

// ErrVolumeLockedWait is ErrVolumeLocked through a handle from
// WaitWhileLocked: its clients wait for the volume to open, so NFS answers
// "try again later" (ADR-0046).
var ErrVolumeLockedWait = fmt.Errorf("%w; try again once it is open", ErrVolumeLocked)

// WaitWhileLocked returns the volume as clients that wait while it is
// locked see it: its reads and changes fail with ErrVolumeLockedWait
// rather than ErrVolumeLocked (ADR-0046). Files opened through it, and its
// snapshots' views, do the same.
func (v *Volume) WaitWhileLocked() *Volume {
	c := *v
	c.wait = true
	return &c
}

// Locked reports whether the volume is private and locked (ADR-0045).
func (v *Volume) Locked() bool { return v.fs.unlocked(v.rec.ID) != nil }

// unlocked fails if the volume is private and locked: with
// ErrVolumeLockedWait through a waiting handle.
func (v *Volume) unlocked() error {
	err := v.fs.unlocked(v.rec.ID)
	if err != nil && v.wait {
		return ErrVolumeLockedWait
	}
	return err
}

// privateKeys is what the filesystem knows of private volumes' keys.
type privateKeys struct {
	mu sync.RWMutex
	// key is a private volume's current key, by volume id.
	key map[int64]string
	// held lists the keys OpenVolume, CreatePrivateVolume and
	// SwitchVolumeKey put in the ring, by volume id: LockVolume takes them
	// out.
	held map[int64][]string
}

// loadPrivate learns which volumes are private, when the filesystem opens:
// all are locked.
func (f *FS) loadPrivate(ctx context.Context) error {
	vs, err := f.meta.Volumes(ctx)
	if err != nil {
		return err
	}
	f.private.key, f.private.held = map[int64]string{}, map[int64][]string{}
	for _, v := range vs {
		if v.Key != "" {
			f.private.key[v.ID] = v.Key
		}
	}
	return nil
}

// keyOf names the key a volume's file keys are wrapped by: its own for a
// private volume, "" for the master key.
func (f *FS) keyOf(volume int64) string {
	f.private.mu.RLock()
	defer f.private.mu.RUnlock()
	return f.private.key[volume]
}

// isVolumeKey says whether id is a private volume's key, current or held.
func (f *FS) isVolumeKey(id string) bool {
	f.private.mu.RLock()
	defer f.private.mu.RUnlock()
	for _, k := range f.private.key {
		if k == id {
			return true
		}
	}
	for _, ks := range f.private.held {
		if slices.Contains(ks, id) {
			return true
		}
	}
	return false
}

// unlocked fails with ErrVolumeLocked if volume is private and its key is
// not held.
func (f *FS) unlocked(volume int64) error {
	if k := f.keyOf(volume); k != "" && !f.opts.Keys.Has(k) {
		return ErrVolumeLocked
	}
	return nil
}

// keyCtx returns ctx naming the volume's key, for file keys made or
// re-wrapped for it.
func (f *FS) keyCtx(ctx context.Context, volume int64) context.Context {
	if k := f.keyOf(volume); k != "" {
		return crypto.WithKEK(ctx, k)
	}
	return ctx
}

// hold puts ks in the ring for volume.
func (f *FS) hold(volume int64, ks ...keys.Wrapper) {
	for _, k := range ks {
		f.opts.Keys.Add(k)
		if !slices.Contains(f.private.held[volume], k.ID()) {
			f.private.held[volume] = append(f.private.held[volume], k.ID())
		}
	}
}

// CreatePrivateVolume creates a private volume whose files' keys key
// wraps. It is open.
func (f *FS) CreatePrivateVolume(ctx context.Context, name, profile string, quota int64, key keys.Wrapper) (VolumeInfo, error) {
	if key == nil {
		return VolumeInfo{}, fmt.Errorf("vfs: a private volume needs a key: %w", fs.ErrInvalid)
	}
	if err := f.checkNewVolume(name, profile, quota); err != nil {
		return VolumeInfo{}, err
	}
	f.private.mu.Lock()
	v, err := f.meta.CreateVolume(ctx, name, profile, quota, key.ID())
	if err == nil {
		f.private.key[v.ID] = key.ID()
		f.hold(v.ID, key)
	}
	f.private.mu.Unlock()
	if err != nil {
		return VolumeInfo{}, fmt.Errorf("vfs: create volume %s: %w", name, mapErr(err))
	}
	return f.info(ctx, v), nil
}

// OpenVolume opens a private volume with its keys: its current one, and
// any others its files' keys are still wrapped by, a change of key not yet
// done. They stay in the ring until LockVolume or the node stops.
func (f *FS) OpenVolume(ctx context.Context, name string, ks ...keys.Wrapper) error {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	f.private.mu.Lock()
	defer f.private.mu.Unlock()
	cur := f.private.key[v.ID]
	if cur == "" {
		return fmt.Errorf("vfs: volume %s is not private: %w", name, fs.ErrInvalid)
	}
	if !slices.ContainsFunc(ks, func(k keys.Wrapper) bool { return k.ID() == cur }) {
		return fmt.Errorf("vfs: volume %s: its key %s was not given: %w", name, cur, fs.ErrInvalid)
	}
	f.hold(v.ID, ks...)
	return nil
}

// LockVolume locks a private volume: once no commit is between wrapping a
// file key and publishing it, the volume's keys leave the ring and cached
// data keys are forgotten. Writes buffered in open handles and not yet
// committed fail from then on, as every read does.
func (f *FS) LockVolume(ctx context.Context, name string) error {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	if err := f.settle(ctx, v.ID); err != nil {
		return fmt.Errorf("vfs: lock volume %s: %w", name, err)
	}
	f.keyGate.Lock()
	defer f.keyGate.Unlock()
	f.private.mu.Lock()
	defer f.private.mu.Unlock()
	cur := f.private.key[v.ID]
	if cur == "" {
		return fmt.Errorf("vfs: volume %s is not private: %w", name, fs.ErrInvalid)
	}
	for _, id := range append(f.private.held[v.ID], cur) {
		if err := f.opts.Keys.Remove(id); err != nil {
			return fmt.Errorf("vfs: lock volume %s: %w", name, err)
		}
	}
	delete(f.private.held, v.ID)
	f.engine.ForgetKeys()
	return nil
}

// VolumeKey names the key a volume's file keys are wrapped by -- its own,
// or "" for the master key -- and whether the volume is open: a volume
// that is not private always is.
func (f *FS) VolumeKey(ctx context.Context, name string) (key string, open bool, err error) {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return "", false, fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	key = f.keyOf(v.ID)
	return key, f.unlocked(v.ID) == nil, nil
}

// SwitchVolumeKey makes key the one a volume's new file keys are wrapped
// by, while no commit is between wrapping a file key and publishing it: a
// private volume's new key, or the first of a volume made private. The
// volume must be open. Keys it used before stay held, to read what
// RewrapVolumeKeys has not re-wrapped yet, until RetireVolumeKey. A volume
// stays private: what is sealed for its people is not taken back.
func (f *FS) SwitchVolumeKey(ctx context.Context, name string, key keys.Wrapper) error {
	if key == nil {
		return fmt.Errorf("vfs: volume %s: no key: %w", name, fs.ErrInvalid)
	}
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	if err := f.unlocked(v.ID); err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, err)
	}
	// A private volume's files' writes are not logged: those logged before
	// are merged, before and after the switch (ADR-0054).
	if err := f.settle(ctx, v.ID); err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, err)
	}
	defer f.settle(ctx, v.ID)
	f.keyGate.Lock()
	defer f.keyGate.Unlock()
	f.private.mu.Lock()
	defer f.private.mu.Unlock()
	f.hold(v.ID, key)
	if err := f.meta.SetVolumeKey(ctx, v.ID, key.ID()); err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	if old := f.private.key[v.ID]; old != "" && !slices.Contains(f.private.held[v.ID], old) {
		f.private.held[v.ID] = append(f.private.held[v.ID], old)
	}
	f.private.key[v.ID] = key.ID()
	return nil
}

// RewrapVolumeKeys re-wraps the data key of every file version of the
// volume -- live, and kept for snapshots -- not wrapped by the volume's
// key, its own or the master key, until none is. It returns how many it
// re-wrapped. Blocks are not touched. The volume must be open.
func (f *FS) RewrapVolumeKeys(ctx context.Context, name string, progress RewrapProgress) (int, error) {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	if err := f.unlocked(v.ID); err != nil {
		return 0, fmt.Errorf("vfs: volume %s: %w", name, err)
	}
	return f.rewrapKeys(ctx, v.ID, progress)
}

// StaleVolumeKeys counts the volume's file versions whose data keys are
// not wrapped by the volume's key.
func (f *FS) StaleVolumeKeys(ctx context.Context, name string) (int, error) {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	stale, err := f.staleKeys(ctx, v.ID)
	return len(stale), err
}

// RetireVolumeKey takes a key the volume no longer uses out of the ring,
// once RewrapVolumeKeys finds nothing wrapped by it.
func (f *FS) RetireVolumeKey(ctx context.Context, name, id string) error {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	f.private.mu.Lock()
	defer f.private.mu.Unlock()
	if id == f.private.key[v.ID] {
		return fmt.Errorf("vfs: volume %s still uses key %s: %w", name, id, fs.ErrInvalid)
	}
	if !slices.Contains(f.private.held[v.ID], id) {
		return nil
	}
	if err := f.opts.Keys.Remove(id); err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, err)
	}
	f.private.held[v.ID] = slices.DeleteFunc(f.private.held[v.ID], func(k string) bool { return k == id })
	f.engine.ForgetKeys()
	return nil
}

// forgetVolume drops what is known of a deleted volume's keys.
func (f *FS) forgetVolume(v meta.Volume) {
	f.private.mu.Lock()
	defer f.private.mu.Unlock()
	for _, id := range f.private.held[v.ID] {
		f.opts.Keys.Remove(id)
	}
	delete(f.private.held, v.ID)
	delete(f.private.key, v.ID)
}
