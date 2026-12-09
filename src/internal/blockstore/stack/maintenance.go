package stack

import (
	"context"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// MaintenanceOptions schedules the pool's background work (R13). A zero
// interval takes the default; a negative one disables the task.
type MaintenanceOptions struct {
	UsageRefresh time.Duration // default 5m
	Snapshot     time.Duration // default 15m
	Drain        time.Duration // default 1m; only acts on draining backends
	LightScrub   time.Duration // default 24h
	DeepScrub    time.Duration // default 30 days
	Sweep        time.Duration // default 24h
	SweepGrace   time.Duration // default 1h

	// Packs of small blocks (ADR-0022): how often sparse packs are
	// compacted and retired ones purged, and how long a retired pack is
	// kept. The grace must exceed the snapshot interval several times over,
	// so the newest snapshot never names a deleted pack (ADR-0013). Former
	// shards, a migrated block's old ones, wait the same grace (ADR-0052).
	Compact   time.Duration // default 1h
	PackGrace time.Duration // default 1h

	// Automatic rebalancing, and repairing what was written while a
	// backend rested for its daily limits (ADR-0037). Automatic
	// rebalancing also runs as soon as an account is ticked for it or its
	// daily limits change.
	Rebalance  time.Duration // default 1h
	WakeRested time.Duration // default 1m

	// Scrub carries the rate limits and parallelism for scheduled scrubs;
	// its Mode is set per task, and scrubs always resume where an earlier
	// interrupted one stopped.
	Scrub redundancy.ScrubOptions

	// Attachments, if set, is called before each scheduled snapshot to
	// capture Layer 3's metadata. It returns files to include and a cleanup
	// to run afterwards.
	Attachments func(ctx context.Context) (files map[string]string, cleanup func(), err error)

	// OnError, if set, is told about every failed task run.
	OnError func(task string, err error)
	// OnRun, if set, is told about every task run: err is nil for one that
	// succeeded. Runs cut short by ctx are not told.
	OnRun func(task string, err error)
}

func pick(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// RunMaintenance runs the repair worker and every scheduled task until ctx
// is done, then returns ctx.Err(). Each task runs at most once at a time.
func (s *Stack) RunMaintenance(ctx context.Context, opts MaintenanceOptions) error {
	report := func(task string, err error) {
		if ctx.Err() != nil {
			return
		}
		if err != nil && opts.OnError != nil {
			opts.OnError(task, err)
		}
		if opts.OnRun != nil {
			opts.OnRun(task, err)
		}
	}
	tasks := []struct {
		name  string
		every time.Duration
		run   func(context.Context) error
	}{
		{"usage-refresh", pick(opts.UsageRefresh, 5*time.Minute), s.Redundancy.RefreshUsage},
		{"snapshot", pick(opts.Snapshot, 15*time.Minute), func(ctx context.Context) error {
			// The attachments may name blocks waiting after a sync; none
			// may be held back before Snapshot uploads them (ADR-0035).
			release := s.HoldCancels()
			defer release()
			var files map[string]string
			if opts.Attachments != nil {
				var cleanup func()
				var err error
				if files, cleanup, err = opts.Attachments(ctx); err != nil {
					return err
				}
				if cleanup != nil {
					defer cleanup()
				}
			}
			_, err := s.Snapshot(ctx, files)
			return err
		}},
		{"drain", pick(opts.Drain, time.Minute), s.drainAll},
		{"rebalance", pick(opts.Rebalance, time.Hour), s.Redundancy.AutoRebalance},
		{"wake-rested", pick(opts.WakeRested, time.Minute), s.Redundancy.WakeRested},
		{"light-scrub", pick(opts.LightScrub, 24*time.Hour), func(ctx context.Context) error {
			o := opts.Scrub
			o.Mode, o.Resume = redundancy.ScrubLight, true
			_, err := s.Redundancy.Scrub(ctx, o)
			return err
		}},
		{"deep-scrub", pick(opts.DeepScrub, 30*24*time.Hour), func(ctx context.Context) error {
			o := opts.Scrub
			o.Mode, o.Resume = redundancy.ScrubDeep, true
			_, err := s.Redundancy.Scrub(ctx, o)
			return err
		}},
		{"sweep", pick(opts.Sweep, 24*time.Hour), func(ctx context.Context) error {
			_, err := s.Redundancy.Sweep(ctx, pick(opts.SweepGrace, time.Hour))
			return err
		}},
		{"compact", pick(opts.Compact, time.Hour), func(ctx context.Context) error {
			if _, err := s.Redundancy.Compact(ctx, redundancy.CompactOptions{}); err != nil {
				return err
			}
			if _, err := s.Redundancy.PurgeRetired(ctx, pick(opts.PackGrace, time.Hour)); err != nil {
				return err
			}
			_, err := s.Redundancy.PurgeFormer(ctx, pick(opts.PackGrace, time.Hour))
			return err
		}},
	}

	// Tasks that also run when asked, before their time.
	asked := map[string]<-chan struct{}{
		"rebalance": s.Redundancy.AutoRebalanceChecks(), // an account ticked for it
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.Redundancy.RunRepairWorker(ctx)
	}()
	for _, t := range tasks {
		if t.every < 0 {
			continue
		}
		wg.Add(1)
		go func(name string, every time.Duration, run func(context.Context) error, asked <-chan struct{}) {
			defer wg.Done()
			ticker := time.NewTicker(every)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				case <-asked: // nil, never, for most
				}
				report(name, run(ctx))
			}
		}(t.name, t.every, t.run, asked[t.name])
	}
	wg.Wait()
	return ctx.Err()
}

// drainAll drains every backend marked draining.
func (s *Stack) drainAll(ctx context.Context) error {
	for _, b := range s.Backends {
		if s.Redundancy.Draining(b.Name()) {
			if _, err := s.Redundancy.Drain(ctx, b.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}
