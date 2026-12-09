package server

import (
	"context"
	"strconv"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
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
	snap, err := f.TakeSnapshot(ctx, volume, name)
	if err == nil {
		label := strconv.FormatInt(snap.ID, 10)
		if name != "" {
			label += " (" + name + ")"
		}
		s.Record(ctx, Entry{Area: AreaVolumes, Action: "snapshot.add", Text: "Took snapshot " + label + " of volume " + volume + "."})
	}
	return snap, err
}

// DeleteSnapshot deletes a snapshot; vfs.ErrLocked while it is locked.
func (s *Server) DeleteSnapshot(ctx context.Context, volume string, id int64) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	name := snapshotName(ctx, f, volume, id)
	if err := f.DeleteSnapshot(ctx, volume, id); err != nil {
		return err
	}
	s.log.Info("deleted a volume snapshot", "volume", volume, "snapshot", id)
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "snapshot.delete", Text: "Deleted snapshot " + name + " of volume " + volume + "."})
	return nil
}

// snapshotName names a volume's snapshot for the audit log: its id, with
// its name if it has one.
func snapshotName(ctx context.Context, f *vfs.FS, volume string, id int64) string {
	name := strconv.FormatInt(id, 10)
	if list, err := f.Snapshots(ctx, volume); err == nil {
		for _, sn := range list {
			if sn.ID == id && sn.Name != "" {
				name += " (" + sn.Name + ")"
			}
		}
	}
	return name
}

// RecordRestore records that path p of a volume was restored from a
// snapshot, to the path to; replace says it replaced what was at p. The
// file browser restores through the volume itself.
func (s *Server) RecordRestore(ctx context.Context, volume string, snapshot int64, p, to string, replace bool) {
	name := strconv.FormatInt(snapshot, 10)
	if f, err := s.FS(); err == nil {
		name = snapshotName(ctx, f, volume, snapshot)
	}
	text := "Restored " + p + " in volume " + volume + " from snapshot " + name
	if replace {
		text += ", replacing what was there."
	} else {
		text += ", as " + to + "."
	}
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.restore", Text: text})
}

// SetSnapshotPolicy changes a volume's snapshot schedule.
func (s *Server) SetSnapshotPolicy(ctx context.Context, volume string, p vfs.Policy) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	was, err := s.volumeInfo(ctx, f, volume)
	if err != nil {
		return err
	}
	var c changes
	n := strconv.Itoa
	c.add("Hourly snapshots kept", n(was.Policy.Hourly), n(p.Hourly))
	c.add("Daily snapshots kept", n(was.Policy.Daily), n(p.Daily))
	c.add("Weekly snapshots kept", n(was.Policy.Weekly), n(p.Weekly))
	c.add("Monthly snapshots kept", n(was.Policy.Monthly), n(p.Monthly))
	c.add("Days each is locked", n(was.Policy.LockDays), n(p.LockDays))
	if len(c) == 0 {
		s.unchanged(ctx)
		return nil
	}
	defer s.access.changed()
	if err := f.SetPolicy(ctx, volume, p); err != nil {
		return err
	}
	s.log.Info("changed a volume's snapshot schedule", "volume", volume, "hourly", p.Hourly, "daily", p.Daily,
		"weekly", p.Weekly, "monthly", p.Monthly, "lock_days", p.LockDays)
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.snapshots", Text: "Changed volume " + volume + "'s snapshot schedule.", Changes: c})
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
