package observability

import (
	"context"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Backend wraps a cloud account's driver so every request is measured:
// Prometheus counters and histograms, and the account's speed tracker.
// Wrap it inside the retry wrapper, so each attempt -- throttled ones too --
// is seen.
func (m *Metrics) Backend(b backend.Backend, provider string) backend.Backend {
	return &measured{Backend: b, m: m, name: b.Name(), provider: provider}
}

type measured struct {
	backend.Backend
	m              *Metrics
	name, provider string
}

// Unwrap returns the wrapped backend.
func (b *measured) Unwrap() backend.Backend { return b.Backend }

func (b *measured) observe(ctx context.Context, op string, bytes int64, start time.Time, err error) {
	d := time.Since(start)
	out := Outcome(err)
	b.m.backendRequests.WithLabelValues(b.name, b.provider, op, out).Inc()
	if out == Canceled {
		return
	}
	if out == Throttled && op == "put" {
		b.m.refusals.Add(1)
	}
	b.m.backendSeconds.WithLabelValues(b.name, op).Observe(d.Seconds())
	if bytes > 0 && out == OK {
		dir := "down"
		if op == "put" {
			dir = "up"
		}
		b.m.backendBytes.WithLabelValues(b.name, dir).Add(float64(bytes))
	}
	b.m.Accounts.Observe(b.name, op, bytes, d, out)
	b.m.Daily.Observe(b.name, op, bytes, d, out, backend.IsUpkeep(ctx))
}

func (b *measured) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	start := time.Now()
	err := b.Backend.Put(ctx, id, data)
	b.observe(ctx, "put", int64(len(data)), start, err)
	return err
}

func (b *measured) Get(ctx context.Context, id backend.ObjectID, offset, length int64) ([]byte, error) {
	start := time.Now()
	data, err := b.Backend.Get(ctx, id, offset, length)
	b.observe(ctx, "get", int64(len(data)), start, err)
	return data, err
}

func (b *measured) Delete(ctx context.Context, id backend.ObjectID) error {
	start := time.Now()
	err := b.Backend.Delete(ctx, id)
	b.observe(ctx, "delete", 0, start, err)
	return err
}

func (b *measured) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	start := time.Now()
	info, err := b.Backend.Stat(ctx, id)
	b.observe(ctx, "stat", 0, start, err)
	return info, err
}

func (b *measured) List(ctx context.Context, prefix string, fn func(backend.ObjectInfo) error) error {
	start := time.Now()
	err := b.Backend.List(ctx, prefix, fn)
	b.observe(ctx, "list", 0, start, err)
	return err
}

// Usage passes usage reports through, keeping them optional.
func (b *measured) Usage(ctx context.Context) (backend.Usage, error) {
	r, ok := b.Backend.(backend.UsageReporter)
	if !ok {
		return backend.Usage{}, backend.ErrNotSupported
	}
	return r.Usage(ctx)
}
