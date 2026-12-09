package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/alert"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/stack"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Changing a volume's protection after it is made (ADR-0052). The volume's
// new blocks go under its new profile at once; in the background, every
// block it already has -- its snapshots' too -- is stored again under it,
// as upkeep within the accounts' daily limits. The old copies are kept
// until the grace has passed, so the change needs room for the whole
// volume at the new protection while it runs. A record of it survives a
// restart; choosing the old protection again is how it is cancelled.

// volumeMoving is the setting, per volume, that its blocks are moving to
// another profile: "volume_moving:<volume>", holding a moveRecord.
const volumeMoving = "volume_moving:"

// moveRetry is how long a move that stopped for a problem waits before it
// tries again.
const moveRetry = 10 * time.Minute

// moveFlush bounds how long a move waits for the cache to upload what it
// holds before it is done: blocks written before the change may wait there
// under the old profile.
const moveFlush = 10 * time.Minute

// Why a move waits: the accounts' daily limits, an account not answering,
// no room in the pool, or another problem.
const (
	MoveLimits      = "limits"
	MoveUnreachable = "unreachable"
	MoveNoSpace     = "space"
	MoveError       = "error"
)

type moveRecord struct {
	From    string    `json:"from"`
	To      string    `json:"to"`
	Started time.Time `json:"started"`
}

// Moving is a volume's blocks moving to another profile.
type Moving struct {
	From    string    `json:"from"`
	To      string    `json:"to"`
	Started time.Time `json:"started"`
	// Done and Total are bytes of the volume's blocks: those under To, of
	// all of them. Total is 0 until it has looked.
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
	// Paused says why it waits, if it does (MoveLimits and so on): for
	// the limits until PausedUntil; for a problem it tries again every few
	// minutes, and Error says what went wrong.
	Paused      string     `json:"paused,omitempty"`
	PausedUntil *time.Time `json:"paused_until,omitempty"`
	Error       string     `json:"error,omitempty"`
}

type moveState struct {
	Moving
	cancel context.CancelFunc // stops the pass under way
	since  time.Time          // when it stopped for a problem
}

// volumeMoves is what the server knows of volumes moving.
type volumeMoves struct {
	// op makes a change of profile, a rename and a move's end one at a
	// time, so a move never ends over a change made meanwhile.
	op    sync.Mutex
	mu    sync.Mutex
	state map[string]*moveState
	wake  chan struct{}
}

func (m *volumeMoves) wakeCh() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.wake == nil {
		m.wake = make(chan struct{}, 1)
	}
	return m.wake
}

// kick wakes the mover, and stops the pass under way for name, if any:
// its target changed.
func (m *volumeMoves) kick(name string) {
	m.mu.Lock()
	if st := m.state[name]; st != nil && st.cancel != nil {
		st.cancel()
	}
	m.mu.Unlock()
	select {
	case m.wakeCh() <- struct{}{}:
	default:
	}
}

// with runs fn on name's state, made from rec if new.
func (m *volumeMoves) with(name string, rec moveRecord, fn func(*moveState)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == nil {
		m.state = map[string]*moveState{}
	}
	st := m.state[name]
	if st == nil || st.To != rec.To || !st.Started.Equal(rec.Started) {
		st = &moveState{Moving: Moving{From: rec.From, To: rec.To, Started: rec.Started}}
		m.state[name] = st
	}
	fn(st)
}

func (m *volumeMoves) forget(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.state[name]; st != nil && st.cancel != nil {
		st.cancel()
	}
	delete(m.state, name)
}

// rename moves a volume's state to its new name. The pass under way stops,
// and goes on under the new name.
func (m *volumeMoves) rename(from, to string) {
	m.mu.Lock()
	if st := m.state[from]; st != nil {
		if st.cancel != nil {
			st.cancel()
		}
		st.cancel = nil
		delete(m.state, from)
		m.state[to] = st
	}
	m.mu.Unlock()
	select {
	case m.wakeCh() <- struct{}{}:
	default:
	}
}

// keep forgets the state of volumes not in names.
func (m *volumeMoves) keep(names map[string]moveRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for n := range m.state {
		if _, ok := names[n]; !ok {
			delete(m.state, n)
		}
	}
}

// SetVolumeProfile changes a volume's durability profile (ADR-0052): its
// new blocks are stored under it at once, and the blocks it has move to it
// in the background. It refuses a profile the pool can't provide, and one
// it hasn't room for: the old copies are kept for a while, so the whole
// volume must fit at the new protection. Choosing the profile a move came
// from cancels it -- the blocks already moved move back.
func (s *Server) SetVolumeProfile(ctx context.Context, name, profile string) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	s.moves.op.Lock()
	defer s.moves.op.Unlock()
	info, err := s.volumeInfo(ctx, f, name)
	if err != nil {
		return err
	}
	if profile == info.Profile {
		s.unchanged(ctx)
		return nil
	}
	if profile, err = s.checkProfile(ctx, profile); err != nil {
		return err
	}
	need := info.Used
	s.moves.mu.Lock()
	if st := s.moves.state[name]; st != nil && st.From == profile && st.Total > 0 {
		// Cancelling: only what has moved moves back.
		need = int64(float64(info.Used) * float64(st.Done) / float64(st.Total))
	}
	s.moves.mu.Unlock()
	if free, err := s.freeSpace(ctx, profile); err == nil && free >= 0 && need > free {
		return fmt.Errorf("%w: volume %s needs room for %s at %s; the pool has room for %s", vfs.ErrNoSpace,
			name, alert.FormatBytes(need), profileLabel(profile), alert.FormatBytes(free))
	}
	rec := moveRecord{From: info.Profile, To: profile, Started: s.now().UTC()}
	raw, _ := json.Marshal(rec)
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.SetSetting(volumeMoving+name, raw) }); err != nil {
		return err
	}
	if err := f.SetProfile(ctx, name, profile); err != nil {
		return err
	}
	s.moves.kick(name) // the pass under way, for the old profile, stops
	s.moves.with(name, rec, func(*moveState) {})
	s.log.Info("volume protection changing", "volume", name, "from", rec.From, "to", profile)
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.protection", Text: "Started changing volume " + name + "'s protection. Its blocks move in the background.",
		Changes: []Change{{What: "Protection", From: profileLabel(rec.From), To: profileLabel(profile)}}})
	return nil
}

// Moves are the volumes moving to another profile, by name.
func (s *Server) Moves(ctx context.Context) (map[string]Moving, error) {
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	recs, err := s.movingVolumes(ctx, f)
	if err != nil {
		return nil, err
	}
	out := map[string]Moving{}
	s.moves.mu.Lock()
	defer s.moves.mu.Unlock()
	for name, rec := range recs {
		m := Moving{From: rec.From, To: rec.To, Started: rec.Started}
		if st := s.moves.state[name]; st != nil && st.To == rec.To && st.Started.Equal(rec.Started) {
			m = st.Moving
		}
		out[name] = m
	}
	return out, nil
}

// movingVolumes reads the records of volumes moving.
func (s *Server) movingVolumes(ctx context.Context, f *vfs.FS) (map[string]moveRecord, error) {
	vs, err := f.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]moveRecord{}
	err = s.view(ctx, func(tx systemstore.Tx) error {
		for _, v := range vs {
			raw, ok, err := tx.Setting(volumeMoving + v.Name)
			if err != nil {
				return err
			}
			var rec moveRecord
			if ok && json.Unmarshal(raw, &rec) == nil && rec.To != "" {
				out[v.Name] = rec
			}
		}
		return nil
	})
	return out, err
}

// moveLoop moves volumes' blocks while the pool is open: those recorded
// when it opens -- a restart goes on -- and those changed since.
func (s *Server) moveLoop(ctx context.Context, st *stack.Stack) {
	wake := s.moves.wakeCh()
	for {
		wait := s.runMoves(ctx, st)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// runMoves moves each volume recorded as moving, one at a time, and says
// when to look again.
func (s *Server) runMoves(ctx context.Context, st *stack.Stack) time.Duration {
	f, err := s.FS()
	if err != nil {
		return moveRetry
	}
	recs, err := s.movingVolumes(ctx, f)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("reading the volumes moving failed", "err", err)
		}
		return moveRetry
	}
	s.moves.keep(recs)
	next := 24 * time.Hour
	for _, name := range slices.Sorted(maps.Keys(recs)) {
		if ctx.Err() != nil {
			return 0
		}
		next = min(next, s.moveVolume(ctx, st, f, name, recs[name]))
	}
	return next
}

// moveVolume moves a volume's blocks to the profile rec names, pass after
// pass until one finds nothing to move, and says when to look again.
func (s *Server) moveVolume(ctx context.Context, st *stack.Stack, f *vfs.FS, name string, rec moveRecord) time.Duration {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.moves.with(name, rec, func(m *moveState) { m.cancel = cancel })
	stopped := func(err error) time.Duration {
		if pctx.Err() != nil {
			return 0 // changed meanwhile, or the pool is closing
		}
		return s.moveStopped(ctx, name, rec, err)
	}

	// A change recorded but not made -- the node stopped in between -- is
	// made now.
	s.moves.op.Lock()
	info, err := s.volumeInfo(pctx, f, name)
	if err == nil && info.Profile != rec.To {
		err = f.SetProfile(pctx, name, rec.To)
	}
	s.moves.op.Unlock()
	if errors.Is(err, fs.ErrNotExist) {
		return time.Second // renamed or deleted meanwhile: look again
	}
	if err != nil {
		return stopped(err)
	}

	flushed, stuck := false, 0
	for {
		ids, err := f.VolumeBlocks(pctx, name)
		if errors.Is(err, fs.ErrNotExist) {
			return time.Second // renamed or deleted meanwhile: look again
		}
		if err != nil {
			return stopped(err)
		}
		sh, err := st.Redundancy.Share(pctx, ids, rec.To)
		if err != nil {
			return stopped(err)
		}
		s.moves.with(name, rec, func(m *moveState) {
			m.Done, m.Total = sh.UnderBytes, sh.Bytes
			m.Paused, m.PausedUntil, m.Error, m.since = "", nil, "", time.Time{}
		})
		if sh.UnderBlocks == sh.Blocks {
			// Blocks written before the change may wait in the cache under
			// the old profile: once they are up, a last look.
			if st.Cache != nil && !flushed {
				fctx, done := context.WithTimeout(pctx, moveFlush)
				err := st.Cache.Flush(fctx)
				done()
				if err != nil {
					return stopped(fmt.Errorf("uploading what the cache holds: %w", err))
				}
				flushed = true
				continue
			}
			if s.moveDone(ctx, f, name, rec) {
				return 24 * time.Hour
			}
			return 0 // changed again meanwhile
		}
		rep, err := st.Redundancy.MigrateBlocks(pctx, ids, rec.To, func(n int64) {
			s.moves.with(name, rec, func(m *moveState) { m.Done = min(m.Done+n, m.Total) })
		})
		switch {
		case ctx.Err() != nil:
			return 0
		case pctx.Err() != nil:
			return 0 // its profile changed: start again
		case err != nil:
			return stopped(err)
		case rep.Stopped == redundancy.StoppedLimits:
			now := s.now().UTC()
			until := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
			s.moves.with(name, rec, func(m *moveState) { m.Paused, m.PausedUntil = MoveLimits, &until })
			s.log.Info("volume protection change paused for the accounts' daily limits", "volume", name, "until", until)
			return until.Sub(now) + time.Second
		case rep.Moved == 0:
			// Found blocks to move, but none moved: deleted meanwhile, as
			// a next pass shows -- unless that keeps happening.
			if stuck++; stuck >= 3 {
				return stopped(errors.New("some of its blocks would not move"))
			}
		default:
			stuck, flushed = 0, false
		}
	}
}

// moveDone ends a move that left nothing to do, unless the volume's
// profile changed meanwhile, and reports whether it did.
func (s *Server) moveDone(ctx context.Context, f *vfs.FS, name string, rec moveRecord) bool {
	s.moves.op.Lock()
	defer s.moves.op.Unlock()
	same := false
	err := s.update(ctx, func(tx systemstore.Tx) error {
		raw, ok, err := tx.Setting(volumeMoving + name)
		if err != nil || !ok {
			return err
		}
		var now moveRecord
		if json.Unmarshal(raw, &now) == nil && now != rec {
			return nil
		}
		same = true
		return tx.DeleteSetting(volumeMoving + name)
	})
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("ending a volume's protection change failed", "volume", name, "err", err)
		}
		return false
	}
	if same {
		s.moves.forget(name)
		s.log.Info("volume protection changed", "volume", name, "to", rec.To, "took", s.now().Sub(rec.Started).Round(time.Second))
		s.recordByNode(Entry{Area: AreaVolumes, Action: "volume.protection.done",
			Text: "Finished changing volume " + name + "'s protection to " + profileLabel(rec.To) + "."})
	}
	return same
}

// moveStopped records why a move stopped, and says when to try again.
func (s *Server) moveStopped(ctx context.Context, name string, rec moveRecord, err error) time.Duration {
	why := MoveError
	switch {
	case errors.Is(err, blockstore.ErrUnavailable) || s.anAccountDown(ctx):
		why = MoveUnreachable
	case errors.Is(err, blockstore.ErrNoSpace):
		why = MoveNoSpace
	}
	s.moves.with(name, rec, func(m *moveState) {
		if m.since.IsZero() {
			m.since = s.now()
		}
		m.Paused, m.PausedUntil, m.Error = why, nil, clip(err.Error(), 300)
	})
	s.log.Warn("volume protection change stopped; it tries again in a few minutes", "volume", name, "to", rec.To, "err", err)
	return moveRetry
}

// anAccountDown reports whether a pool member isn't answering.
func (s *Server) anAccountDown(ctx context.Context) bool {
	bs, _ := s.backendStatus(ctx)
	for _, b := range bs {
		if !b.Healthy {
			return true
		}
	}
	return false
}

// moveConditions are the moves stopped for a problem, to alert about once
// they have lasted a while. Those an account's trouble explains are told
// as the account's.
func (s *Server) moveConditions(troubled func(string) bool) []alertCond {
	s.moves.mu.Lock()
	defer s.moves.mu.Unlock()
	var out []alertCond
	for _, name := range slices.Sorted(maps.Keys(s.moves.state)) {
		m := s.moves.state[name]
		if m.since.IsZero() {
			continue
		}
		key := "moving:" + name
		if m.Paused == MoveUnreachable && troubled(key) {
			continue
		}
		var why string
		switch m.Paused {
		case MoveUnreachable:
			why = "An account isn't answering."
		case MoveNoSpace:
			why = "The pool has no room for it. Add an account, or give the accounts more room."
		default:
			why = "The last error: " + m.Error
		}
		to := profileLabel(m.To)
		out = append(out, alertCond{key: key, kind: "volume-moving", subject: name, wait: 30 * time.Minute, since: m.since, page: "volumes",
			title: fmt.Sprintf("Volume %s has stopped moving to %s", name, to),
			text:  why + " It tries again every few minutes. Its files can still be read and written meanwhile.",
			fixed: fmt.Sprintf("Volume %s is moving to %s again", name, to)})
	}
	return out
}

// profileLabel is a profile's name for people.
func profileLabel(name string) string {
	for _, c := range catalogue {
		if c.p.Name == name {
			return c.label
		}
	}
	return name
}
