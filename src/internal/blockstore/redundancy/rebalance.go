package redundancy

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Rebalancing (ADR-0037) moves shards towards Balance's targets: from the
// backend furthest over its target to those under theirs, a shard at a
// time with the primitive Drain uses, so redundancy never drops. A move
// needs the source's shard as it is -- one that cannot be read is left
// alone, not rebuilt from the others, which would take several downloads
// for one -- and, at the target, room, a failure domain the block does not
// use yet, and no rest. Each move spends both backends' daily budgets
// (budget); when none is left the run waits for the next UTC day, or stops.
//
// A move must narrow the spread: what the source holds over its target and
// what the destination lacks of its own come to more than the shard, so
// the sum of each backend's distance from its target, squared, falls with
// every move and a run cannot go round in circles. Moves go from backends
// over their target by half a shard or more to backends under theirs by as
// much. Near the end, the blocks a backend under its target lacks may be
// held only by backends near their target, while those over it hold only
// blocks it has: then, and only then, the half shards drop. A backend
// within half a shard of its target may give one up, and one less than
// half a shard under it may take one: the backend over its target passes
// a shard to one a little under its target, which then gives the backend
// that lacks blocks one of them.

// RebalanceOptions controls Rebalance.
type RebalanceOptions struct {
	// Auto moves shards only between AutoRebalance backends, within
	// automatic rebalancing's share of their daily limits.
	Auto bool
	// WaitForLimits makes a run that spent the day's budgets wait for the
	// next UTC day and go on, instead of stopping.
	WaitForLimits bool
	// MaxBytes caps the shard bytes moved; 0 is no cap.
	MaxBytes int64
}

// Why a rebalancing run ended.
const (
	StoppedBalanced = "balanced"     // every backend within a shard of its target
	StoppedLimits   = "daily-limits" // the day's budgets are spent
	StoppedMaxBytes = "max-bytes"
	StoppedStuck    = "stuck"    // what is left cannot move
	StoppedCanceled = "canceled" // stopped, or taken over by a manual run
)

// ErrRebalanceRunning means a rebalancing run is already going.
var ErrRebalanceRunning = errors.New("redundancy: rebalancing is already running")

// RebalanceReport summarises one Rebalance.
type RebalanceReport struct {
	Moved      int
	BytesMoved int64
	// Skipped counts shards that could not move: unreadable, or refused
	// by every target.
	Skipped int
	Stopped string
}

// RebalanceState is the current or last rebalancing run; zero when none
// has run since the store opened.
type RebalanceState struct {
	Running  bool
	Auto     bool
	Started  time.Time
	Finished time.Time // zero while running
	// ToMove is the shard bytes the run set out to move; Moved those it has.
	ToMove, Moved int64
	// PausedUntil is when a run waiting for the next UTC day goes on.
	PausedUntil time.Time
	Stopped     string
	Error       string
}

type rebalancer struct {
	run sync.Mutex // held by the running run

	mu      sync.Mutex
	state   RebalanceState
	cancel  context.CancelFunc
	waiting bool          // a manual run waits for an automatic one to stop
	wake    chan struct{} // closed when settings change: a paused run looks again
	check   chan struct{} // AutoRebalanceChecks
}

// wakeRebalance tells a run paused for the day that limits changed.
func (s *Store) wakeRebalance() {
	s.rebal.mu.Lock()
	defer s.rebal.mu.Unlock()
	if s.rebal.wake != nil {
		close(s.rebal.wake)
		s.rebal.wake = nil
	}
}

// AutoRebalanceChecks delivers a value when automatic rebalancing should
// be checked before its next hour: an account was ticked for it, or an
// account's daily limits changed. The daemon's maintenance listens.
func (s *Store) AutoRebalanceChecks() <-chan struct{} { return s.rebal.check }

// askAutoRebalance asks for a check; one asked for already is enough.
func (s *Store) askAutoRebalance() {
	select {
	case s.rebal.check <- struct{}{}:
	default:
	}
}

// RebalanceState reports the current or last run.
func (s *Store) RebalanceState() RebalanceState {
	s.rebal.mu.Lock()
	defer s.rebal.mu.Unlock()
	return s.rebal.state
}

// StopRebalance stops the running run, if any.
func (s *Store) StopRebalance() {
	s.rebal.mu.Lock()
	defer s.rebal.mu.Unlock()
	if s.rebal.cancel != nil {
		s.rebal.cancel()
	}
}

// Rebalance moves shards towards the balance's targets until nothing is
// worth moving, the day's budgets are spent, or ctx ends. A manual run stops
// a running automatic one and takes over; an automatic one never
// interrupts a manual one, and returns ErrRebalanceRunning instead.
func (s *Store) Rebalance(ctx context.Context, opts RebalanceOptions) (RebalanceReport, error) {
	if err := s.takeRebalance(opts.Auto); err != nil {
		return RebalanceReport{}, err
	}
	defer s.rebal.run.Unlock()

	parent := ctx
	ctx, cancel := context.WithCancel(backend.WithUpkeep(ctx))
	defer cancel()
	sum, err := s.placements.Summary(ctx)
	if err != nil {
		return RebalanceReport{}, err
	}
	bal := s.balance(sum)
	toMove := bal.ToMove
	if opts.Auto {
		toMove = bal.AutoToMove
	}
	s.rebal.mu.Lock()
	s.rebal.state = RebalanceState{Running: true, Auto: opts.Auto, Started: s.now(), ToMove: toMove}
	s.rebal.cancel = cancel
	s.rebal.mu.Unlock()

	var rep RebalanceReport
	// Even free space is the means, room the end: moving data for no room,
	// or for less than 1% of what moves, is traffic for nothing.
	if gain := bal.Gain(opts.Auto); gain == 0 || gain*100 < toMove {
		rep.Stopped = StoppedBalanced
	} else {
		rep, err = s.rebalance(ctx, opts, sum)
	}
	if errors.Is(err, context.Canceled) && parent.Err() == nil {
		err = nil // stopped on purpose
	}

	s.rebal.mu.Lock()
	st := &s.rebal.state
	st.Running, st.Finished, st.PausedUntil, st.Stopped = false, s.now(), time.Time{}, rep.Stopped
	if err != nil {
		st.Error = err.Error()
	}
	s.rebal.cancel = nil
	s.rebal.mu.Unlock()
	return rep, err
}

// takeRebalance waits for the right to run: a manual run cancels an
// automatic one and waits for it to stop.
func (s *Store) takeRebalance(auto bool) error {
	r := &s.rebal
	if auto {
		if !r.run.TryLock() {
			return ErrRebalanceRunning
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.waiting {
			r.run.Unlock()
			return ErrRebalanceRunning
		}
		return nil
	}
	r.mu.Lock()
	if r.state.Running && !r.state.Auto {
		r.mu.Unlock()
		return ErrRebalanceRunning
	}
	r.waiting = true
	if r.cancel != nil {
		r.cancel()
	}
	r.mu.Unlock()
	r.run.Lock()
	r.mu.Lock()
	r.waiting = false
	r.mu.Unlock()
	return nil
}

func (s *Store) rebalanceMoved(n int64) {
	s.rebal.mu.Lock()
	s.rebal.state.Moved += n
	s.rebal.mu.Unlock()
}

// AutoRebalance runs automatic rebalancing when it would add enough room
// for the main profile's data: RebalanceMinGain, or 1% of the room the pool
// has if that is more. The daemon calls it every hour, and when
// AutoRebalanceChecks asks.
func (s *Store) AutoRebalance(ctx context.Context) error {
	bal, err := s.Balance(ctx)
	if err != nil {
		return err
	}
	room := bal.room()
	if room < 0 || bal.Gain(true) < max(s.minGain, room/100) {
		return nil
	}
	_, err = s.Rebalance(ctx, RebalanceOptions{Auto: true})
	if errors.Is(err, ErrRebalanceRunning) {
		return nil
	}
	return err
}

// targets returns the shard bytes each backend taking part should hold.
func (s *Store) targets(stripe int64, auto bool) map[string]int64 {
	var bs []BalanceBackend
	s.capMu.Lock()
	for _, b := range s.backends {
		name := b.Name()
		bb := BalanceBackend{Name: name, Stored: s.cap.used[name], Draining: s.cap.draining[name], Capacity: -1}
		if avail := s.availableLocked(name); avail != unlimited {
			bb.Capacity = bb.Stored + avail
		}
		bs = append(bs, bb)
	}
	s.capMu.Unlock()
	in := func(b BalanceBackend) bool { return !b.Draining && (!auto || s.autoRebalance(b.Name)) }
	t := level(bs, stripe, in)
	out := map[string]int64{}
	for i, b := range bs {
		if in(b) {
			out[b.Name] = t[i]
		}
	}
	return out
}

func (s *Store) usedOf(name string) int64 {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	return s.cap.used[name]
}

func (s *Store) rebalance(ctx context.Context, opts RebalanceOptions, sum Summary) (RebalanceReport, error) {
	var rep RebalanceReport
	stripe := s.stripeCap(sum)
	// A backend is worth moving from or to while it is over or under its
	// target by half a shard of the size it holds on average.
	half := map[string]int64{}
	for name, u := range sum.Backends {
		if u.Shards > 0 {
			half[name] = u.Bytes / u.Shards / 2
		}
	}
	cursors := map[string]blockstore.BlockID{}
	// tried holds the sources whose every shard was tried, with the
	// backends under their target then (underTarget): once those change --
	// a move left another backend short -- a source is worth trying again.
	tried := map[string]string{}
	// relaxed: nothing over its target could move, so a backend within
	// half a shard of its target may give one up, and one less than half a
	// shard under it may take one.
	relaxed := false
	for {
		if err := ctx.Err(); err != nil {
			rep.Stopped = StoppedCanceled
			return rep, err
		}
		if opts.MaxBytes > 0 && rep.BytesMoved >= opts.MaxBytes {
			rep.Stopped = StoppedMaxBytes
			return rep, nil
		}
		target := s.targets(stripe, opts.Auto)
		under := s.underTarget(target)
		src, spent, left := s.rebalanceSource(target, half, tried, under, relaxed, opts.Auto)
		var dsts []string
		if src != "" {
			var full bool
			if dsts, full = s.rebalanceTargets(target, src, max(half[src]*2, 1), opts.Auto); len(dsts) == 0 {
				src, spent = "", spent || full
			}
		}
		if src == "" {
			switch {
			case spent && opts.WaitForLimits:
				if err := s.waitForNextDay(ctx); err != nil {
					rep.Stopped = StoppedCanceled
					return rep, err
				}
				cursors, tried, relaxed = map[string]blockstore.BlockID{}, map[string]string{}, false
				continue
			case spent:
				rep.Stopped = StoppedLimits
			case !relaxed && under != "":
				cursors, tried, relaxed = map[string]blockstore.BlockID{}, map[string]string{}, true
				continue
			case left && !s.withinAShard(target, half):
				rep.Stopped = StoppedStuck
			default:
				rep.Stopped = StoppedBalanced
			}
			return rep, nil
		}

		ids, err := s.placements.ListByBackend(ctx, src, cursors[src], 64)
		if err != nil {
			return rep, err
		}
		if len(ids) == 0 {
			tried[src] = under
			delete(cursors, src) // tried again, it starts from the first
			continue
		}
		for _, id := range ids {
			cursors[src] = id
			srcDone, dstDone := false, false
			pick := func(p Placement, idx int) []backend.Backend {
				x := p.ShardSize
				if s.budget(src, false, opts.Auto) < x {
					srcDone = true
					return nil
				}
				over := s.usedOf(src) - target[src]
				if over < x/2 && !relaxed || over <= -x/2 {
					srcDone = true
					return nil
				}
				prof := s.profileOf(p)
				used := s.usedDomains(prof, p, idx)
				var out []backend.Backend
				fits := 0
				for _, d := range dsts {
					short := target[d] - s.usedOf(d)
					if short < x/2 && !relaxed || over+short <= x || s.budget(d, true, opts.Auto) < x || s.available(d) < x {
						continue
					}
					fits++
					if b := s.byName[d]; !used[prof.domainKey(b.Domain())] {
						out = append(out, b)
					}
				}
				dstDone = fits == 0
				return out
			}
			to, size, err := s.moveShard(ctx, id, src, false, pick)
			if ctx.Err() != nil {
				rep.Stopped = StoppedCanceled
				return rep, ctx.Err()
			}
			switch {
			case err == nil && to != "":
				rep.Moved++
				rep.BytesMoved += size
				s.rebalanceMoved(size)
				relaxed = false
			case err != nil && !srcDone && !dstDone && !errors.Is(err, blockstore.ErrNoSpace):
				rep.Skipped++
			}
			if srcDone || dstDone || opts.MaxBytes > 0 && rep.BytesMoved >= opts.MaxBytes {
				break
			}
		}
	}
}

// rebalanceSource picks the backend furthest over its target -- by half a
// shard or more, or relaxed, less than half a shard under it -- that may
// still narrow the spread: what it holds over its target, or lacks, and
// what the backend furthest under its target lacks come to more than one
// of its shards. It must have shards to try and download budget. spent
// reports whether one was left out for lack of budget, left whether any
// was left out at all.
func (s *Store) rebalanceSource(target map[string]int64, half map[string]int64, tried map[string]string, under string, relaxed, auto bool) (src string, spent, left bool) {
	names := make([]string, 0, len(target))
	var short int64 // the most any backend lacks
	for name, t := range target {
		names = append(names, name)
		short = max(short, t-s.usedOf(name))
	}
	sort.Strings(names) // ties go to the first by name
	found := false
	var best int64
	for _, name := range names {
		used := s.usedOf(name)
		over, shard := used-target[name], max(half[name]*2, 1)
		if used == 0 || over+short <= shard || over < half[name] && !relaxed || over <= -half[name] {
			continue
		}
		was, ok := tried[name]
		switch {
		case ok && was == under:
			left = true
		case s.budget(name, false, auto) < shard:
			left, spent = true, true
		case !found || over > best:
			src, best, found = name, over, true
		}
	}
	return src, spent, left
}

// withinAShard reports whether every backend is within a shard of its
// target: as near as whole shards, and the blocks each one holds, allow.
func (s *Store) withinAShard(target map[string]int64, half map[string]int64) bool {
	var shard int64
	for _, h := range half {
		shard = max(shard, 2*h)
	}
	for name, t := range target {
		if d := s.usedOf(name) - t; d > shard || -d > shard {
			return false
		}
	}
	return true
}

// underTarget names the backends under their target, for telling whether
// that changed.
func (s *Store) underTarget(target map[string]int64) string {
	var names []string
	for name, t := range target {
		if t > s.usedOf(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// rebalanceTargets lists the backends under their target that may take a
// shard of about shard bytes now, furthest under first; full reports
// whether one under its target was left out for lack of budget for one, or
// a rest.
func (s *Store) rebalanceTargets(target map[string]int64, src string, shard int64, auto bool) (dsts []string, full bool) {
	under := map[string]int64{}
	for name, t := range target {
		u := t - s.usedOf(name)
		if name == src || u <= 0 {
			continue
		}
		if _, resting := s.uploadRest(name); resting || s.budget(name, true, auto) < shard {
			full = true
			continue
		}
		under[name] = u
		dsts = append(dsts, name)
	}
	sort.Slice(dsts, func(i, j int) bool {
		if under[dsts[i]] != under[dsts[j]] {
			return under[dsts[i]] > under[dsts[j]]
		}
		return dsts[i] < dsts[j]
	})
	return dsts, full
}

// waitForNextDay pauses the run until the next UTC day, when the daily
// budgets are new, or until a backend's limits or automatic rebalancing
// change.
func (s *Store) waitForNextDay(ctx context.Context) error {
	until := nextUTCDay(s.now())
	wake := make(chan struct{})
	s.rebal.mu.Lock()
	s.rebal.state.PausedUntil = until
	s.rebal.wake = wake
	s.rebal.mu.Unlock()
	defer func() {
		s.rebal.mu.Lock()
		s.rebal.state.PausedUntil = time.Time{}
		s.rebal.mu.Unlock()
	}()
	t := time.NewTimer(until.Sub(s.now()) + time.Second)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
	case <-wake:
	}
	return nil
}
