package server

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/gdrive"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/observability"
)

// TestAccountLimitsApplyAtOnce: daily limits and automatic rebalancing are
// saved and reach Layer 1 without reopening the pool; Google Drive accounts
// start with Google's limits (ADR-0037).
func TestAccountLimitsApplyAtOnce(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(3)
	for _, p := range x.s.Providers() {
		if p.ID == gdrive.Provider && (p.DailyUpload != 750<<30 || p.DailyDownload != 10<<40) {
			t.Fatalf("Drive's limits = %d up, %d down", p.DailyUpload, p.DailyDownload)
		}
	}
	before := x.s.store.current()
	up, auto := int64(5<<30), true
	if err := x.s.UpdateAccount(ctx, "disk1", AccountChange{DailyUpload: &up, AutoRebalance: &auto}); err != nil {
		t.Fatal(err)
	}
	if x.s.store.current() != before {
		t.Fatal("changing daily limits reopened the pool")
	}
	a, err := x.s.Account(ctx, "disk1")
	if err != nil || a.DailyUpload != 5<<30 || a.DailyDownload != 0 || !a.AutoRebalance {
		t.Fatalf("account = %+v, %v", a, err)
	}
	st, _ := before.Redundancy.Status(ctx)
	if b := st.Backends[0]; b.Name != "disk1" || b.Limits != (redundancy.Limits{Upload: 5 << 30}) || !b.AutoRebalance {
		t.Fatalf("Layer 1 sees %+v", b)
	}
	// Quota alone leaves the limits as they are.
	q := int64(1 << 40)
	if err := x.s.UpdateAccount(ctx, "disk1", AccountChange{Quota: &q}); err != nil {
		t.Fatal(err)
	}
	if a, _ := x.s.Account(ctx, "disk1"); a.Quota != 1<<40 || a.DailyUpload != 5<<30 || !a.AutoRebalance {
		t.Fatalf("after a quota = %+v", a)
	}
	st, _ = x.s.store.current().Redundancy.Status(ctx)
	if st.Backends[0].Limits.Upload != 5<<30 || !st.Backends[0].AutoRebalance {
		t.Fatalf("the reopened pool lost the limits: %+v", st.Backends[0])
	}
	neg := int64(-1)
	if err := x.s.UpdateAccount(ctx, "disk1", AccountChange{DailyDownload: &neg}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative limit: %v", err)
	}
	if err := x.s.UpdateAccount(ctx, "ghost", AccountChange{AutoRebalance: &auto}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing account: %v", err)
	}
}

// TestRefreshShowsThePoolANewSize: refreshing an account in the pool shows
// the pool its new size at once, not at the next usage refresh.
func TestRefreshShowsThePoolANewSize(t *testing.T) {
	var n atomic.Int64
	sized := Provider{ID: "memory", Label: "Memory", ReportsSize: true, Fields: []Field{{Key: "capacity", Kind: "text"}},
		Domain: func(map[string]string) (string, error) { return fmt.Sprintf("memory/%d", n.Add(1)), nil }}
	x := newFixture(t, func(c *Config) { c.ExtraProviders = []Provider{sized} })
	x.admin()
	names := []string{"m1", "m2", "m3"}
	for _, name := range names {
		if _, err := x.s.AddAccount(ctx, AccountRequest{Name: name, Provider: "memory", Settings: map[string]string{"capacity": "1073741824"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.s.CreatePool(ctx, "home", names); err != nil {
		t.Fatal(err)
	}
	st := x.s.store.current()
	b := st.Backends[0]
	for {
		w, ok := b.(interface{ Unwrap() backend.Backend })
		if !ok {
			break
		}
		b = w.Unwrap()
	}
	b.(*memory.Backend).SetCapacity(4 << 30) // the owner bought storage
	if _, err := x.s.RefreshAccount(ctx, st.Backends[0].Name()); err != nil {
		t.Fatal(err)
	}
	status, err := st.Redundancy.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, bs := range status.Backends {
		if bs.Name == st.Backends[0].Name() && bs.ProviderTotal != 4<<30 {
			t.Fatalf("after a refresh the pool sees %d bytes, want %d", bs.ProviderTotal, int64(4<<30))
		}
	}
}

// TestTrafficByDay: an account's daily traffic is kept across restarts and
// shown by UTC day, today's unsaved counts included.
func TestTrafficByDay(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.folder("disk1")
	x.clock.advance(time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC).Sub(x.clock.now()))
	daily := x.s.metrics.Daily
	daily.Observe("disk1", "put", 1000, time.Millisecond, observability.OK, false)
	x.clock.advance(2 * time.Hour) // 2026-11-30
	daily.Observe("disk1", "put", 300, time.Millisecond, observability.OK, true)
	x.reopen() // saves on close, and loads today's counts
	daily = x.s.metrics.Daily
	daily.Observe("disk1", "get", 70, time.Millisecond, observability.OK, false)
	if a, _ := x.s.Account(ctx, "disk1"); a.Today.Day != "2026-11-30" || a.Today.BytesUp != 300 || a.Today.UpkeepUp != 300 || a.Today.BytesDown != 70 {
		t.Fatalf("today = %+v", a.Today)
	}
	days, err := x.s.Traffic(ctx, "disk1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 3 || days[0].Day != "2026-11-28" || days[0].BytesUp != 0 || days[1].BytesUp != 1000 || days[2].BytesUp != 300 || days[2].BytesDown != 70 {
		t.Fatalf("traffic = %+v", days)
	}
	if _, err := x.s.Traffic(ctx, "disk1", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no days: %v", err)
	}
	if _, err := x.s.Traffic(ctx, "ghost", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing account: %v", err)
	}
	if err := x.s.DeleteAccount(ctx, "disk1"); err != nil {
		t.Fatal(err)
	}
	x.folder("disk1")
	if days, _ := x.s.Traffic(ctx, "disk1", 3); days[1].BytesUp != 0 || days[2].BytesUp != 0 {
		t.Fatalf("a new account of the same name has the old one's traffic: %+v", days)
	}
}

// TestRebalanceJob: the pool reports its space, and rebalancing runs as a
// job that can be stopped.
func TestRebalanceJob(t *testing.T) {
	x := newFixture(t)
	x.admin()
	if err := x.s.Rebalance(ctx); !errors.Is(err, ErrNoPool) {
		t.Fatalf("without a pool: %v", err)
	}
	x.pool(3)
	ps, err := x.s.PoolStatus(ctx)
	if err != nil || ps.Space == nil || ps.Space.Profile == "" || ps.Space.Rebalance != nil {
		t.Fatalf("space = %+v, %v", ps.Space, err)
	}
	if err := x.s.Rebalance(ctx); err != nil {
		t.Fatal(err)
	}
	x.waitJobs()
	ps, _ = x.s.PoolStatus(ctx)
	if r := ps.Space.Rebalance; r == nil || r.Running || r.Auto || r.Stopped != redundancy.StoppedBalanced || r.Finished == nil {
		t.Fatalf("after the job: %+v", r)
	}
	if err := x.s.StopRebalance(ctx); err != nil {
		t.Fatal(err)
	}
}
