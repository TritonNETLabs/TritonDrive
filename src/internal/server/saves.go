package server

import (
	"context"
	"sync"
	"time"
)

// Saves wait for the accounts (ADR-0067): a sync, a flush or a close
// returns once what it saved is there, with the records naming it. A
// volume may have faster saves, which return once on this node's disk.

// SetVolumeFastSaves turns a volume's faster saves on or off. The setting
// is kept with the volume in the pool, so an imported pool has it too.
func (s *Server) SetVolumeFastSaves(ctx context.Context, name string, on bool) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	was, err := s.volumeInfo(ctx, f, name)
	if err != nil {
		return err
	}
	if was.FastSaves == on {
		s.unchanged(ctx)
		return nil
	}
	if err := f.SetFastSaves(ctx, name, on); err != nil {
		return err
	}
	text := "Turned off faster saves for volume " + name + ": its saves wait until they are in the accounts."
	if on {
		text = "Turned on faster saves for volume " + name + ": its saves return before they are in the accounts."
	}
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.saves", Text: text,
		Changes: []Change{{What: "Faster saves", From: onOff(was.FastSaves), To: onOff(on)}}})
	return nil
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// journalOff is since when the pool's journal has not been running while
// it should, and why: saves wait for it, and the changes made meanwhile
// reach the accounts only with the next snapshot.
type journalOff struct {
	mu    sync.Mutex
	since time.Time
	err   string
}

func (o *journalOff) stopped(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.since = time.Now()
	if err != nil {
		o.err = err.Error()
	}
}

// status is the changes' status while the journal does not run; nil if it
// was never meant to.
func (o *journalOff) status() *ChangesStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.since.IsZero() {
		return nil
	}
	t := o.since
	return &ChangesStatus{Since: &t, Error: o.err}
}
