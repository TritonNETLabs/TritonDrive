package backend_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/backendtest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
)

var ctx = context.Background()

// noSleep records the delays it was asked for instead of sleeping.
type noSleep struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (n *noSleep) sleep(ctx context.Context, d time.Duration) error {
	n.mu.Lock()
	n.delays = append(n.delays, d)
	n.mu.Unlock()
	return ctx.Err()
}

func retryOver(m *memory.Backend, attempts int) (backend.Backend, *noSleep) {
	ns := &noSleep{}
	return backend.WithRetry(m, backend.RetryPolicy{
		Attempts: attempts, Base: 100 * time.Millisecond, Max: time.Second, Sleep: ns.sleep,
	}), ns
}

func TestRetryWrapperPassesContract(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		b, _ := retryOver(memory.New("m", "d"), 3)
		return b
	})
}

func TestRetryRecoversFromTransientErrors(t *testing.T) {
	m := memory.New("m", "d")
	b, ns := retryOver(m, 4)
	m.FailNext(memory.OpPut, 2, nil)
	m.FailNext(memory.OpGet, 3, backend.ErrThrottled)
	if err := b.Put(ctx, "a", []byte("x")); err != nil {
		t.Fatalf("Put after 2 transient failures: %v", err)
	}
	if got, err := b.Get(ctx, "a", 0, -1); err != nil || string(got) != "x" {
		t.Fatalf("Get after 3 throttles: %q, %v", got, err)
	}
	if m.Calls(memory.OpPut) != 3 || m.Calls(memory.OpGet) != 4 {
		t.Fatalf("calls put=%d get=%d, want 3 and 4", m.Calls(memory.OpPut), m.Calls(memory.OpGet))
	}
	if len(ns.delays) != 5 {
		t.Fatalf("%d backoff waits, want 5", len(ns.delays))
	}
}

func TestRetryGivesUpAfterAttempts(t *testing.T) {
	m := memory.New("m", "d")
	b, _ := retryOver(m, 3)
	m.SetOffline(true)
	if err := b.Put(ctx, "a", []byte("x")); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("Put: %v", err)
	}
	if m.Calls(memory.OpPut) != 3 {
		t.Fatalf("%d attempts, want 3", m.Calls(memory.OpPut))
	}
}

// TestRetryLeavesNoAnswerToTheCaller (ADR-0041): a request that moved
// nothing for its idle time is not tried again: the redundancy layer goes
// to other accounts. It still counts as unavailable.
func TestRetryLeavesNoAnswerToTheCaller(t *testing.T) {
	m := memory.New("m", "d")
	b, ns := retryOver(m, 4)
	m.FailNext(memory.OpPut, 10, fmt.Errorf("m put: %w for 20s", backend.ErrNoAnswer))
	err := b.Put(ctx, "a", []byte("x"))
	if !errors.Is(err, backend.ErrNoAnswer) || !errors.Is(err, backend.ErrUnavailable) || !backend.IsTransient(err) {
		t.Fatalf("Put: %v; want no answer, a kind of unavailable", err)
	}
	if n := m.Calls(memory.OpPut); n != 1 || len(ns.delays) != 0 {
		t.Fatalf("%d attempts, %d waits; want 1, none", n, len(ns.delays))
	}
}

func TestRetryDoesNotRetryPermanentErrors(t *testing.T) {
	m := memory.New("m", "d", memory.WithCapacity(1))
	b, ns := retryOver(m, 5)
	if _, err := b.Get(ctx, "missing", 0, -1); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Get: %v", err)
	}
	if err := b.Put(ctx, "big", []byte("xx")); !errors.Is(err, backend.ErrCapacity) {
		t.Fatalf("Put: %v", err)
	}
	if len(ns.delays) != 0 || m.Calls(memory.OpGet) != 1 || m.Calls(memory.OpPut) != 1 {
		t.Fatalf("permanent errors were retried (%d waits)", len(ns.delays))
	}
}

func TestRetryBackoffGrowsAndIsCapped(t *testing.T) {
	m := memory.New("m", "d")
	b, ns := retryOver(m, 7)
	m.SetOffline(true)
	b.Stat(ctx, "a")
	if len(ns.delays) != 6 {
		t.Fatalf("%d waits", len(ns.delays))
	}
	// Nominal delays 100,200,400,800,1000,1000 ms, each jittered to [d/2, d].
	nominal := []time.Duration{100, 200, 400, 800, 1000, 1000}
	for i, d := range ns.delays {
		hi := nominal[i] * time.Millisecond
		if d < hi/2 || d > hi {
			t.Fatalf("wait %d = %v, want within [%v, %v]", i, d, hi/2, hi)
		}
	}
}

type slowDown struct{ after time.Duration }

func (e slowDown) Error() string             { return fmt.Sprintf("slow down for %v", e.after) }
func (e slowDown) Unwrap() error             { return backend.ErrThrottled }
func (e slowDown) RetryAfter() time.Duration { return e.after }

func TestRetryHonoursRetryAfterHint(t *testing.T) {
	m := memory.New("m", "d")
	b, ns := retryOver(m, 2)
	m.FailNext(memory.OpGet, 1, slowDown{after: 7 * time.Second})
	b.Put(ctx, "a", []byte("x"))
	if _, err := b.Get(ctx, "a", 0, -1); err != nil {
		t.Fatal(err)
	}
	if len(ns.delays) != 1 || ns.delays[0] != 7*time.Second {
		t.Fatalf("waits %v, want the provider's 7s hint", ns.delays)
	}
}

func TestRetryStopsWhenContextEnds(t *testing.T) {
	m := memory.New("m", "d")
	m.SetOffline(true)
	b := backend.WithRetry(m, backend.RetryPolicy{Attempts: 100, Base: time.Hour, Max: time.Hour})
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := b.Put(cctx, "a", []byte("x"))
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("Put: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("retry ignored the deadline")
	}
}

func TestRetryListNeverReplaysObjects(t *testing.T) {
	m := memory.New("m", "d")
	b, _ := retryOver(m, 5)
	m.Put(ctx, "a", []byte("1"))
	m.Put(ctx, "b", []byte("2"))

	// Fails before delivering anything: retried.
	m.FailNext(memory.OpList, 2, nil)
	seen := 0
	if err := b.List(ctx, "", func(backend.ObjectInfo) error { seen++; return nil }); err != nil || seen != 2 {
		t.Fatalf("List after transient failures: seen=%d err=%v", seen, err)
	}

	// The callback's own error is returned once, not retried.
	cbErr := fmt.Errorf("callback: %w", backend.ErrUnavailable)
	calls := 0
	err := b.List(ctx, "", func(backend.ObjectInfo) error { calls++; return cbErr })
	if !errors.Is(err, cbErr) || calls != 1 {
		t.Fatalf("List with failing callback: calls=%d err=%v", calls, err)
	}
}

func TestRetryForwardsUsage(t *testing.T) {
	m := memory.New("m", "d", memory.WithCapacity(500))
	b, _ := retryOver(m, 3)
	m.FailNext(memory.OpUsage, 1, nil)
	u, ok, err := backend.UsageOf(ctx, b)
	if err != nil || !ok || u.Total != 500 {
		t.Fatalf("UsageOf through retry = %+v %v %v", u, ok, err)
	}

	// A wrapped driver without usage support reports "not supported".
	plain := backend.WithRetry(noUsage{m}, backend.RetryPolicy{})
	if _, ok, err := backend.UsageOf(ctx, plain); ok || err != nil {
		t.Fatalf("UsageOf of a driver without support: ok=%v err=%v", ok, err)
	}
}

// noUsage hides the memory backend's UsageReporter.
type noUsage struct{ backend.Backend }
