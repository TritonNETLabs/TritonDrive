package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricsOptions(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	o, err := loadOptions(env(map[string]string{"TD_METRICS_TOKEN": "0123456789abcdef", "TD_DEBUG_LISTEN": "127.0.0.1:6060"}))
	if err != nil || o.metricsToken != "0123456789abcdef" || o.debugListen != "127.0.0.1:6060" {
		t.Fatalf("options = %+v, %v", o, err)
	}
	if o, _ := loadOptions(env(nil)); o.metricsToken != "" || o.debugListen != "" {
		t.Fatal("metrics on by default")
	}
	file := filepath.Join(t.TempDir(), "token")
	os.WriteFile(file, []byte("a-token-from-a-file\n"), 0o600)
	if o, err := loadOptions(env(map[string]string{"TD_METRICS_TOKEN_FILE": file})); err != nil || o.metricsToken != "a-token-from-a-file" {
		t.Fatalf("token from file = %q, %v", o.metricsToken, err)
	}
	for name, m := range map[string]map[string]string{
		"short token":  {"TD_METRICS_TOKEN": "short"},
		"two tokens":   {"TD_METRICS_TOKEN": "0123456789abcdef", "TD_METRICS_TOKEN_FILE": file},
		"missing file": {"TD_METRICS_TOKEN_FILE": filepath.Join(t.TempDir(), "nope")},
	} {
		if _, err := loadOptions(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// freePort returns a loopback address nothing listens on, for listeners
// that only log their address.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func get(t *testing.T, url, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// TestMetricsEndpoints scrapes a running daemon the way Prometheus would,
// and reaches the profiler on the debug address.
func TestMetricsEndpoints(t *testing.T) {
	const token = "scrape-me-please-0123"
	dir := t.TempDir()
	debug := freePort(t)
	d := startDaemon(t, dir, func(o *options) { o.metricsToken, o.debugListen = token, debug })
	c := newClient(t, d.http)
	c.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, 201, nil)
	c.do("POST", "/api/accounts", map[string]any{"name": "disk1", "provider": "folder",
		"settings": map[string]string{"path": filepath.Join(dir, "cloud1")}}, 201, nil)
	c.do("POST", "/api/accounts/disk1/speedtest", nil, 200, nil)
	var perf map[string]any
	c.do("GET", "/api/performance", nil, 200, &perf)
	if accts, _ := perf["accounts"].([]any); len(accts) != 1 {
		t.Fatalf("performance = %v", perf)
	}

	if code, _ := get(t, d.http+"/metrics", ""); code != http.StatusUnauthorized {
		t.Fatalf("scrape without the token: %d", code)
	}
	if code, _ := get(t, d.http+"/metrics", "wrong-token-0123456789"); code != http.StatusUnauthorized {
		t.Fatalf("scrape with a wrong token: %d", code)
	}
	code, text := get(t, d.http+"/metrics", token)
	if code != http.StatusOK {
		t.Fatalf("scrape: %d", code)
	}
	for _, want := range []string{
		"tritondrive_pool_up 0",
		`tritondrive_account_speed_test_bytes_per_second{account="disk1",direction="down"}`,
		`tritondrive_account_requests_total{account="disk1",op="put",outcome="ok",provider="folder"}`,
		`tritondrive_http_request_seconds_count{code="200",method="POST",route="POST /api/accounts/{name}/speedtest"} 1`,
		`tritondrive_db_operation_seconds_count{op="update",store="system"}`,
		"go_goroutines", "process_resident_memory_bytes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q", want)
		}
	}

	// The debug address serves the profiler and the metrics, without sign-in.
	if code, body := get(t, "http://"+debug+"/debug/pprof/", ""); code != http.StatusOK || !strings.Contains(body, "goroutine") {
		t.Fatalf("pprof index: %d", code)
	}
	if code, body := get(t, "http://"+debug+"/debug/pprof/mutex?debug=1", ""); code != http.StatusOK || !strings.Contains(body, "mutex") {
		t.Fatalf("mutex profile: %d", code)
	}
	if code, body := get(t, "http://"+debug+"/metrics", ""); code != http.StatusOK || !strings.Contains(body, "tritondrive_pool_up") {
		t.Fatalf("debug metrics: %d", code)
	}
	if _, err := net.Listen("tcp", debug); err == nil {
		t.Fatal("debug address not in use")
	}
	d.stop()
	// Stopping frees the debug address.
	ln, err := net.Listen("tcp", debug)
	if err != nil {
		t.Fatalf("debug address still in use after stop: %v", err)
	}
	ln.Close()
}
