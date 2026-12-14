package observability

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Namespace prefixes every metric name.
const Namespace = "tritondrive"

// Metrics is one node's instruments, on a registry of their own (so tests
// can run several nodes in one process). It is safe for concurrent use.
type Metrics struct {
	reg *prometheus.Registry

	// Accounts tracks each cloud account's traffic for the web
	// application; Pool the pool's as Layer 2 sees it.
	Accounts *Tracker
	Pool     *Tracker
	// Daily counts each account's traffic per UTC day (ADR-0037).
	Daily *Daily

	backendRequests *prometheus.CounterVec
	backendSeconds  *prometheus.HistogramVec
	backendBytes    *prometheus.CounterVec
	storeSeconds    *prometheus.HistogramVec
	httpSeconds     *prometheus.HistogramVec
	shareRequests   *prometheus.CounterVec
	shareBytes      *prometheus.CounterVec
	poolBytes       *prometheus.CounterVec

	// refusals counts the uploads accounts refused for rate, each try
	// (ADR-0068).
	refusals atomic.Uint64

	mu    sync.Mutex
	tests map[string]SpeedTest
}

// UploadRefusals counts the uploads the accounts refused for rate since
// start-up, each try counted: the journal sends its batches less often
// while it grows (ADR-0068).
func (m *Metrics) UploadRefusals() uint64 { return m.refusals.Load() }

// SpeedTest is the result of measuring an account on demand.
type SpeedTest struct {
	At          time.Time `json:"at"`
	DownloadBps float64   `json:"download_bps"`
	UploadBps   float64   `json:"upload_bps"`
	// Latency is the median time of small requests, in seconds.
	Latency float64 `json:"latency"`
	// Bytes is how much was moved each way.
	Bytes int64  `json:"bytes"`
	Error string `json:"error,omitempty"`
}

// New makes a node's metrics, with Go runtime and process metrics. now is
// the clock (nil for time.Now).
func New(now func() time.Time) *Metrics {
	m := &Metrics{
		reg:      prometheus.NewRegistry(),
		Accounts: NewTracker(now),
		Pool:     NewTracker(now),
		Daily:    NewDaily(now),
		tests:    map[string]SpeedTest{},
		backendRequests: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: Namespace, Name: "account_requests_total",
			Help: "Requests to cloud accounts, by account, provider, operation and outcome (ok, not_found, throttled, error, canceled). Retries count once each."},
			[]string{"account", "provider", "op", "outcome"}),
		backendSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: Namespace, Name: "account_request_seconds",
			Help:    "Time of requests to cloud accounts, by account and operation.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}},
			[]string{"account", "op"}),
		backendBytes: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: Namespace, Name: "account_bytes_total",
			Help: "Bytes moved to (up) and from (down) cloud accounts."},
			[]string{"account", "direction"}),
		storeSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: Namespace, Name: "db_operation_seconds",
			Help:    "Time of database operations, by store (system, namespace, placements) and operation.",
			Buckets: []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, 1}},
			[]string{"store", "op"}),
		httpSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: Namespace, Name: "http_request_seconds",
			Help:    "Time of web application API requests, by route, method and status code.",
			Buckets: prometheus.DefBuckets},
			[]string{"route", "method", "code"}),
		shareRequests: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: Namespace, Name: "share_requests_total",
			Help: "Share requests, by share, protocol (webdav, sftp), operation and outcome."},
			[]string{"share", "protocol", "op", "outcome"}),
		shareBytes: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: Namespace, Name: "share_bytes_total",
			Help: "Bytes read from (out) and written to (in) shares, by share and protocol."},
			[]string{"share", "protocol", "direction"}),
		poolBytes: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: Namespace, Name: "pool_bytes_total",
			Help: "Bytes of encrypted blocks read from (read) and written to (write) the pool, cache hits included."},
			[]string{"direction"}),
	}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.backendRequests, m.backendSeconds, m.backendBytes, m.storeSeconds, m.httpSeconds,
		m.shareRequests, m.shareBytes, m.poolBytes, speedCollector{m},
	)
	return m
}

// Register adds a collector, such as the control plane's pool status.
func (m *Metrics) Register(c prometheus.Collector) error { return m.reg.Register(c) }

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// Gatherer exposes the registry, for tests.
func (m *Metrics) Gatherer() prometheus.Gatherer { return m.reg }

// SetSpeedTest records an account's latest speed test.
func (m *Metrics) SetSpeedTest(account string, t SpeedTest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tests[account] = t
}

// SpeedTests returns the latest speed test of every account.
func (m *Metrics) SpeedTests() map[string]SpeedTest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]SpeedTest, len(m.tests))
	for k, v := range m.tests {
		out[k] = v
	}
	return out
}

// ForgetAccount drops an account's speed test and traffic gauges, after it
// is deleted.
func (m *Metrics) ForgetAccount(account string) {
	m.mu.Lock()
	delete(m.tests, account)
	m.mu.Unlock()
	m.Accounts.Forget(account)
	m.Daily.Forget(account)
}

// Outcome classifies a request's error.
func Outcome(err error) string {
	switch {
	case err == nil:
		return OK
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Canceled
	case errors.Is(err, backend.ErrNotFound):
		return NotFound
	case errors.Is(err, backend.ErrThrottled):
		return Throttled
	}
	return Failed
}

// ObserveStore records a database operation's time.
func (m *Metrics) ObserveStore(store, op string, start time.Time) {
	m.storeSeconds.WithLabelValues(store, op).Observe(time.Since(start).Seconds())
}

// ObservePool records a block read or write through the pool.
func (m *Metrics) ObservePool(op string, bytes int64, d time.Duration, err error) {
	out := Outcome(err)
	m.Pool.Observe("pool", op, bytes, d, out)
	if out != OK {
		return
	}
	switch op {
	case "get":
		m.poolBytes.WithLabelValues("read").Add(float64(bytes))
	case "put":
		m.poolBytes.WithLabelValues("write").Add(float64(bytes))
	}
}

// speedCollector exports each account's recent transfer speed and latency
// and its latest speed test as gauges, computed when Prometheus scrapes.
type speedCollector struct{ m *Metrics }

var (
	speedDesc = prometheus.NewDesc(Namespace+"_account_transfer_speed_bytes_per_second",
		"Transfer speed of data requests (bytes moved divided by the time they took) over a recent window, by account, direction (down, up) and window (5m, 1h). 0 without traffic.",
		[]string{"account", "direction", "window"}, nil)
	latencyDesc = prometheus.NewDesc(Namespace+"_account_latency_seconds",
		"Estimated response time of small requests over a recent window, by account, quantile and window. 0 without traffic.",
		[]string{"account", "quantile", "window"}, nil)
	testSpeedDesc = prometheus.NewDesc(Namespace+"_account_speed_test_bytes_per_second",
		"Transfer speed measured by the latest speed test, by account and direction (down, up).",
		[]string{"account", "direction"}, nil)
	testLatencyDesc = prometheus.NewDesc(Namespace+"_account_speed_test_latency_seconds",
		"Median response time measured by the latest speed test, by account.", []string{"account"}, nil)
	testTimeDesc = prometheus.NewDesc(Namespace+"_account_speed_test_timestamp_seconds",
		"When the latest speed test ran, by account.", []string{"account"}, nil)
)

func (c speedCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{speedDesc, latencyDesc, testSpeedDesc, testLatencyDesc, testTimeDesc} {
		ch <- d
	}
}

func (c speedCollector) Collect(ch chan<- prometheus.Metric) {
	for _, a := range c.m.Accounts.Names() {
		for _, w := range []struct {
			label   string
			minutes int
		}{{"5m", 5}, {"1h", 60}} {
			win := c.m.Accounts.Window(a, w.minutes)
			ch <- prometheus.MustNewConstMetric(speedDesc, prometheus.GaugeValue, win.DownloadBps, a, "down", w.label)
			ch <- prometheus.MustNewConstMetric(speedDesc, prometheus.GaugeValue, win.UploadBps, a, "up", w.label)
			ch <- prometheus.MustNewConstMetric(latencyDesc, prometheus.GaugeValue, win.LatencyP50, a, "0.5", w.label)
			ch <- prometheus.MustNewConstMetric(latencyDesc, prometheus.GaugeValue, win.LatencyP95, a, "0.95", w.label)
		}
	}
	for a, t := range c.m.SpeedTests() {
		if t.Error != "" {
			continue
		}
		ch <- prometheus.MustNewConstMetric(testSpeedDesc, prometheus.GaugeValue, t.DownloadBps, a, "down")
		ch <- prometheus.MustNewConstMetric(testSpeedDesc, prometheus.GaugeValue, t.UploadBps, a, "up")
		ch <- prometheus.MustNewConstMetric(testLatencyDesc, prometheus.GaugeValue, t.Latency, a)
		ch <- prometheus.MustNewConstMetric(testTimeDesc, prometheus.GaugeValue, float64(t.At.Unix()), a)
	}
}
