package redundancy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Daily limits, resting backends and rebalancing budgets (ADR-0037).
//
// Providers cap how much an account may move in a day -- Google Drive takes
// 750 GiB of uploads -- and refuse what goes over with what looks like rate
// limiting. Layer 1 counts what it moved itself (Traffic), and:
//
//   - a backend that moved its daily upload limit today rests until the
//     next UTC day: placement leaves it out, so writes do not wait on its
//     refusals. A block whose stripe has no other failure domain to go to
//     is not stored: the write fails rather than store it with less
//     protection (ADR-0065);
//   - a backend that keeps refusing uploads for rate rests the same way,
//     for 30 seconds after the first refusal, doubling with each refusal in
//     a row up to an hour: uploads the account's owner made elsewhere count
//     against the provider's limit too, unseen. A write with nowhere else
//     to go waits for the first such rest to end, within writeRateBudget;
//   - a backend that moved its daily download limit today is read last;
//   - rebalancing spends at most a share of each limit, and stops for the
//     day when a share is spent.

// Limits are a backend's daily transfer limits in bytes per UTC day; 0 is
// none.
type Limits struct {
	Upload, Download int64
}

// Traffic reports how much each backend moved today (UTC): every byte up
// and down, and the part of each that was upkeep (backend.WithUpkeep).
type Traffic interface {
	TodayBytes(name string) (up, down, upkeepUp, upkeepDown int64)
}

// DefaultReserve is the daemon's Options.Reserve: the larger of 1 GiB and
// 2% of an account stays free for its owner's own files.
func DefaultReserve(total int64) int64 {
	if total <= 0 {
		return 0
	}
	return max(1<<30, total/50)
}

// Shares of a backend's daily limits rebalancing may use. A manual run
// stops when the day's traffic reaches 90% of a limit, keeping the rest for
// files; automatic rebalancing also stops once upkeep reaches 25%.
const (
	manualShare = 0.90
	autoShare   = 0.25
)

// A backend that refuses an upload for rate, after the retries, takes no
// new shards for refuseBase, doubling with each refusal in a row up to
// refuseMax; an accepted upload ends it.
const (
	refuseBase = 30 * time.Second
	refuseMax  = time.Hour
)

// writeRateBudget is how long after its start a write may wait for a
// backend that refused its shard for rate to take shards again, when no
// other failure domain can (ADR-0065). It covers the rest one refusal
// starts, refuseBase, and the retries before it, so a client waits at most
// about that long; a longer rest -- a second refusal in a row, a daily
// limit -- fails the write instead.
const writeRateBudget = 45 * time.Second

// Why a backend rests.
const (
	// RestDailyLimit: it moved its daily upload limit today.
	RestDailyLimit = "daily-limit"
	// RestRefusing: it refused uploads for rate.
	RestRefusing = "refusing"
)

// Rest is why a backend takes no new shards for now, and until when.
type Rest struct {
	Until  time.Time
	Reason string
}

type restState struct {
	limits       map[string]Limits
	auto         map[string]bool
	refusals     map[string]int
	refusedUntil map[string]time.Time
	resting      map[string]bool // resting for uploads at the last WakeRested
}

func newRestState() restState {
	return restState{limits: map[string]Limits{}, auto: map[string]bool{}, refusals: map[string]int{},
		refusedUntil: map[string]time.Time{}, resting: map[string]bool{}}
}

// nextUTCDay is the start of the UTC day after t's.
func nextUTCDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
}

func (s *Store) today(name string) (up, down, upkeepUp, upkeepDown int64) {
	if s.traffic == nil {
		return 0, 0, 0, 0
	}
	return s.traffic.TodayBytes(name)
}

func (s *Store) limitsOf(name string) Limits {
	s.restMu.Lock()
	defer s.restMu.Unlock()
	return s.rest.limits[name]
}

// uploadRest reports whether name takes no new shards for now, and why.
func (s *Store) uploadRest(name string) (Rest, bool) {
	now := s.now()
	s.restMu.Lock()
	lim, until := s.rest.limits[name], s.rest.refusedUntil[name]
	s.restMu.Unlock()
	if lim.Upload > 0 {
		if up, _, _, _ := s.today(name); up >= lim.Upload {
			return Rest{Until: nextUTCDay(now), Reason: RestDailyLimit}, true
		}
	}
	if now.Before(until) {
		return Rest{Until: until, Reason: RestRefusing}, true
	}
	return Rest{}, false
}

// downloadResting reports whether name moved its daily download limit
// today, so its shards are read last.
func (s *Store) downloadResting(name string) bool {
	lim := s.limitsOf(name)
	if lim.Download <= 0 {
		return false
	}
	_, down, _, _ := s.today(name)
	return down >= lim.Download
}

// uploaded records how an upload of a shard to name went: for its health,
// and to rest it while it refuses uploads.
func (s *Store) uploaded(name string, err error) {
	s.health.observe(name, err)
	s.restMu.Lock()
	defer s.restMu.Unlock()
	switch {
	case err == nil:
		delete(s.rest.refusals, name)
		delete(s.rest.refusedUntil, name)
	case errors.Is(err, backend.ErrThrottled):
		n := s.rest.refusals[name] + 1
		s.rest.refusals[name] = n
		s.rest.refusedUntil[name] = s.now().Add(min(refuseBase<<min(n-1, 8), refuseMax))
	}
}

// budget is how many more bytes rebalancing may move today from (up
// false) or to (up true) backend name; unlimited without a limit.
func (s *Store) budget(name string, up, auto bool) int64 {
	lim := s.limitsOf(name)
	limit := lim.Download
	if up {
		limit = lim.Upload
	}
	if limit <= 0 {
		return unlimited
	}
	u, d, ku, kd := s.today(name)
	used, upkeep := d, kd
	if up {
		used, upkeep = u, ku
	}
	left := int64(float64(limit)*manualShare) - used
	if auto {
		left = min(left, int64(float64(limit)*autoShare)-upkeep)
	}
	return max(left, 0)
}

// SetLimits changes a backend's daily limits.
func (s *Store) SetLimits(name string, l Limits) error {
	if _, ok := s.byName[name]; !ok {
		return fmt.Errorf("redundancy: no backend %q", name)
	}
	if l.Upload < 0 || l.Download < 0 {
		return fmt.Errorf("redundancy: negative daily limit for backend %q", name)
	}
	s.restMu.Lock()
	changed := s.rest.limits[name] != l
	s.rest.limits[name] = l
	s.restMu.Unlock()
	if changed {
		s.wakeRebalance()
		s.askAutoRebalance()
	}
	return nil
}

// SetAutoRebalance lets automatic rebalancing move data to and from a
// backend, or stops it.
func (s *Store) SetAutoRebalance(name string, on bool) error {
	if _, ok := s.byName[name]; !ok {
		return fmt.Errorf("redundancy: no backend %q", name)
	}
	s.restMu.Lock()
	ticked := on && !s.rest.auto[name]
	if on {
		s.rest.auto[name] = true
	} else {
		delete(s.rest.auto, name)
	}
	s.restMu.Unlock()
	s.wakeRebalance()
	if ticked {
		s.askAutoRebalance()
	}
	return nil
}

func (s *Store) autoRebalance(name string) bool {
	s.restMu.Lock()
	defer s.restMu.Unlock()
	return s.rest.auto[name]
}

// WakeRested queues the pool's degraded blocks for repair when a backend
// that rested takes shards again: repairs leave a resting backend out, so a
// block that lost a shard meanwhile, with nowhere else to rebuild it, may
// wait for it. The daemon calls it every minute.
func (s *Store) WakeRested(ctx context.Context) error {
	woke := false
	for _, b := range s.backends {
		_, resting := s.uploadRest(b.Name())
		s.restMu.Lock()
		if s.rest.resting[b.Name()] && !resting {
			woke = true
		}
		s.rest.resting[b.Name()] = resting
		s.restMu.Unlock()
	}
	if !woke {
		return nil
	}
	return s.queueDegraded(backend.WithUpkeep(ctx))
}
