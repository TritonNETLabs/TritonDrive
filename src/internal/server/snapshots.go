package server

import (
	"context"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/vfs"
)

// Volume snapshots (ADR-0021): read-only states of a volume, taken by each
// volume's schedule or by hand, browsable and restorable from the web app
// and, over SMB, as Windows' Previous Versions.

// scheduleEvery is how often the snapshot schedule runs; snapshots are
// taken at most once per hour.
const scheduleEvery = time.Minute

// SnapshotList is a volume's snapshots, newest first, and -- when asked
// for, as it reads every file record -- the bytes of file content only they
// hold.
type SnapshotList struct {
	Snapshots []vfs.Snapshot
	Held      *int64
}

// Snapshots lists a volume's snapshots, with the space they hold if held.
func (s *Server) Snapshots(ctx context.Context, volume string, held bool) (SnapshotList, error) {
	f, err := s.FS()
	if err != nil {
		return SnapshotList{}, err
	}
	list, err := f.Snapshots(ctx, volume)
	if err != nil || !held {
		return SnapshotList{Snapshots: list}, err
	}
	n, err := f.SnapshotSpace(ctx, volume)
	return SnapshotList{Snapshots: list, Held: &n}, err
}

// TakeSnapshot takes a snapshot of a volume now; it is kept until deleted.
func (s *Server) TakeSnapshot(ctx context.Context, volume, name string) (vfs.Snapshot, error) {
	f, err := s.FS()
	if err != nil {
		return vfs.Snapshot{}, err
	}
	return f.TakeSnapshot(ctx, volume, name)
}

// DeleteSnapshot deletes a snapshot; vfs.ErrLocked while it is locked.
func (s *Server) DeleteSnapshot(ctx context.Context, volume string, id int64) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	if err := f.DeleteSnapshot(ctx, volume, id); err != nil {
		return err
	}
	s.log.Info("deleted a volume snapshot", "volume", volume, "snapshot", id)
	return nil
}

// SetSnapshotPolicy changes a volume's snapshot schedule.
func (s *Server) SetSnapshotPolicy(ctx context.Context, volume string, p vfs.Policy) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	defer s.access.changed()
	if err := f.SetPolicy(ctx, volume, p); err != nil {
		return err
	}
	s.log.Info("changed a volume's snapshot schedule", "volume", volume, "hourly", p.Hourly, "daily", p.Daily,
		"weekly", p.Weekly, "monthly", p.Monthly, "lock_days", p.LockDays)
	return nil
}

// snapshotLoop runs the volumes' snapshot schedules until ctx ends: once at
// the start, so a node that was down catches up, then every minute.
func (s *Server) snapshotLoop(ctx context.Context) {
	t := time.NewTicker(scheduleEvery)
	defer t.Stop()
	for {
		if f, err := s.FS(); err == nil {
			r, err := f.RunSchedule(ctx)
			if err != nil && ctx.Err() == nil {
				s.log.Warn("volume snapshot schedule failed", "err", err)
			}
			if r.Taken+r.Deleted > 0 {
				s.log.Debug("volume snapshot schedule", "taken", r.Taken, "deleted", r.Deleted)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
