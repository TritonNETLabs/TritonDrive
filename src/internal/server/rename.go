package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Renaming a volume (ADR-0052). Shares go by their own names, so every
// protocol and Kubernetes go on as they were; the records that name the
// volume follow it: shares, a private volume's key copies -- sealed to
// its name -- a key change or a protection change under way, the Tang
// servers that open it, and the locks protocols keep across restarts.

// volumeRename is the note of a rename under way, saved first: a restart
// in the middle finishes it.
const volumeRename = "volume_rename"

type renameNote struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// keptLockProtocols are the protocols whose kept locks name volumes, in a
// "volume" member of their records (adapter.LockKeeper).
var keptLockProtocols = []string{"webdav", "nfs", "nfs4"}

// RenameVolume gives a volume another name. A locked private volume must
// be opened first: its key's copies are sealed to its name.
func (s *Server) RenameVolume(ctx context.Context, name, to string) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	if !vfs.ValidVolumeName(to) {
		return invalid("invalid volume name %q", to)
	}
	if err := s.renamed(ctx, f); err != nil {
		return err
	}
	err = s.rename(ctx, f, name, to)
	if err == nil {
		s.access.changed()
		s.changes.notify()
		s.refreshLocked(ctx)
		s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.rename", Text: "Renamed volume " + name + " to " + to + ".",
			Changes: []Change{{What: "Name", From: name, To: to}}})
	}
	return err
}

func (s *Server) rename(ctx context.Context, f *vfs.FS, name, to string) error {
	s.moves.op.Lock()
	defer s.moves.op.Unlock()
	s.priv.mu.Lock()
	defer s.priv.mu.Unlock()
	key, open, err := f.VolumeKey(ctx, name)
	if err != nil {
		return err
	}
	if to == name {
		return nil
	}
	if _, _, err := f.VolumeKey(ctx, to); err == nil {
		return fmt.Errorf("%w: volume %s exists", ErrConflict, to)
	}
	if key != "" && !open {
		return fmt.Errorf("%w: volume %s is locked; open it, then rename it", ErrConflict, name)
	}
	if s.priv.changing[name] {
		return fmt.Errorf("%w: volume %s's key is changing; try again in a minute", ErrConflict, name)
	}
	ks := s.priv.keys[name]

	// The note, and the volume's keys sealed to the new name, go first.
	note := renameNote{From: name, To: to}
	raw, _ := json.Marshal(note)
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if err := tx.SetSetting(volumeRename, raw); err != nil {
			return err
		}
		if len(ks) == 0 {
			return nil
		}
		holders, err := s.holdersOf(tx, name)
		if err != nil {
			return err
		}
		copies, err := sealVolumeKeys(to, ks, holders, s.newCopy)
		if err != nil {
			return err
		}
		if err := tx.DeleteVolumeKeys(to, "", ""); err != nil { // a deleted volume's
			return err
		}
		for _, c := range copies {
			if err := tx.PutVolumeKey(c); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := f.RenameVolume(ctx, name, to); err != nil {
		s.update(context.WithoutCancel(ctx), func(tx systemstore.Tx) error {
			if err := tx.DeleteVolumeKeys(to, "", ""); err != nil {
				return err
			}
			return tx.DeleteSetting(volumeRename)
		})
		return err
	}
	if ks != nil {
		s.priv.keys[to] = ks
		delete(s.priv.keys, name)
	}
	err = s.finishRename(ctx, note)
	s.moves.rename(name, to) // once its record is under the new name
	if err != nil {
		return fmt.Errorf("volume %s is renamed %s, but its records are not all yet; they are when TritonDrive next starts: %w", name, to, err)
	}
	s.log.Info("volume renamed", "from", name, "to", to)
	return nil
}

// renamed finishes a rename a restart or a failure left half done.
func (s *Server) renamed(ctx context.Context, f *vfs.FS) error {
	var note renameNote
	var ok bool
	err := s.view(ctx, func(tx systemstore.Tx) error {
		raw, found, err := tx.Setting(volumeRename)
		if err != nil || !found {
			return err
		}
		ok = json.Unmarshal(raw, &note) == nil && note.From != "" && note.To != ""
		return nil
	})
	if err != nil || !ok {
		return err
	}
	if _, _, err := f.VolumeKey(ctx, note.From); err == nil {
		if err := f.RenameVolume(ctx, note.From, note.To); err != nil {
			return fmt.Errorf("finishing the rename of volume %s to %s: %w", note.From, note.To, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.priv.mu.Lock()
	if ks := s.priv.keys[note.From]; ks != nil {
		s.priv.keys[note.To] = ks
		delete(s.priv.keys, note.From)
	}
	s.priv.mu.Unlock()
	err = s.finishRename(ctx, note)
	s.moves.rename(note.From, note.To)
	if err != nil {
		return fmt.Errorf("finishing the rename of volume %s to %s: %w", note.From, note.To, err)
	}
	s.log.Info("a volume's rename finished", "from", note.From, "to", note.To)
	return nil
}

// finishRename moves the records naming a renamed volume to its new name,
// and ends with the note. It may run again.
func (s *Server) finishRename(ctx context.Context, n renameNote) error {
	s.renameKeptLocks(n)
	if err := s.flushLocks(ctx); err != nil {
		return err
	}
	return s.update(ctx, func(tx systemstore.Tx) error {
		shares, err := tx.Shares()
		if err != nil {
			return err
		}
		for _, sh := range shares {
			if sh.Volume == n.From {
				sh.Volume = n.To
				if err := tx.UpdateShare(sh); err != nil {
					return err
				}
			}
		}
		disks, err := tx.Disks()
		if err != nil {
			return err
		}
		for _, d := range disks {
			if d.Volume == n.From {
				d.Volume = n.To
				if err := tx.UpdateDisk(d); err != nil {
					return err
				}
			}
		}
		// The key's copies under the old name go once those under the new
		// one are there: they were sealed first.
		old, err := tx.VolumeKeys(n.From)
		if err != nil {
			return err
		}
		if len(old) > 0 {
			now, err := tx.VolumeKeys(n.To)
			if err != nil {
				return err
			}
			if len(now) == 0 {
				return fmt.Errorf("volume %s has no key copies under its new name", n.To)
			}
			if err := tx.DeleteVolumeKeys(n.From, "", ""); err != nil {
				return err
			}
		}
		for _, prefix := range []string{volumeKeyChange, volumeMoving} {
			v, ok, err := tx.Setting(prefix + n.From)
			if err != nil {
				return err
			}
			if ok {
				if err := tx.SetSetting(prefix+n.To, v); err != nil {
					return err
				}
				if err := tx.DeleteSetting(prefix + n.From); err != nil {
					return err
				}
			}
		}
		if err := renameTang(tx, n.From, n.To); err != nil {
			return err
		}
		for _, p := range keptLockProtocols {
			ls, err := tx.Locks(p)
			if err != nil {
				return err
			}
			for k, d := range ls {
				if nd, ok := renamedLock(d, n); ok {
					if err := tx.PutLock(p, k, nd); err != nil {
						return err
					}
				}
			}
		}
		return tx.DeleteSetting(volumeRename)
	})
}

// renameKeptLocks renames the volume in the kept locks waiting to be
// written.
func (s *Server) renameKeptLocks(n renameNote) {
	s.keep.mu.Lock()
	defer s.keep.mu.Unlock()
	for k, d := range s.keep.pending {
		if nd, ok := renamedLock(d, n); ok && slices.Contains(keptLockProtocols, k.protocol) {
			s.keep.pending[k] = nd
		}
	}
}

// renamedLock is a kept lock's record naming n.To instead of n.From, if it
// named n.From.
func renamedLock(d []byte, n renameNote) ([]byte, bool) {
	if !bytes.Contains(d, []byte(`"volume"`)) {
		return nil, false
	}
	var rec map[string]json.RawMessage
	if json.Unmarshal(d, &rec) != nil {
		return nil, false
	}
	var v string
	if json.Unmarshal(rec["volume"], &v) != nil || v != n.From {
		return nil, false
	}
	rec["volume"], _ = json.Marshal(n.To)
	out, err := json.Marshal(rec)
	return out, err == nil
}

// renameTang has the Tang servers that open a volume open it under its new
// name.
func renameTang(tx systemstore.Tx, from, to string) error {
	ts, err := tangServers(tx)
	if err != nil || ts == nil {
		return err
	}
	changed := false
	for i := range ts {
		if j := slices.Index(ts[i].Volumes, from); j >= 0 {
			ts[i].Volumes[j] = to
			slices.Sort(ts[i].Volumes)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return setTangServers(tx, ts)
}
