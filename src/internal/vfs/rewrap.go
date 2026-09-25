package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/TritonNET/TritonDrive/src/internal/crypto"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/meta"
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
// not wrapped by the current master key, until none is. It returns how many
// it re-wrapped. Blocks are not touched.
func (fsys *FS) RewrapKeys(ctx context.Context, progress RewrapProgress) (int, error) {
	total := 0
	for pass := 0; ; pass++ {
		stale, err := fsys.staleKeys(ctx)
		if err != nil {
			return total, err
		}
		if len(stale) == 0 {
			return total, nil
		}
		if pass == maxRewrapPasses {
			return total, fmt.Errorf("vfs: %d file versions still have keys wrapped by an older master key after %d passes", len(stale), pass)
		}
		for i, sv := range stale {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			done, err := fsys.rewrap(ctx, sv)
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
	stale, err := fsys.staleKeys(ctx)
	return len(stale), err
}

type staleVersion struct {
	v       meta.Version
	content []byte
}

func (fsys *FS) staleKeys(ctx context.Context) ([]staleVersion, error) {
	current := fsys.engine.CurrentKEK()
	var stale []staleVersion
	err := fsys.meta.Contents(ctx, func(v meta.Version, content []byte) error {
		var m crypto.FileMeta
		if err := m.UnmarshalBinary(content); err != nil {
			return fmt.Errorf("vfs: the content of inode %d: %w", v.Inode, err)
		}
		if m.Key.KEK != current {
			stale = append(stale, staleVersion{v: v, content: bytes.Clone(content)})
		}
		return nil
	})
	return stale, err
}

// rewrap re-wraps one version's data key by the current master key, unless
// the version changed or went since it was read: false then.
func (fsys *FS) rewrap(ctx context.Context, sv staleVersion) (bool, error) {
	if !sv.v.Kept {
		unlock := fsys.locks.Lock(sv.v.Inode)
		defer unlock()
	}
	var m crypto.FileMeta
	if err := m.UnmarshalBinary(sv.content); err != nil {
		return false, err
	}
	key, err := fsys.engine.Rewrap(ctx, m.Key)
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
