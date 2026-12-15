package server

import (
	"context"
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Volumes lists the pool's volumes.
func (s *Server) Volumes(ctx context.Context) ([]vfs.VolumeInfo, error) {
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	return f.Volumes(ctx)
}

// CreateVolume creates a volume with a durability profile the pool can
// provide and an optional quota in bytes.
func (s *Server) CreateVolume(ctx context.Context, name, profile string, quota int64) (vfs.VolumeInfo, error) {
	f, err := s.FS()
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	if profile, err = s.checkProfile(ctx, profile); err != nil {
		return vfs.VolumeInfo{}, err
	}
	defer s.access.changed()
	info, err := f.CreateVolume(ctx, name, profile, quota)
	if err == nil {
		s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.add", Text: "Added volume " + name + ".", Changes: newVolumeChanges(profile, quota)})
	}
	return info, err
}

// newVolumeChanges are a new volume's settings, for the audit log.
func newVolumeChanges(profile string, quota int64) []Change {
	return []Change{{What: "Protection", To: profileLabel(profile)}, {What: "Quota", To: sizeOr(quota, "none")}}
}

// SetVolumeQuota changes a volume's quota; 0 removes it.
func (s *Server) SetVolumeQuota(ctx context.Context, name string, quota int64) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	was, err := s.volumeInfo(ctx, f, name)
	if err != nil {
		return err
	}
	if was.Quota == quota {
		s.unchanged(ctx)
		return nil
	}
	defer s.access.changed()
	if err := f.SetQuota(ctx, name, quota); err != nil {
		return err
	}
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.quota", Text: "Changed volume " + name + "'s quota.",
		Changes: []Change{{What: "Quota", From: sizeOr(was.Quota, "none"), To: sizeOr(quota, "none")}}})
	return nil
}

// DeleteVolume deletes a volume and everything in it. A volume that shares
// still expose, that holds disks, or files locked in compliance mode
// (ADR-0074), cannot be deleted.
func (s *Server) DeleteVolume(ctx context.Context, name string) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	var n, disks int
	err = s.view(ctx, func(tx systemstore.Tx) (err error) {
		if n, err = tx.CountSharesOn(name); err != nil {
			return err
		}
		disks, err = tx.CountDisksOn(name)
		return err
	})
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: %d shares expose volume %s; delete them first", ErrConflict, n, name)
	}
	if disks > 0 {
		return fmt.Errorf("%w: volume %s holds %d disks; delete them first", ErrConflict, name, disks)
	}
	// Files locked in compliance mode keep their volume (ADR-0074): a
	// folder of them may have moved out of its bucket.
	if err := s.retainedIn(ctx, name, "/", "volume "+name); err != nil {
		return err
	}
	defer s.access.changed()
	if err := f.DeleteVolume(ctx, name); err != nil {
		return err
	}
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.delete", Text: "Deleted volume " + name + ", with everything in it."})
	defer s.refreshLocked(ctx)
	return s.forgetVolumeKeys(ctx, name)
}

// Volume opens a volume for the file browser.
func (s *Server) Volume(ctx context.Context, name string) (*vfs.Volume, error) {
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	return f.Volume(ctx, name)
}
