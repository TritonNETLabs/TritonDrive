package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Master key rotation (ADR-0044). A file's data key is stored wrapped by a
// master key, in each version of its content: the live one, and those kept
// for snapshots. Rotating makes another master key current, then re-wraps
// every data key under it, so the old master key can be retired. The data
// keys stay, and so does every stored block: only metadata changes.
//
// Three things keep a key wrapped by the old master from surviving:
//
//   - A commit wraps the file key by the current master key just before it
//     publishes, under the key gate; SwitchKey takes the gate, so after the
//     switch no commit publishes one wrapped by the old.
//   - RewrapKeys re-wraps a live version under the inode's commit lock, and
//     only if its content is still what was read; a version that changed
//     meanwhile is looked at again.
//   - It repeats until one consistent read of every version finds none
//     wrapped by another master key: a restore copies versions as they are,
//     and a commit keeps the version it replaces for snapshots.

// maxRewrapPasses bounds RewrapKeys: each pass leaves only what changed
// while it ran.
const maxRewrapPasses = 10

// SwitchKey runs fn, which makes another master key current, while no commit
// is between wrapping a file key and publishing it.
func (fsys *FS) SwitchKey(fn func() error) error {
	fsys.keyGate.Lock()
	defer fsys.keyGate.Unlock()
	return fn()
}

// RewrapProgress is told, as RewrapKeys goes, how many of the versions a
// pass found wrapped by another master key it has re-wrapped.
type RewrapProgress func(done, of int)

// RewrapKeys re-wraps the data key of every file version, in every volume,
// wrapped by a master key other than the current one, until none is. It
// returns how many it re-wrapped. Blocks are not touched. A private
// volume's files wrapped by its own key are left as they are (ADR-0045).
func (fsys *FS) RewrapKeys(ctx context.Context, progress RewrapProgress) (int, error) {
	return fsys.rewrapKeys(ctx, 0, progress)
}

// rewrapKeys re-wraps what staleKeys(only) finds until it finds nothing.
func (fsys *FS) rewrapKeys(ctx context.Context, only int64, progress RewrapProgress) (int, error) {
	total := 0
	for pass := 0; ; pass++ {
		stale, err := fsys.staleKeys(ctx, only)
		if err != nil {
			return total, err
		}
		if len(stale) == 0 {
			return total, nil
		}
		if pass == maxRewrapPasses {
			return total, fmt.Errorf("vfs: %d file versions still have keys wrapped by an older key after %d passes", len(stale), pass)
		}
		for i, sv := range stale {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			done, err := fsys.rewrap(ctx, sv, only != 0)
			if err != nil {
				return total, err
			}
			if done {
				total++
			}
			if progress != nil {
				progress(i+1, len(stale))
			}
		}
	}
}

// StaleKeys counts the file versions whose data keys are wrapped by a master
// key other than the current one.
func (fsys *FS) StaleKeys(ctx context.Context) (int, error) {
	stale, err := fsys.staleKeys(ctx, 0)
	return len(stale), err
}

type staleVersion struct {
	v       meta.Version
	content []byte
}

// staleKeys lists the file versions whose data keys are wrapped by a key
// they should not be. With only 0, by a master key other than the current
// one, in any volume: a private volume's wrapped by its own key, by
// another volume key, or by a key the ring does not hold are not the master
// key's to re-wrap. With only a volume's id, that volume's not wrapped by
// its key: its own, or the current master key.
func (fsys *FS) staleKeys(ctx context.Context, only int64) ([]staleVersion, error) {
	current := fsys.engine.CurrentKEK()
	var stale []staleVersion
	err := fsys.meta.Contents(ctx, func(v meta.Version, content []byte) error {
		if only != 0 && v.Volume != only {
			return nil
		}
		var m crypto.FileMeta
		if err := m.UnmarshalBinary(content); err != nil {
			return fmt.Errorf("vfs: the content of inode %d: %w", v.Inode, err)
		}
		kek, own := m.Key.KEK, fsys.keyOf(v.Volume)
		switch {
		case only != 0:
			if own == "" {
				own = current
			}
			if kek == own {
				return nil
			}
		case own == "":
			if kek == current {
				return nil
			}
		case kek == current, kek == own, fsys.isVolumeKey(kek), !fsys.opts.Keys.Has(kek):
			return nil
		}
		stale = append(stale, staleVersion{v: v, content: bytes.Clone(content)})
		return nil
	})
	return stale, err
}

// rewrap re-wraps one version's data key by the current master key, or with
// toVolume its volume's key, unless the version changed or went since it
// was read: false then.
func (fsys *FS) rewrap(ctx context.Context, sv staleVersion, toVolume bool) (bool, error) {
	if !sv.v.Kept {
		unlock := fsys.locks.Lock(sv.v.Inode)
		defer unlock()
	}
	var m crypto.FileMeta
	if err := m.UnmarshalBinary(sv.content); err != nil {
		return false, err
	}
	kctx := ctx
	if toVolume {
		kctx = fsys.keyCtx(ctx, sv.v.Volume)
	}
	key, err := fsys.engine.Rewrap(kctx, m.Key)
	if err != nil {
		return false, fmt.Errorf("vfs: inode %d: %w", sv.v.Inode, err)
	}
	m.Key = key
	content, err := m.MarshalBinary()
	if err != nil {
		return false, err
	}
	err = fsys.meta.ReplaceContent(ctx, sv.v, sv.content, content)
	if errors.Is(err, meta.ErrConflict) || errors.Is(err, meta.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
