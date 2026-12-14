package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
)

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-6*math.Max(1, math.Abs(b)) }

func TestTrackerWindows(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 27, 10, 0, 30, 0, time.UTC)}
	tr := NewTracker(c.now)
	// Two 1 MiB downloads taking 100 ms each: 10 MiB/s per request.
	tr.Observe("a", "get", 1<<20, 100*time.Millisecond, OK)
	tr.Observe("a", "get", 1<<20, 100*time.Millisecond, OK)
	// A 4 MiB upload taking a second.
	tr.Observe("a", "put", 4<<20, time.Second, OK)
	// Small requests: latency only.
	for _, d := range []time.Duration{3 * time.Millisecond, 4 * time.Millisecond, 40 * time.Millisecond, 45 * time.Millisecond} {
		tr.Observe("a", "stat", 0, d, OK)
	}
	tr.Observe("a", "get", 100, 4*time.Millisecond, NotFound) // a normal answer
	tr.Observe("a", "put", 1<<20, time.Second, Throttled)
	tr.Observe("a", "get", 1<<20, time.Second, Failed)
	tr.Observe("a", "get", 1<<20, time.Hour, Canceled) // says nothing about the provider
	tr.Observe("a", "list", 0, 30*time.Second, OK)     // long listings are not latency

	w := tr.Window("a", 5)
	if !near(w.DownloadBps, float64(10<<20)) || !near(w.UploadBps, float64(4<<20)) {
		t.Fatalf("speeds = %v down, %v up", w.DownloadBps, w.UploadBps)
	}
	if w.BytesDown != 2<<20+100 || w.BytesUp != 4<<20 || w.Requests != 11 || w.Errors != 1 || w.Throttled != 1 || w.Seconds != 300 {
		t.Fatalf("window = %+v", w)
	}
	// Five small requests: 3, 4, 4 ms in (2,5], 40, 45 ms in (25,50].
	if w.LatencyP50 < 0.002 || w.LatencyP50 > 0.005 || w.LatencyP95 < 0.025 || w.LatencyP95 > 0.05 {
		t.Fatalf("latency p50 %v p95 %v", w.LatencyP50, w.LatencyP95)
	}

	// Minutes later, the 5-minute window forgets; the hour remembers.
	c.advance(10 * time.Minute)
	tr.Observe("a", "get", 1<<20, 50*time.Millisecond, OK)
	if w := tr.Window("a", 5); w.BytesDown != 1<<20 || !near(w.DownloadBps, float64(20<<20)) {
		t.Fatalf("recent after 10 min = %+v", w)
	}
	if w := tr.Window("a", 60); w.BytesDown != 3<<20+100 || !near(w.DownloadBps, float64(3<<20)/0.25) {
		t.Fatalf("hour = %+v", w)
	}
	h := tr.History("a", 60)
	if len(h) != 60 || h[59].BytesDown != 1<<20 || h[49].BytesDown != 2<<20+100 || h[0].BytesDown != 0 || !h[59].Minute.After(h[0].Minute) {
		t.Fatalf("history ends %+v %+v", h[49], h[59])
	}
	// After an hour and more, everything is gone.
	c.advance(2 * time.Hour)
	if w := tr.Window("a", 60); w.Requests != 0 || w.DownloadBps != 0 || w.LatencyP50 != 0 {
		t.Fatalf("stale hour = %+v", w)
	}
	if got := tr.Names(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("names = %v", got)
	}
	tr.Forget("a")
	if got := tr.Names(); len(got) != 0 {
		t.Fatalf("names after Forget = %v", got)
	}
	if w := tr.Window("nobody", 5); w.Requests != 0 || w.Seconds != 300 {
		t.Fatalf("unknown = %+v", w)
	}
}

func TestTrackerConcurrent(t *testing.T) {
	tr := NewTracker(nil)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				tr.Observe(fmt.Sprintf("acct%d", i%3), "get", 1<<16, time.Millisecond, OK)
				tr.Window("acct0", 5)
			}
		}()
	}
	wg.Wait()
	var total int64
	for _, n := range tr.Names() {
		total += tr.Window(n, 5).Requests
	}
	if total != 4000 {
		t.Fatalf("%d requests counted, want 4000", total)
	}
}

// scrape returns the metrics text a Prometheus server would see.
func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("scrape: %d", rec.Code)
	}
	return rec.Body.String()
}

func TestBackendMeasured(t *testing.T) {
	m := New(nil)
	mem := memory.New("disk1", "domain/1")
	b := m.Backend(mem, "folder")
	if b.Name() != "disk1" || b.(interface{ Unwrap() backend.Backend }).Unwrap() != mem {
		t.Fatal("wrapper hides the backend")
	}
	data := make([]byte, 256<<10)
	if err := b.Put(ctx, "x", data); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get(ctx, "x", 0, -1); err != nil {
		t.Fatal(err)
	}
	b.Stat(ctx, "x")
	if _, err := b.Get(ctx, "missing", 0, -1); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	mem.FailNext(memory.OpPut, 1, fmt.Errorf("slow down: %w", backend.ErrThrottled))
	if err := b.Put(ctx, "y", data); !errors.Is(err, backend.ErrThrottled) {
		t.Fatalf("throttled: %v", err)
	}
	b.List(ctx, "", func(backend.ObjectInfo) error { return nil })
	b.Delete(ctx, "x")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	b.Get(cctx, "x", 0, -1)

	// A refused download is not a refused upload (ADR-0068).
	mem.FailNext(memory.OpGet, 1, fmt.Errorf("slow down: %w", backend.ErrThrottled))
	b.Get(ctx, "x", 0, -1)
	if n := m.UploadRefusals(); n != 1 {
		t.Errorf("uploads refused for rate: %d, want 1", n)
	}

	w := m.Accounts.Window("disk1", 5)
	if w.Requests != 8 || w.Throttled != 2 || w.BytesDown != 256<<10 || w.BytesUp != 256<<10 || w.DownloadBps <= 0 || w.UploadBps <= 0 {
		t.Fatalf("window = %+v", w)
	}
	text := scrape(t, m)
	for _, want := range []string{
		`tritondrive_account_requests_total{account="disk1",op="put",outcome="ok",provider="folder"} 1`,
		`tritondrive_account_requests_total{account="disk1",op="put",outcome="throttled",provider="folder"} 1`,
		`tritondrive_account_requests_total{account="disk1",op="get",outcome="not_found",provider="folder"} 1`,
		`tritondrive_account_requests_total{account="disk1",op="get",outcome="canceled",provider="folder"} 1`,
		`tritondrive_account_bytes_total{account="disk1",direction="down"} 262144`,
		`tritondrive_account_bytes_total{account="disk1",direction="up"} 262144`,
		`tritondrive_account_request_seconds_count{account="disk1",op="put"} 2`,
		`tritondrive_account_transfer_speed_bytes_per_second{account="disk1",direction="down",window="5m"}`,
		`tritondrive_account_latency_seconds{account="disk1",quantile="0.5",window="1h"}`,
		"go_goroutines", "process_",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q", want)
		}
	}

	// Usage stays optional: a reporter passes through, a driver without it
	// still reports none.
	mem.Put(ctx, "z", make([]byte, 42))
	if u, ok, err := backend.UsageOf(ctx, b); !ok || err != nil || u.Used != 42 {
		t.Fatalf("usage = %+v %v %v", u, ok, err)
	}
	if _, ok, err := backend.UsageOf(ctx, m.Backend(noUsage{mem}, "folder")); ok || err != nil {
		t.Fatalf("usage invented for a backend without it: %v %v", ok, err)
	}
}

// noUsage hides the memory backend's usage reports.
type noUsage struct{ backend.Backend }

func TestSpeedTestsAndForget(t *testing.T) {
	m := New(nil)
	at := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	m.SetSpeedTest("r2", SpeedTest{At: at, DownloadBps: 3e7, UploadBps: 1e7, Latency: 0.04, Bytes: 8 << 20})
	m.SetSpeedTest("broken", SpeedTest{At: at, Error: "upload: no"})
	m.Accounts.Observe("r2", "get", 1<<20, time.Second, OK)
	text := scrape(t, m)
	for _, want := range []string{
		`tritondrive_account_speed_test_bytes_per_second{account="r2",direction="down"} 3e+07`,
		`tritondrive_account_speed_test_bytes_per_second{account="r2",direction="up"} 1e+07`,
		`tritondrive_account_speed_test_latency_seconds{account="r2"} 0.04`,
		`tritondrive_account_speed_test_timestamp_seconds{account="r2"} ` + strconv.FormatFloat(float64(at.Unix()), 'g', -1, 64),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if strings.Contains(text, `account="broken"`) {
		t.Error("a failed speed test was exported as a speed")
	}
	if len(m.SpeedTests()) != 2 {
		t.Fatal("speed tests lost")
	}
	m.ForgetAccount("r2")
	if _, ok := m.SpeedTests()["r2"]; ok || len(m.Accounts.Names()) != 0 {
		t.Fatal("ForgetAccount kept the account")
	}
}

func TestProtect(t *testing.T) {
	h := Protect("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "metrics") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 404 {
		t.Fatalf("no token configured: %d", rec.Code)
	}
	h = Protect("a-long-enough-token", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "metrics") }))
	for name, auth := range map[string]string{"none": "", "wrong": "Bearer nope", "basic": "Basic YTpi"} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/metrics", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		h.ServeHTTP(rec, r)
		if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer a-long-enough-token")
	h.ServeHTTP(rec, r)
	if rec.Code != 200 || rec.Body.String() != "metrics" {
		t.Fatalf("right token: %d %q", rec.Code, rec.Body.String())
	}
}

func TestAPIAndShareMetrics(t *testing.T) {
	m := New(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/things/{name}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	h := m.API(mux)
	for _, p := range []string{"/api/things/a", "/api/things/b", "/api/random"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
	}
	m.Shares().ShareRequest("photos", "webdav", "get", "ok")
	m.Shares().ShareBytes("photos", "sftp", "out", 1234)
	m.ObservePool("get", 4<<20, 10*time.Millisecond, nil)
	m.ObservePool("put", 4<<20, 10*time.Millisecond, errors.New("down"))
	text := scrape(t, m)
	for _, want := range []string{
		`tritondrive_http_request_seconds_count{code="418",method="GET",route="GET /api/things/{name}"} 2`,
		`tritondrive_http_request_seconds_count{code="404",method="GET",route="unmatched"} 1`,
		`tritondrive_share_requests_total{op="get",outcome="ok",protocol="webdav",share="photos"} 1`,
		`tritondrive_share_bytes_total{direction="out",protocol="sftp",share="photos"} 1234`,
		`tritondrive_pool_bytes_total{direction="read"} 4.194304e+06`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if strings.Contains(text, `tritondrive_pool_bytes_total{direction="write"}`) {
		t.Error("a failed write was counted as written")
	}
	if w := m.Pool.Window("pool", 5); w.BytesDown != 4<<20 || w.Errors != 1 {
		t.Fatalf("pool window = %+v", w)
	}
}
