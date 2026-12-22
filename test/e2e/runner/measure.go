package runner

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Ops are how long a client's operations took, one by one -- a file
// written, read or opened -- when the client times them itself.
type Ops []time.Duration

// Measure is one thing a scenario measured: what, over how much data, how
// long it took, and what the clouds did meanwhile.
type Measure struct {
	What    string  `json:"what"`
	Files   int     `json:"files,omitempty"`
	Bytes   int64   `json:"bytes,omitempty"`
	Seconds float64 `json:"seconds"`
	// Ops is how many operations were timed one by one, and P50, P95 and
	// P99 their percentiles, in seconds.
	Ops int     `json:"ops,omitempty"`
	P50 float64 `json:"p50,omitempty"`
	P95 float64 `json:"p95,omitempty"`
	P99 float64 `json:"p99,omitempty"`
	// IOPS and MiBps are fio's own figures, for its jobs.
	IOPS  float64 `json:"iops,omitempty"`
	MiBps float64 `json:"mib_per_second,omitempty"`
	Usage *Usage  `json:"usage,omitempty"`
}

// Usage is what the clouds did during a measure: requests and bytes to
// every cloud account, as cloudsim counted them, and faults it injected.
// Bytes down show a read came from the clouds, not TritonDrive's cache.
// Requests leave out deletes, counted apart: TritonDrive deletes released
// blocks in the background, an hour on, so the deletes during a measure
// are seldom its own.
type Usage struct {
	Requests  int64 `json:"cloud_requests"`
	Deletes   int64 `json:"cloud_deletes"`
	BytesUp   int64 `json:"cloud_bytes_up"`
	BytesDown int64 `json:"cloud_bytes_down"`
	Faults    int64 `json:"cloud_faults,omitempty"`
}

// percentiles sets the measure's per-operation figures, for two
// operations or more.
func (m *Measure) percentiles(ops Ops) {
	if len(ops) < 2 {
		return
	}
	s := slices.Clone(ops)
	slices.Sort(s)
	at := func(q float64) float64 {
		i := int(math.Ceil(q*float64(len(s)))) - 1
		return s[max(i, 0)].Seconds()
	}
	m.Ops, m.P50, m.P95, m.P99 = len(s), at(0.50), at(0.95), at(0.99)
}

// counters are cloudsim's counters at a moment, summed over the accounts.
type counters struct{ requests, deletes, up, down, faults int64 }

func (b *Bench) counters(ctx context.Context) counters {
	var c counters
	if clouds, err := b.CloudAccounts(ctx); err == nil {
		for _, a := range clouds {
			c.requests += a.Counters.Requests - a.Counters.Deletes
			c.deletes += a.Counters.Deletes
			c.up += a.Counters.BytesIn
			c.down += a.Counters.BytesOut
			for _, n := range a.Counters.Faults {
				c.faults += n
			}
		}
	}
	return c
}

// since is the usage between two moments.
func (c counters) since(before counters) *Usage {
	return &Usage{Requests: c.requests - before.requests, Deletes: c.deletes - before.deletes, BytesUp: c.up - before.up,
		BytesDown: c.down - before.down, Faults: c.faults - before.faults}
}

// SaveMetrics writes TritonDrive's /metrics to a file: the report keeps
// them as they stood at the end of the run. TritonDrive refreshes its
// pool's figures every 15 seconds, too seldom to tell one measure's.
func (b *Bench) SaveMetrics(ctx context.Context, file string) error {
	if b.MetricsToken == "" {
		return fmt.Errorf("no metrics token: run.sh sets E2E_METRICS_TOKEN")
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", b.URL+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+b.MetricsToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("/metrics: %s", resp.Status)
	}
	out, err := os.Create(file)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, resp.Body)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// Metric reads one of TritonDrive's metrics now, named without its
// "tritondrive_" prefix: a gauge's value, or a counter's samples added up
// over their labels.
func (b *Bench) Metric(ctx context.Context, name string) (float64, error) {
	if b.MetricsToken == "" {
		return 0, fmt.Errorf("no metrics token: run.sh sets E2E_METRICS_TOKEN")
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", b.URL+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+b.MetricsToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("/metrics: %s", resp.Status)
	}
	full := "tritondrive_" + name
	sum, found := 0.0, false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), full)
		if !ok || rest == "" || rest[0] != ' ' && rest[0] != '{' {
			continue
		}
		if i := strings.LastIndexByte(rest, '}'); i >= 0 {
			rest = rest[i+1:]
		}
		v, err := strconv.ParseFloat(strings.Fields(rest)[0], 64)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", full, err)
		}
		sum, found = sum+v, true
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("/metrics has no %s", full)
	}
	return sum, nil
}

// poolState is what the runner reads of /api/pool, which TritonDrive
// answers live.
type poolState struct {
	Exists bool `json:"exists"`
	// Packs is there once the pool is open.
	Packs *struct {
		WaitingBlocks int   `json:"waiting_blocks"`
		WaitingBytes  int64 `json:"waiting_bytes"`
	} `json:"packs"`
	// Changes is there while the records' changes go to the clouds as
	// they are made (ADR-0066).
	Changes *PoolChanges `json:"changes"`
}

// PoolChanges is whether the pool's latest changes are in the clouds yet
// (ADR-0066).
type PoolChanges struct {
	Saving    bool       `json:"saving"`
	Copies    int        `json:"copies"`
	Since     *time.Time `json:"since"`
	LastSaved *time.Time `json:"last_saved"`
	Error     string     `json:"error"`
}

// Settle waits until nothing waits to go up to the clouds: no small block
// waiting on TritonDrive's disk for its pack, and no change to the pool's
// records only on its disk (ADR-0066). Larger blocks go to the clouds
// before a write is acknowledged (the cache writes through). It returns
// how long that took.
func (b *Bench) Settle(ctx context.Context, within time.Duration) (time.Duration, error) {
	start := time.Now()
	for {
		var pool poolState
		err := b.API(ctx, "GET", "/api/pool", nil, &pool)
		if err == nil {
			if pool.Packs == nil {
				err = fmt.Errorf("the pool is not open")
			} else if pool.Packs.WaitingBlocks > 0 || pool.Packs.WaitingBytes > 0 {
				err = fmt.Errorf("%d blocks, %d bytes, still only on TritonDrive's disk", pool.Packs.WaitingBlocks, pool.Packs.WaitingBytes)
			} else if c := pool.Changes; c != nil && (!c.Saving || c.Since != nil) {
				err = fmt.Errorf("changes to the records still only on TritonDrive's disk: %+v", *c)
			} else {
				return time.Since(start), nil
			}
		}
		if time.Since(start) > within {
			return time.Since(start), fmt.Errorf("not everything in the clouds after %s: %w", within, err)
		}
		select {
		case <-ctx.Done():
			return time.Since(start), ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// RestartCold restarts TritonDrive with its block cache emptied, once
// everything is in the clouds, so the reads after it come from the clouds:
// it stops the container, empties the cache folder with a throwaway
// container of the same image, and starts it again. Clients must have
// unmounted first.
func (b *Bench) RestartCold(ctx context.Context) error {
	if _, err := b.Settle(ctx, 20*time.Minute); err != nil {
		return err
	}
	d, err := b.engine()
	if err != nil {
		return err
	}
	id, err := d.container(ctx, "tritond")
	if err != nil {
		return err
	}
	st, err := d.inspect(ctx, id)
	if err != nil {
		return err
	}
	if err := d.stop(ctx, id, 60*time.Second); err != nil {
		return err
	}
	if err := d.runWith(ctx, st.Image, id, []string{"rm", "-rf", "/var/lib/tritondrive/cache"}); err != nil {
		return fmt.Errorf("emptying the cache: %w", err)
	}
	if err := d.start(ctx, id, 3*time.Minute); err != nil {
		return err
	}
	return b.waitPoolOpen(ctx)
}

// Run is one scenario as it runs: its result, which the report gets
// whatever happens, and its measures.
type Run struct {
	B   *Bench
	T   *testing.T
	Ctx context.Context
	Res Result
}

// Start starts a scenario of a group for a client: its result goes to
// the report when it ends: passed, failed or skipped.
func (b *Bench) Start(t *testing.T, group, protocol, client string) *Run {
	t.Helper()
	r := &Run{B: b, T: t, Ctx: context.Background(), Res: Result{Scenario: t.Name(), Group: group, Protocol: protocol, Client: client}}
	t.Cleanup(func() {
		b.Results.Finish(t, r.Res)
	})
	return r
}

// Skipf skips the scenario; the report says why.
func (b *Bench) Skipf(t *testing.T, format string, args ...any) {
	t.Helper()
	why := b.Redact(fmt.Sprintf(format, args...))
	b.Results.Skip(t.Name(), why)
	t.Skip(why)
}

// Fatalf fails the scenario and ends it.
func (r *Run) Fatalf(format string, args ...any) {
	r.T.Helper()
	msg := r.B.Redact(fmt.Sprintf(format, args...))
	r.note(msg)
	r.T.Fatal(msg)
}

// Errorf fails the scenario and carries on.
func (r *Run) Errorf(format string, args ...any) {
	r.T.Helper()
	msg := r.B.Redact(fmt.Sprintf(format, args...))
	r.note(msg)
	r.T.Error(msg)
}

func (r *Run) note(msg string) {
	if r.Res.Error != "" {
		r.Res.Error += "\n"
	}
	r.Res.Error += msg
}

// Dir is a new empty local folder for the scenario.
func (r *Run) Dir(name string) string {
	d := filepath.Join(r.T.TempDir(), name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		r.Fatalf("%v", err)
	}
	return d
}

// Measure times fn, with what the clouds and the cache did meanwhile, and
// adds it to the result. An error fails the scenario.
func (r *Run) Measure(what string, files int, bytes int64, fn func() (Ops, error)) *Measure {
	r.T.Helper()
	before := r.B.counters(r.Ctx)
	start := time.Now()
	ops, err := fn()
	m := Measure{What: what, Files: files, Bytes: bytes, Seconds: time.Since(start).Seconds()}
	m.Usage = r.B.counters(r.Ctx).since(before)
	m.percentiles(ops)
	r.Res.Measures = append(r.Res.Measures, m)
	if err != nil {
		r.Fatalf("%s: %v", what, err)
	}
	return &r.Res.Measures[len(r.Res.Measures)-1]
}

// Record adds a measure made otherwise, such as fio's.
func (r *Run) Record(m Measure) { r.Res.Measures = append(r.Res.Measures, m) }

// RestartCold restarts TritonDrive with an empty cache (Bench.RestartCold).
func (r *Run) RestartCold() {
	r.T.Helper()
	if err := r.B.RestartCold(r.Ctx); err != nil {
		r.Fatalf("restarting TritonDrive with an empty cache: %v", err)
	}
}

// Settle measures how long until everything written is in the clouds.
func (r *Run) Settle(what string) {
	r.T.Helper()
	r.Measure(what, 0, 0, func() (Ops, error) {
		_, err := r.B.Settle(r.Ctx, 20*time.Minute)
		return nil, err
	})
}
