package server

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// scrape returns what Prometheus would see from the server.
func scrape(t *testing.T, s *Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Metrics().Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("scrape: %d", rec.Code)
	}
	return rec.Body.String()
}

func wantMetrics(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("metrics lack %q", w)
		}
	}
}

func accountPerf(t *testing.T, p Performance, name string) AccountPerformance {
	t.Helper()
	for _, a := range p.Accounts {
		if a.Name == name {
			return a
		}
	}
	t.Fatalf("no performance for %s in %+v", name, p.Accounts)
	return AccountPerformance{}
}

// files counts the regular files under dir.
func files(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	return n
}

func TestSpeedTest(t *testing.T) {
	x := newFixture(t)
	x.admin()
	dir := x.folder("disk1")

	res, err := x.s.SpeedTest(ctx, "disk1")
	if err != nil || res.Error != "" {
		t.Fatalf("SpeedTest = %+v, %v", res, err)
	}
	if res.DownloadBps <= 0 || res.UploadBps <= 0 || res.Latency <= 0 || res.Bytes != speedTestBlocks*speedTestBlock || !res.At.Equal(x.clock.now().UTC()) {
		t.Fatalf("SpeedTest = %+v", res)
	}
	if n := files(t, dir); n != 0 {
		t.Fatalf("the speed test left %d objects behind", n)
	}
	// The test shows as the account's latest result and in its traffic.
	p, err := x.s.Performance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := accountPerf(t, p, "disk1")
	if a.InPool || a.Provider != "folder" || a.SpeedTest == nil || a.SpeedTest.UploadBps != res.UploadBps ||
		a.Recent.BytesUp != res.Bytes || a.Recent.BytesDown != res.Bytes || a.Recent.UploadBps <= 0 || len(a.History) != 60 {
		t.Fatalf("performance = %+v", a)
	}
	if p.Cache != nil || p.Pool.Recent.Requests != 0 {
		t.Fatalf("no pool, yet %+v", p)
	}
	wantMetrics(t, scrape(t, x.s),
		`tritondrive_account_speed_test_bytes_per_second{account="disk1",direction="down"}`,
		`tritondrive_account_requests_total{account="disk1",op="put",outcome="ok",provider="folder"} 2`,
		`tritondrive_pool_up 0`,
	)

	if _, err := x.s.SpeedTest(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown account: %v", err)
	}
	// One test per account at a time.
	mu, _ := x.s.speedTests.Load("disk1")
	mu.(*sync.Mutex).Lock()
	if _, err := x.s.SpeedTest(ctx, "disk1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second test at once: %v", err)
	}
	mu.(*sync.Mutex).Unlock()

	// The result survives restarts; the traffic figures start afresh.
	x.reopen()
	p, _ = x.s.Performance(ctx)
	if a := accountPerf(t, p, "disk1"); a.SpeedTest == nil || a.SpeedTest.DownloadBps != res.DownloadBps || a.Recent.Requests != 0 {
		t.Fatalf("after restart = %+v", a)
	}
	wantMetrics(t, scrape(t, x.s), `tritondrive_account_speed_test_bytes_per_second{account="disk1",direction="up"}`)

	// A broken account reports why.
	broken := x.folder("broken")
	os.RemoveAll(broken)
	os.WriteFile(broken, []byte("now a file"), 0o600)
	if res, err := x.s.SpeedTest(ctx, "broken"); err == nil && res.Error == "" {
		t.Fatalf("speed test of a broken account = %+v", res)
	}

	// Deleting the account forgets its results, here and after restarts.
	if err := x.s.DeleteAccount(ctx, "disk1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := x.s.Metrics().SpeedTests()["disk1"]; ok {
		t.Fatal("deleted account's speed test kept")
	}
	if _, ok, _ := x.s.setting(ctx, speedSetting+"disk1"); ok {
		t.Fatal("deleted account's speed test still stored")
	}
	if strings.Contains(scrape(t, x.s), `account="disk1"`) {
		t.Fatal("deleted account still exported")
	}
}

func TestPerformanceAndPoolMetrics(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.CacheBytes = 64 << 20 })
	x.admin()
	x.pool(2)
	if _, err := x.s.CreateVolume(ctx, "v", "mirror", 1<<30); err != nil {
		t.Fatal(err)
	}
	v, _ := x.s.Volume(ctx, "v")
	data := bytes.Repeat([]byte("speed "), 2000)
	if err := v.WriteFile(ctx, "a.txt", data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := v.ReadFile(ctx, "a.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back: %v", err)
	}

	p, err := x.s.Performance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Accounts) != 2 || !p.Accounts[0].InPool || !p.Accounts[1].InPool {
		t.Fatalf("accounts = %+v", p.Accounts)
	}
	if p.Pool.Recent.BytesUp == 0 || p.Pool.Recent.BytesDown == 0 || p.Pool.Recent.Errors != 0 || len(p.Pool.History) != 60 {
		t.Fatalf("pool traffic = %+v", p.Pool.Recent)
	}
	if p.Cache == nil || p.Cache.MaxBytes != 64<<20 || p.Cache.UsedBytes == 0 || p.Cache.Hits+p.Cache.Misses == 0 {
		t.Fatalf("cache = %+v", p.Cache)
	}
	x.waitJobs()

	text := scrape(t, x.s)
	wantMetrics(t, text,
		"tritondrive_pool_up 1",
		"tritondrive_pool_blocks ",
		"tritondrive_pool_degraded_blocks 0",
		`tritondrive_account_stored_bytes{account="disk1"}`,
		`tritondrive_account_healthy{account="disk2"} 1`,
		`tritondrive_account_available_bytes{account="disk1"}`,
		`tritondrive_cache_bytes{state="max"} 6.7108864e+07`,
		`tritondrive_cache_events_total{event="hit"}`,
		"tritondrive_cache_read_bytes_total ",
		`tritondrive_pool_events_total{event="degraded_write"} 0`,
		`tritondrive_volume_used_bytes{profile="mirror",volume="v"} 12000`,
		`tritondrive_volume_quota_bytes{profile="mirror",volume="v"} 1.073741824e+09`,
		`tritondrive_pool_bytes_total{direction="write"}`,
		`tritondrive_pool_bytes_total{direction="read"}`,
		`tritondrive_db_operation_seconds_count{op="view",store="system"}`,
		`tritondrive_db_operation_seconds_count{op="apply",store="namespace"}`,
		`tritondrive_db_operation_seconds_count{op="put",store="placements"}`,
		"tritondrive_journal_gap_seconds 0.1",                  // ADR-0068: no account refused
		`tritondrive_account_uploads_at_once{account="disk1"}`, // ADR-0069
	)
	if strings.Contains(text, "tritondrive_account_uploads_per_second") {
		t.Error("an account's uploads are held to a pace, though none was refused") // ADR-0070
	}
}
