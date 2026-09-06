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
	if profile == "" {
		profile = defaultProfile
	}
	members, err := s.accountRows(ctx, systemstore.AccountFilter{InPool: true, NotDraining: true})
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	if needs := profileNeeds(profile); needs == 0 {
		return vfs.VolumeInfo{}, invalid("unknown durability profile %q", profile)
	} else if needs > len(members) {
		return vfs.VolumeInfo{}, invalid("profile %s needs %d accounts in the pool; it has %d", profile, needs, len(members))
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
// still expose cannot be deleted.
func (s *Server) DeleteVolume(ctx context.Context, name string) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	var n int
	err = s.view(ctx, func(tx systemstore.Tx) (err error) {
		n, err = tx.CountSharesOn(name)
		return err
	})
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: %d shares expose volume %s; delete them first", ErrConflict, n, name)
	}
	defer s.access.changed()
	return f.DeleteVolume(ctx, name)
}

// Volume opens a volume for the file browser.
func (s *Server) Volume(ctx context.Context, name string) (*vfs.Volume, error) {
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	return f.Volume(ctx, name)
}
