package server

import (
	"context"
	"fmt"

	"github.com/TritonNET/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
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
	return f.CreateVolume(ctx, name, profile, quota)
}

// SetVolumeQuota changes a volume's quota; 0 removes it.
func (s *Server) SetVolumeQuota(ctx context.Context, name string, quota int64) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	defer s.access.changed()
	return f.SetQuota(ctx, name, quota)
}

// DeleteVolume deletes a volume and everything in it. A volume that shares
// still expose, or that holds disks, cannot be deleted.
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
	defer s.access.changed()
	if err := f.DeleteVolume(ctx, name); err != nil {
		return err
	}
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
