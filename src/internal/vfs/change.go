package vfs

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Changing a volume after it is made (ADR-0052): its durability profile and
// its name. Making it private is SwitchVolumeKey's (ADR-0045).

// volumeChanges are the names, profiles and faster saves volumes were
// given since the Volumes already handed out were looked up: those read
// them here, so they answer to a new name, store new blocks under a new
// profile, and save as they now should (ADR-0067), at once.
type volumeChanges struct {
	mu      sync.RWMutex
	name    map[int64]string
	profile map[int64]string
	fast    map[int64]bool
}

func (c *volumeChanges) setFast(id int64, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fast == nil {
		c.fast = map[int64]bool{}
	}
	c.fast[id] = on
}

func (c *volumeChanges) fastSaves(rec meta.Volume) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if on, ok := c.fast[rec.ID]; ok {
		return on
	}
	return rec.FastSaves
}

func (c *volumeChanges) set(id int64, name, profile string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if name != "" {
		if c.name == nil {
			c.name = map[int64]string{}
		}
		c.name[id] = name
	}
	if profile != "" {
		if c.profile == nil {
			c.profile = map[int64]string{}
		}
		c.profile[id] = profile
	}
}

func (c *volumeChanges) of(rec meta.Volume) (name, profile string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	name, profile = rec.Name, rec.Profile
	if n, ok := c.name[rec.ID]; ok {
		name = n
	}
	if p, ok := c.profile[rec.ID]; ok {
		profile = p
	}
	return name, profile
}

// SetProfile makes profile the one a volume's new blocks are stored under,
// at once, in Volumes already open too. The blocks it stored before keep
// their profile until something moves them: VolumeBlocks lists them, and
// Layer 1 moves them (ADR-0052).
func (f *FS) SetProfile(ctx context.Context, name, profile string) error {
	if profile == "" || (f.opts.Profiles != nil && !slices.Contains(f.opts.Profiles, profile)) {
		return fmt.Errorf("vfs: unknown durability profile %q: %w", profile, fs.ErrInvalid)
	}
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	if err := f.meta.SetProfile(ctx, v.ID, profile); err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	f.changes.set(v.ID, "", profile)
	return nil
}

// RenameVolume gives a volume another name; fs.ErrExist if it is taken.
// Volumes already open answer to the new name at once. Nothing inside the
// volume changes: its snapshots and private keys go by its id.
func (f *FS) RenameVolume(ctx context.Context, name, to string) error {
	if !ValidVolumeName(to) {
		return fmt.Errorf("vfs: invalid volume name %q: %w", to, fs.ErrInvalid)
	}
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	if to == v.Name {
		return nil
	}
	if err := f.meta.RenameVolume(ctx, v.ID, to); err != nil {
		return fmt.Errorf("vfs: rename volume %s to %s: %w", name, to, mapErr(err))
	}
	f.changes.set(v.ID, to, "")
	return nil
}

// VolumeBlocks returns every block a volume's files use, live and kept for
// its snapshots, each once. Which blocks a file uses is not secret: a
// locked private volume's are listed too.
func (f *FS) VolumeBlocks(ctx context.Context, name string) ([]blockstore.BlockID, error) {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	seen := map[blockstore.BlockID]bool{}
	var out []blockstore.BlockID
	for _, list := range []func(context.Context, int64) ([]meta.Inode, error){f.meta.VolumeFiles, f.meta.HistoryFiles} {
		ns, err := list(ctx, v.ID)
		if err != nil {
			return nil, fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
		}
		for _, n := range ns {
			ids, err := blocksOf(n.Content)
			if err != nil {
				return nil, fmt.Errorf("vfs: volume %s, file %d: %w", name, n.ID, err)
			}
			for _, id := range ids {
				if !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
		}
	}
	return out, nil
}
