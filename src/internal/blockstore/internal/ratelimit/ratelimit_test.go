package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"
)

func fake(rate, burst float64) (*Limiter, *time.Time, *[]time.Duration) {
	l := New(rate, burst)
	now := time.Unix(1000, 0)
	var waits []time.Duration
	l.now = func() time.Time { return now }
	l.sleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		now = now.Add(d)
		return ctx.Err()
	}
	return l, &now, &waits
}

func TestNilLimiterIsUnlimited(t *testing.T) {
	var l *Limiter
	if New(0, 10) != nil || New(-1, 0) != nil {
		t.Fatal("non-positive rate should give an unlimited (nil) limiter")
	}
	if err := l.Wait(context.Background(), 1e12); err != nil {
		t.Fatal(err)
	}
}

func TestBurstThenPaced(t *testing.T) {
	l, _, waits := fake(100, 100) // 100 units/s
	ctx := context.Background()
	l.Wait(ctx, 100) // the burst
	if len(*waits) != 0 {
		t.Fatalf("burst waited: %v", *waits)
	}
	l.Wait(ctx, 50)
	l.Wait(ctx, 50)
	if len(*waits) != 2 || (*waits)[0] != 500*time.Millisecond || (*waits)[1] != 500*time.Millisecond {
		t.Fatalf("waits %v, want two of 500ms", *waits)
	}
}

func TestRefillsOverTime(t *testing.T) {
	l, now, waits := fake(10, 10)
	ctx := context.Background()
	l.Wait(ctx, 10)
	*now = now.Add(time.Second)
	l.Wait(ctx, 10)
	if len(*waits) != 0 {
		t.Fatalf("waited after a full refill: %v", *waits)
	}
}

func TestOversizedRequestRunsIntoDebt(t *testing.T) {
	l, _, waits := fake(10, 10)
	l.Wait(context.Background(), 40) // 30 beyond the burst
	if len(*waits) != 1 || (*waits)[0] != 3*time.Second {
		t.Fatalf("waits %v, want 3s", *waits)
	}
}

func TestWaitHonoursContext(t *testing.T) {
	l := New(1, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	l.Wait(ctx, 1)
	start := time.Now()
	if err := l.Wait(ctx, 1000); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("Wait ignored the deadline")
	}
}
