package observability

import (
	"context"
	"sync"
	"time"
)

// Daily counts each cloud account's traffic per UTC day (ADR-0037): what the
// web application shows as an account's history, and what rebalancing
// weighs against the account's daily limits. Counts live in memory until
// Flush adds them to a TrafficStore, so a restart loses at most what came
// since the last flush. It is safe for concurrent use.
type Daily struct {
	now func() time.Time

	flushMu sync.Mutex // one Flush at a time

	mu       sync.Mutex
	day      string               // the UTC day saved holds
	saved    map[string]DayCounts // that day's counts already in the store, by account
	inflight map[dayKey]DayCounts // being added to the store by Flush
	pending  map[dayKey]DayCounts // not yet handed to the store
}

type dayKey struct{ account, day string }

// DayCounts is one account's traffic in one UTC day.
type DayCounts struct {
	// BytesUp and BytesDown are everything moved; UpkeepUp and UpkeepDown
	// the part TritonDrive moved on its own (backend.WithUpkeep).
	BytesUp, BytesDown   int64
	UpkeepUp, UpkeepDown int64
	// DataUp and DataDown are the bytes of data requests (DataRequest or
	// larger), and DataUpNs and DataDownNs the time they took: their ratio
	// is the day's transfer speed, measured as Window's is.
	DataUp, DataUpNs     int64
	DataDown, DataDownNs int64
	// Requests counts every request; Errors the failed ones other than
	// "not found", Throttled the ones the provider refused for rate.
	Requests, Errors, Throttled int64
}

// Add adds o to c.
func (c *DayCounts) Add(o DayCounts) {
	c.BytesUp += o.BytesUp
	c.BytesDown += o.BytesDown
	c.UpkeepUp += o.UpkeepUp
	c.UpkeepDown += o.UpkeepDown
	c.DataUp += o.DataUp
	c.DataUpNs += o.DataUpNs
	c.DataDown += o.DataDown
	c.DataDownNs += o.DataDownNs
	c.Requests += o.Requests
	c.Errors += o.Errors
	c.Throttled += o.Throttled
}

// Day is one account's traffic on one UTC day, as the web application
// shows it.
type Day struct {
	// Day is the UTC date, YYYY-MM-DD.
	Day       string `json:"day"`
	BytesUp   int64  `json:"bytes_up"`
	BytesDown int64  `json:"bytes_down"`
	// UpkeepUp and UpkeepDown are the part of BytesUp and BytesDown that
	// was upkeep: repair, scrub, drain, rebalance, snapshots.
	UpkeepUp   int64 `json:"upkeep_up"`
	UpkeepDown int64 `json:"upkeep_down"`
	// UploadBps and DownloadBps are the day's transfer speed; 0 without
	// data requests.
	UploadBps   float64 `json:"upload_bps"`
	DownloadBps float64 `json:"download_bps"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
	Throttled   int64   `json:"throttled"`
}

// Day presents c as day's traffic.
func (c DayCounts) Day(day string) Day {
	return Day{
		Day: day, BytesUp: c.BytesUp, BytesDown: c.BytesDown, UpkeepUp: c.UpkeepUp, UpkeepDown: c.UpkeepDown,
		UploadBps: rate(c.DataUp, c.DataUpNs), DownloadBps: rate(c.DataDown, c.DataDownNs),
		Requests: c.Requests, Errors: c.Errors, Throttled: c.Throttled,
	}
}

// TrafficRow is one account's counts on one day.
type TrafficRow struct {
	Account, Day string
	DayCounts
}

// TrafficStore keeps daily counts.
type TrafficStore interface {
	// AddTraffic adds each row's counts to what is kept for its account
	// and day, all or none.
	AddTraffic(ctx context.Context, rows []TrafficRow) error
	// TrafficOn returns every account's counts on day.
	TrafficOn(ctx context.Context, day string) (map[string]DayCounts, error)
}

// DayOf is t's UTC day, YYYY-MM-DD.
func DayOf(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// NewDaily makes an empty counter; now is the clock (nil for time.Now).
func NewDaily(now func() time.Time) *Daily {
	if now == nil {
		now = time.Now
	}
	return &Daily{now: now, saved: map[string]DayCounts{}, pending: map[dayKey]DayCounts{}}
}

// rollLocked starts a new day's saved counts when the UTC day has changed,
// and returns the day. The caller holds mu.
func (d *Daily) rollLocked() string {
	day := DayOf(d.now())
	if day != d.day {
		d.day, d.saved = day, map[string]DayCounts{}
	}
	return day
}

// Observe records one request, as Tracker.Observe does; upkeep says whether
// TritonDrive made it on its own.
func (d *Daily) Observe(account, op string, bytes int64, dur time.Duration, outcome string, upkeep bool) {
	if outcome == Canceled {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	k := dayKey{account, d.rollLocked()}
	c := d.pending[k]
	c.Requests++
	switch outcome {
	case Failed:
		c.Errors++
	case Throttled:
		c.Throttled++
	default:
		switch op {
		case "get":
			c.BytesDown += bytes
			if upkeep {
				c.UpkeepDown += bytes
			}
			if bytes >= DataRequest {
				c.DataDown += bytes
				c.DataDownNs += int64(dur)
			}
		case "put":
			c.BytesUp += bytes
			if upkeep {
				c.UpkeepUp += bytes
			}
			if bytes >= DataRequest {
				c.DataUp += bytes
				c.DataUpNs += int64(dur)
			}
		}
	}
	d.pending[k] = c
}

// Today returns account's counts so far today (UTC), saved or not.
func (d *Daily) Today(account string) DayCounts {
	d.mu.Lock()
	defer d.mu.Unlock()
	day := d.rollLocked()
	c := d.saved[account]
	c.Add(d.inflight[dayKey{account, day}])
	c.Add(d.pending[dayKey{account, day}])
	return c
}

// TodayBytes is Today in the terms Layer 1 budgets with: bytes moved up
// and down today, and the part of each that was upkeep.
func (d *Daily) TodayBytes(account string) (up, down, upkeepUp, upkeepDown int64) {
	c := d.Today(account)
	return c.BytesUp, c.BytesDown, c.UpkeepUp, c.UpkeepDown
}

// Unsaved returns account's counts not yet in the store, by day.
func (d *Daily) Unsaved(account string) map[string]DayCounts {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]DayCounts{}
	for _, m := range []map[dayKey]DayCounts{d.inflight, d.pending} {
		for k, c := range m {
			if k.account == account {
				sum := out[k.day]
				sum.Add(c)
				out[k.day] = sum
			}
		}
	}
	return out
}

// Load reads today's saved counts from st, so Today survives a restart.
// Call it before the first Flush.
func (d *Daily) Load(ctx context.Context, st TrafficStore) error {
	d.mu.Lock()
	day := d.rollLocked()
	d.mu.Unlock()
	saved, err := st.TrafficOn(ctx, day)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.day == day {
		d.saved = saved
	}
	return nil
}

// Flush adds the counts not yet saved to st. On failure they are kept for
// the next flush.
func (d *Daily) Flush(ctx context.Context, st TrafficStore) error {
	d.flushMu.Lock()
	defer d.flushMu.Unlock()
	d.mu.Lock()
	if len(d.pending) == 0 {
		d.mu.Unlock()
		return nil
	}
	d.inflight, d.pending = d.pending, map[dayKey]DayCounts{}
	rows := make([]TrafficRow, 0, len(d.inflight))
	for k, c := range d.inflight {
		rows = append(rows, TrafficRow{Account: k.account, Day: k.day, DayCounts: c})
	}
	d.mu.Unlock()

	err := st.AddTraffic(ctx, rows)

	d.mu.Lock()
	defer d.mu.Unlock()
	day := d.rollLocked()
	for k, c := range d.inflight {
		switch {
		case err != nil:
			p := d.pending[k]
			p.Add(c)
			d.pending[k] = p
		case k.day == day:
			s := d.saved[k.account]
			s.Add(c)
			d.saved[k.account] = s
		}
	}
	d.inflight = nil
	return err
}

// Forget drops an account's counts, after it is deleted.
func (d *Daily) Forget(account string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.saved, account)
	for k := range d.pending {
		if k.account == account {
			delete(d.pending, k)
		}
	}
}
