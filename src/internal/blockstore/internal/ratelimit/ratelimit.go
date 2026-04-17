// Package ratelimit is a token bucket for pacing background work -- scrubs,
// rebalancing -- against cloud request quotas and egress budgets.
package ratelimit

import (
	"context"
	"sync"
	"time"
)

// Limiter admits rate units per second, with bursts of up to burst units. A
// nil *Limiter admits everything at once.
type Limiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
}

// New returns a limiter, or nil -- unlimited -- when rate is not positive.
// burst defaults to one second's worth.
func New(rate, burst float64) *Limiter {
	if rate <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = rate
	}
	return &Limiter{rate: rate, burst: burst, tokens: burst, now: time.Now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wait blocks until n units are admitted or ctx is done. A request larger
// than the burst is admitted by running the bucket into debt, so it waits in
// proportion to its size instead of forever.
func (l *Limiter) Wait(ctx context.Context, n float64) error {
	if l == nil {
		return ctx.Err()
	}
	l.mu.Lock()
	now := l.now()
	if !l.last.IsZero() {
		l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
	l.tokens -= n
	deficit := -l.tokens
	l.mu.Unlock()
	if deficit <= 0 {
		return ctx.Err()
	}
	return l.sleep(ctx, time.Duration(deficit/l.rate*float64(time.Second)))
}
