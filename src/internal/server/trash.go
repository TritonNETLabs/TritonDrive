package server

import (
	"context"
	"errors"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// The trash and the web app's uploads (ADR-0060) are swept each hour: what
// the trash has kept 30 days goes for good, and so do uploads no piece came
// to for a day. So do the thumbnails of pictures that changed or are gone
// (ADR-0062).

const (
	// TrashKeep is how long the trash keeps what was deleted into it.
	TrashKeep = 30 * 24 * time.Hour
	// UploadIdle is how long an upload waits for its next piece.
	UploadIdle = 24 * time.Hour
	sweepEvery = time.Hour
)

// sweepLoop sweeps each volume's trash and uploads until ctx ends: once at
// the start, then each hour.
func (s *Server) sweepLoop(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		s.sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweep sweeps each volume's trash and uploads once.
func (s *Server) sweep(ctx context.Context) {
	f, err := s.FS()
	if err != nil {
		return
	}
	vols, err := f.Volumes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("trash: listing the volumes failed; it is tried again in an hour", "err", err)
		}
		return
	}
	sys := vfs.WithActor(ctx, vfs.System)
	now := s.now()
	for _, info := range vols {
		v, err := f.Volume(ctx, info.Name)
		if err != nil {
			continue // gone since
		}
		trashed, terr := v.EmptyTrash(sys, now.Add(-TrashKeep))
		uploads, uerr := v.SweepUploads(sys, now.Add(-UploadIdle))
		thumbs, nerr := v.SweepThumbnails(sys)
		err = errors.Join(terr, uerr, nerr)
		switch {
		case errors.Is(err, vfs.ErrVolumeLocked) || ctx.Err() != nil:
			// A locked private volume waits for its key (ADR-0046).
		case err != nil:
			s.log.Warn("trash: sweeping a volume failed; it is tried again in an hour", "volume", info.Name, "err", err)
		}
		if trashed > 0 || uploads > 0 || thumbs > 0 {
			s.log.Info("trash: swept a volume", "volume", info.Name, "deleted_for_good", trashed, "unfinished_uploads", uploads, "old_thumbnails", thumbs)
		}
	}
}
