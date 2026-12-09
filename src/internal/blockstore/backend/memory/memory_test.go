package memory

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/backendtest"
)

var ctx = context.Background()

func TestContract(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend { return New("mem", "test/a") })
}

func TestContractThroughRegistry(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		b, err := backend.Open(ctx, backend.Config{Name: "mem", Provider: Provider, Domain: "test/a"})
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
}

// TestDownloadLink: accounts sharing a link share its bandwidth, and a
// cancelled read stops waiting.
func TestDownloadLink(t *testing.T) {
	link := NewLink(1_000_000) // 1 MB/s
	a, b := New("a", "d1", WithDownload(link)), New("b", "d2", WithDownload(link))
	a.Put(ctx, "x", make([]byte, 100_000))
	b.Put(ctx, "y", make([]byte, 100_000))
	start := time.Now()
	done := make(chan error, 2)
	go func() { _, err := a.Get(ctx, "x", 0, -1); done <- err }()
	go func() { _, err := b.Get(ctx, "y", 0, -1); done <- err }()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// 200 KB over 1 MB/s: about 0.2 s, not 0.1 s each in parallel.
	if d := time.Since(start); d < 180*time.Millisecond || d > 2*time.Second {
		t.Fatalf("two 100 KB reads over a shared 1 MB/s link took %v", d)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	a.Put(ctx, "big", make([]byte, 1_000_000))
	if _, err := a.Get(cctx, "big", 0, -1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a read cut off by its context: %v", err)
	}
}

func TestOpenSettings(t *testing.T) {
	b, err := backend.Open(ctx, backend.Config{
		Name: "m", Provider: Provider, Domain: "d",
		Settings: map[string]string{"capacity": "10", "latency": "1ms", "rate_limit": "100/1s", "download": "1000000"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "a", make([]byte, 11)); !errors.Is(err, backend.ErrCapacity) {
		t.Fatalf("capacity setting not applied: %v", err)
	}

	for name, settings := range map[string]map[string]string{
		"bad capacity":    {"capacity": "lots"},
		"zero capacity":   {"capacity": "0"},
		"bad latency":     {"latency": "soon"},
		"bad download":    {"download": "fast"},
		"zero download":   {"download": "0"},
		"bad rate":        {"rate_limit": "100"},
		"bad rate count":  {"rate_limit": "x/1s"},
		"bad rate window": {"rate_limit": "10/forever"},
		"unknown key":     {"colour": "blue"},
	} {
		if _, err := backend.Open(ctx, backend.Config{Name: "m", Provider: Provider, Domain: "d", Settings: settings}); err == nil {
			t.Errorf("%s: accepted %v", name, settings)
		}
	}
}

func TestOffline(t *testing.T) {
	b := New("m", "d")
	if err := b.Put(ctx, "a", []byte("x")); err != nil {
		t.Fatal(err)
	}
	b.SetOffline(true)
	if _, err := b.Get(ctx, "a", 0, -1); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("offline Get: %v", err)
	}
	if err := b.Put(ctx, "b", []byte("y")); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("offline Put: %v", err)
	}
	if !backend.IsTransient(b.Delete(ctx, "a")) {
		t.Fatal("offline error not transient")
	}
	b.SetOffline(false)
	if got, err := b.Get(ctx, "a", 0, -1); err != nil || string(got) != "x" {
		t.Fatalf("data did not survive the outage: %q, %v", got, err)
	}
	if b.Has("b") {
		t.Fatal("Put while offline stored data")
	}
}

func TestFailNext(t *testing.T) {
	b := New("m", "d")
	custom := errors.New("boom")
	b.FailNext(OpPut, 2, nil)
	b.FailNext(OpGet, 1, custom)

	for i := 0; i < 2; i++ {
		if err := b.Put(ctx, "a", []byte("x")); !errors.Is(err, backend.ErrUnavailable) {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	if err := b.Put(ctx, "a", []byte("x")); err != nil {
		t.Fatalf("third Put: %v", err)
	}
	if _, err := b.Get(ctx, "a", 0, -1); !errors.Is(err, custom) {
		t.Fatalf("Get: %v", err)
	}
	if _, err := b.Get(ctx, "a", 0, -1); err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if b.Calls(OpPut) != 3 || b.Calls(OpGet) != 2 {
		t.Fatalf("calls put=%d get=%d, want 3 and 2", b.Calls(OpPut), b.Calls(OpGet))
	}
}

func TestFailPutAfterStore(t *testing.T) {
	b := New("m", "d")
	b.FailPutAfterStore(1)
	if err := b.Put(ctx, "a", []byte("x")); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("Put: %v", err)
	}
	if !b.Has("a") {
		t.Fatal("data not stored despite the injected failure")
	}
	if err := b.Put(ctx, "b", []byte("y")); err != nil {
		t.Fatalf("next Put: %v", err)
	}
}

func TestCorruptTamperRemoveWipe(t *testing.T) {
	b := New("m", "d")
	orig := []byte("hello world")
	b.Put(ctx, "a", orig)
	b.Put(ctx, "b", []byte("other"))

	if !b.Corrupt("a") {
		t.Fatal("Corrupt reported missing object")
	}
	got, _ := b.Get(ctx, "a", 0, -1)
	if bytes.Equal(got, orig) || len(got) != len(orig) {
		t.Fatalf("Corrupt did not change exactly the content: %q", got)
	}

	b.Tamper("a", func(d []byte) []byte { return d[:3] })
	if info, _ := b.Stat(ctx, "a"); info.Size != 3 {
		t.Fatalf("Tamper truncate: size %d", info.Size)
	}
	if b.UsedBytes() != 3+5 {
		t.Fatalf("UsedBytes = %d after tamper, want 8", b.UsedBytes())
	}

	if !b.Remove("a") || b.Remove("a") {
		t.Fatal("Remove existence reporting wrong")
	}
	if _, err := b.Get(ctx, "a", 0, -1); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Get after Remove: %v", err)
	}
	if b.Corrupt("a") {
		t.Fatal("Corrupt of missing object reported true")
	}

	b.Wipe()
	if b.Len() != 0 || b.UsedBytes() != 0 {
		t.Fatalf("Wipe left %d objects, %d bytes", b.Len(), b.UsedBytes())
	}
}

func TestCapacity(t *testing.T) {
	b := New("m", "d", WithCapacity(100))
	if err := b.Put(ctx, "a", make([]byte, 60)); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "b", make([]byte, 50)); !errors.Is(err, backend.ErrCapacity) {
		t.Fatalf("over capacity: %v", err)
	}
	// Replacing an object only counts the difference.
	if err := b.Put(ctx, "a", make([]byte, 100)); err != nil {
		t.Fatalf("replace within capacity: %v", err)
	}
	if err := b.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "b", make([]byte, 50)); err != nil {
		t.Fatalf("space not reclaimed on delete: %v", err)
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	b := New("m", "d", WithRateLimit(3, time.Second), WithClock(clock))
	for i := 0; i < 3; i++ {
		if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrNotFound) {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrThrottled) {
		t.Fatalf("4th request in window: %v", err)
	}
	advance(1100 * time.Millisecond)
	if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("after window: %v", err)
	}
}

func TestLatencyHonoursContext(t *testing.T) {
	b := New("m", "d", WithLatency(time.Hour))
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := b.Put(cctx, "a", []byte("x")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Put: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("latency ignored the context deadline")
	}
	b.SetLatency(0)
	if err := b.Put(ctx, "a", []byte("x")); err != nil {
		t.Fatal(err)
	}
}

func TestByteCounters(t *testing.T) {
	b := New("m", "d")
	b.Put(ctx, "a", make([]byte, 1000))
	b.Get(ctx, "a", 100, 50)
	b.Get(ctx, "a", 0, -1)
	if b.BytesWritten() != 1000 || b.BytesRead() != 1050 {
		t.Fatalf("written=%d read=%d", b.BytesWritten(), b.BytesRead())
	}
	b.ResetStats()
	if b.BytesRead() != 0 || b.Calls(OpGet) != 0 {
		t.Fatal("ResetStats did not reset")
	}
}

func TestListAllowsReentry(t *testing.T) {
	b := New("m", "d")
	b.Put(ctx, "a", []byte("1"))
	b.Put(ctx, "b", []byte("2"))
	err := b.List(ctx, "", func(info backend.ObjectInfo) error {
		return b.Delete(ctx, info.ID) // would deadlock if List held the lock
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.Len() != 0 {
		t.Fatalf("%d objects left", b.Len())
	}
}

func TestObjectsSorted(t *testing.T) {
	b := New("m", "d")
	for _, id := range []backend.ObjectID{"c", "a", "b"} {
		b.Put(ctx, id, []byte("x"))
	}
	got := b.Objects()
	if len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("Objects = %v", got)
	}
	if d, ok := b.Data("a"); !ok || string(d) != "x" {
		t.Fatalf("Data = %q, %v", d, ok)
	}
}

func TestUsage(t *testing.T) {
	b := New("m", "d", WithCapacity(1000))
	b.Put(ctx, "a", make([]byte, 100))
	b.SetForeignUsage(300)
	u, ok, err := backend.UsageOf(ctx, b)
	if err != nil || !ok || u.Total != 1000 || u.Used != 400 {
		t.Fatalf("UsageOf = %+v, %v, %v", u, ok, err)
	}
	// Foreign usage counts against capacity.
	if err := b.Put(ctx, "b", make([]byte, 700)); !errors.Is(err, backend.ErrCapacity) {
		t.Fatalf("Put beyond capacity with foreign usage: %v", err)
	}
	b.SetCapacity(0)
	if u, _, _ := backend.UsageOf(ctx, b); u.Total != 0 {
		t.Fatalf("unlimited account reports total %d", u.Total)
	}
	b.FailNext(OpUsage, 1, nil)
	if _, _, err := backend.UsageOf(ctx, b); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("injected usage failure: %v", err)
	}
}

func TestListPrefix(t *testing.T) {
	b := New("m", "d")
	for _, id := range []backend.ObjectID{"td/a/1", "td/a/2", "td/b/1", "other"} {
		b.Put(ctx, id, []byte("x"))
	}
	var got []backend.ObjectID
	b.List(ctx, "td/a/", func(info backend.ObjectInfo) error {
		got = append(got, info.ID)
		return nil
	})
	if len(got) != 2 || got[0] != "td/a/1" || got[1] != "td/a/2" {
		t.Fatalf("List(td/a/) = %v", got)
	}
}
