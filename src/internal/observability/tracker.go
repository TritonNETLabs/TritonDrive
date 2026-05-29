package observability

import (
	"slices"
	"sync"
	"time"
)

// DataRequest is the size from which a read or write counts towards
// transfer speed; smaller requests count towards latency instead.
const DataRequest = 64 << 10

// latencyBounds are the upper edges of the latency histogram's buckets.
var latencyBounds = []time.Duration{
	2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond,
	50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond,
	time.Second, 2500 * time.Millisecond, 5 * time.Second, 10 * time.Second,
}

// Window summarises one account's traffic over a period.
type Window struct {
	// Seconds is the period's length.
	Seconds float64 `json:"seconds"`
	// DownloadBps and UploadBps are transfer speed: the bytes data
	// requests (DataRequest or larger) moved, divided by the time those
	// requests took. They say how fast the account moves data per
	// request, however busy it is; 0 when there were none.
	DownloadBps float64 `json:"download_bps"`
	UploadBps   float64 `json:"upload_bps"`
	// BytesDown and BytesUp are everything moved; divided by Seconds,
	// how busy the account was.
	BytesDown int64 `json:"bytes_down"`
	BytesUp   int64 `json:"bytes_up"`
	// LatencyP50 and LatencyP95 are response times of small requests
	// (stat, delete, and reads and writes under DataRequest) in seconds,
	// estimated from a histogram; 0 when there were none.
	LatencyP50 float64 `json:"latency_p50"`
	LatencyP95 float64 `json:"latency_p95"`
	// Requests counts every request; Errors the failed ones other than
	// "not found", Throttled the ones the provider refused for rate.
	Requests  int64 `json:"requests"`
	Errors    int64 `json:"errors"`
	Throttled int64 `json:"throttled"`
}

// Point is one minute of traffic, for a sparkline.
type Point struct {
	Minute      time.Time `json:"t"`
	DownloadBps float64   `json:"download_bps"`
	UploadBps   float64   `json:"upload_bps"`
	BytesDown   int64     `json:"bytes_down"`
	BytesUp     int64     `json:"bytes_up"`
}

// Outcomes of a request.
const (
	OK        = "ok"
	NotFound  = "not_found"
	Throttled = "throttled"
	Failed    = "error"
	Canceled  = "canceled"
)

type bucket struct {
	minute                     int64 // Unix minute; buckets of other minutes are stale
	bytesDown, bytesUp         int64
	dataDown, dataUp           int64 // bytes of data requests
	dataDownNs, dataUpNs       int64 // their time
	requests, errors, throttle int64
	latency                    [13]int64 // len(latencyBounds)+1
}

// series is an hour of one-minute buckets.
type series struct {
	mu sync.Mutex
	b  [60]bucket
}

func (s *series) at(now time.Time) *bucket {
	m := now.Unix() / 60
	b := &s.b[m%60]
	if b.minute != m {
		*b = bucket{minute: m}
	}
	return b
}

// Tracker keeps rolling traffic windows by name: one per account, or one for
// the pool. It is safe for concurrent use.
type Tracker struct {
	now func() time.Time
	mu  sync.RWMutex
	s   map[string]*series
}

// NewTracker makes an empty tracker; now is the clock (nil for time.Now).
func NewTracker(now func() time.Time) *Tracker {
	if now == nil {
		now = time.Now
	}
	return &Tracker{now: now, s: map[string]*series{}}
}

func (t *Tracker) series(name string) *series {
	t.mu.RLock()
	s := t.s[name]
	t.mu.RUnlock()
	if s != nil {
		return s
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if s = t.s[name]; s == nil {
		s = &series{}
		t.s[name] = s
	}
	return s
}

// Observe records one request: op is get, put, stat, delete or list; bytes
// what it moved; d how long it took; outcome one of the outcome constants.
// Canceled requests are left out: they say nothing about the provider.
func (t *Tracker) Observe(name, op string, bytes int64, d time.Duration, outcome string) {
	if outcome == Canceled {
		return
	}
	s := t.series(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.at(t.now())
	b.requests++
	switch outcome {
	case Failed:
		b.errors++
		return
	case Throttled:
		b.throttle++
		return
	}
	switch op {
	case "get":
		b.bytesDown += bytes
	case "put":
		b.bytesUp += bytes
	}
	switch {
	case op == "get" && bytes >= DataRequest:
		b.dataDown += bytes
		b.dataDownNs += int64(d)
	case op == "put" && bytes >= DataRequest:
		b.dataUp += bytes
		b.dataUpNs += int64(d)
	case op != "list":
		i, _ := slices.BinarySearch(latencyBounds, d)
		b.latency[i]++
	}
}

// Forget drops a name's history.
func (t *Tracker) Forget(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.s, name)
}

// Names lists every name observed, sorted.
func (t *Tracker) Names() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]string, 0, len(t.s))
	for n := range t.s {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Window sums the last minutes (1 to 60) for name, the current minute
// included.
func (t *Tracker) Window(name string, minutes int) Window {
	minutes = min(max(minutes, 1), 60)
	t.mu.RLock()
	s := t.s[name]
	t.mu.RUnlock()
	w := Window{Seconds: float64(minutes * 60)}
	if s == nil {
		return w
	}
	now := t.now().Unix() / 60
	var sum bucket
	s.mu.Lock()
	for i := range s.b {
		b := &s.b[i]
		if b.minute <= now-int64(minutes) || b.minute > now {
			continue
		}
		sum.bytesDown += b.bytesDown
		sum.bytesUp += b.bytesUp
		sum.dataDown += b.dataDown
		sum.dataUp += b.dataUp
		sum.dataDownNs += b.dataDownNs
		sum.dataUpNs += b.dataUpNs
		sum.requests += b.requests
		sum.errors += b.errors
		sum.throttle += b.throttle
		for j := range b.latency {
			sum.latency[j] += b.latency[j]
		}
	}
	s.mu.Unlock()
	w.DownloadBps, w.UploadBps = rate(sum.dataDown, sum.dataDownNs), rate(sum.dataUp, sum.dataUpNs)
	w.BytesDown, w.BytesUp = sum.bytesDown, sum.bytesUp
	w.Requests, w.Errors, w.Throttled = sum.requests, sum.errors, sum.throttle
	w.LatencyP50, w.LatencyP95 = quantile(sum.latency[:], 0.5), quantile(sum.latency[:], 0.95)
	return w
}

// History returns the last minutes (1 to 60) for name, oldest first, one
// point per minute including quiet ones.
func (t *Tracker) History(name string, minutes int) []Point {
	minutes = min(max(minutes, 1), 60)
	t.mu.RLock()
	s := t.s[name]
	t.mu.RUnlock()
	now := t.now().Unix() / 60
	out := make([]Point, minutes)
	for i := range out {
		m := now - int64(minutes-1-i)
		out[i].Minute = time.Unix(m*60, 0).UTC()
		if s == nil {
			continue
		}
		s.mu.Lock()
		if b := s.b[m%60]; b.minute == m {
			out[i].DownloadBps, out[i].UploadBps = rate(b.dataDown, b.dataDownNs), rate(b.dataUp, b.dataUpNs)
			out[i].BytesDown, out[i].BytesUp = b.bytesDown, b.bytesUp
		}
		s.mu.Unlock()
	}
	return out
}

func rate(bytes, ns int64) float64 {
	if bytes == 0 || ns <= 0 {
		return 0
	}
	return float64(bytes) / (float64(ns) / 1e9)
}

// quantile estimates the q-th quantile in seconds from histogram counts,
// interpolating within the bucket it falls in.
func quantile(counts []int64, q float64) float64 {
	var total int64
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return 0
	}
	rank := q * float64(total)
	var seen float64
	lower := 0.0
	for i, c := range counts {
		upper := latencyBounds[len(latencyBounds)-1].Seconds() * 2
		if i < len(latencyBounds) {
			upper = latencyBounds[i].Seconds()
		}
		if c > 0 && seen+float64(c) >= rank {
			return lower + (upper-lower)*(rank-seen)/float64(c)
		}
		seen += float64(c)
		lower = upper
	}
	return lower
}
