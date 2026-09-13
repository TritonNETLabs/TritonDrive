package backend

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

// RetryPolicy controls WithRetry.
type RetryPolicy struct {
	// Attempts is the total number of tries, including the first. 1 disables
	// retrying. Default 4.
	Attempts int

	// Base is the delay before the first retry; each further retry doubles
	// it, up to Max. Defaults 200ms and 10s. The actual delay is drawn
	// uniformly from [delay/2, delay] so that many clients do not retry in
	// lockstep. A provider's retry-after hint, when longer, wins.
	Base, Max time.Duration

	// Sleep waits for d or until ctx is done. Tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
}

// DefaultRetryPolicy is used when a policy is left at its zero value.
var DefaultRetryPolicy = RetryPolicy{Attempts: 4, Base: 200 * time.Millisecond, Max: 10 * time.Second}

func (p RetryPolicy) normalised() RetryPolicy {
	if p.Attempts == 0 {
		p.Attempts = DefaultRetryPolicy.Attempts
	}
	if p.Base == 0 {
		p.Base = DefaultRetryPolicy.Base
	}
	if p.Max == 0 {
		p.Max = DefaultRetryPolicy.Max
	}
	if p.Sleep == nil {
		p.Sleep = sleepCtx
	}
	return p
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

// delay is the wait before retry number n (1-based).
func (p RetryPolicy) delay(n int, err error) time.Duration {
	d := p.Base
	for i := 1; i < n && d < p.Max; i++ {
		d *= 2
	}
	d = min(d, p.Max)
	d = d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
	var hint RetryAfterError
	if errors.As(err, &hint) && hint.RetryAfter() > d {
		d = hint.RetryAfter()
	}
	return d
}

// WithRetry wraps b so that transient failures -- ErrUnavailable and
// ErrThrottled -- are retried with exponential backoff and jitter before the
// caller sees them. Permanent errors (not found, invalid range, capacity) are
// returned at once, and so is ErrNoAnswer: a provider that stopped answering
// is left to the caller, which goes to other accounts (ADR-0041). List is
// retried only if it failed before delivering any object, so the callback
// never sees an object twice.
//
// The wrapper forwards UsageReporter when b implements it.
func WithRetry(b Backend, p RetryPolicy) Backend {
	return &retrying{Backend: b, policy: p.normalised()}
}

type retrying struct {
	Backend
	policy RetryPolicy
}

// Unwrap returns the wrapped backend.
func (r *retrying) Unwrap() Backend { return r.Backend }

func (r *retrying) do(ctx context.Context, op func() error) error {
	var err error
	for attempt := 1; ; attempt++ {
		if err = op(); err == nil || !IsTransient(err) || errors.Is(err, ErrNoAnswer) || attempt >= r.policy.Attempts {
			return err
		}
		if serr := r.policy.Sleep(ctx, r.policy.delay(attempt, err)); serr != nil {
			return errors.Join(err, serr)
		}
	}
}

func (r *retrying) Put(ctx context.Context, id ObjectID, data []byte) error {
	return r.do(ctx, func() error { return r.Backend.Put(ctx, id, data) })
}

func (r *retrying) Get(ctx context.Context, id ObjectID, offset, length int64) ([]byte, error) {
	var out []byte
	err := r.do(ctx, func() error {
		var err error
		out, err = r.Backend.Get(ctx, id, offset, length)
		return err
	})
	return out, err
}

func (r *retrying) Delete(ctx context.Context, id ObjectID) error {
	return r.do(ctx, func() error { return r.Backend.Delete(ctx, id) })
}

func (r *retrying) Stat(ctx context.Context, id ObjectID) (ObjectInfo, error) {
	var out ObjectInfo
	err := r.do(ctx, func() error {
		var err error
		out, err = r.Backend.Stat(ctx, id)
		return err
	})
	return out, err
}

func (r *retrying) List(ctx context.Context, prefix string, fn func(ObjectInfo) error) error {
	delivered := false
	var fnErr error
	err := r.do(ctx, func() error {
		err := r.Backend.List(ctx, prefix, func(info ObjectInfo) error {
			delivered = true
			if err := fn(info); err != nil {
				fnErr = err
				return err
			}
			return nil
		})
		if err != nil && (delivered || fnErr != nil) {
			// Never replay objects the callback has seen; surface the error.
			return permanent{err}
		}
		return err
	})
	var p permanent
	if errors.As(err, &p) {
		return p.err
	}
	return err
}

// permanent stops the retry loop without changing the error the caller sees.
type permanent struct{ err error }

func (p permanent) Error() string { return p.err.Error() }

func (r *retrying) Usage(ctx context.Context) (Usage, error) {
	ur, ok := r.Backend.(UsageReporter)
	if !ok {
		return Usage{}, ErrNotSupported
	}
	var out Usage
	err := r.do(ctx, func() error {
		var err error
		out, err = ur.Usage(ctx)
		return err
	})
	return out, err
}
