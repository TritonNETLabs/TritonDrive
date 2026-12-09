package observability

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
)

// trafficStore is a TrafficStore in memory; fail makes AddTraffic fail.
type trafficStore struct {
	mu   sync.Mutex
	rows map[dayKey]DayCounts
	fail error
}

func (s *trafficStore) AddTraffic(_ context.Context, rows []TrafficRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	if s.rows == nil {
		s.rows = map[dayKey]DayCounts{}
	}
	for _, r := range rows {
		c := s.rows[dayKey{r.Account, r.Day}]
		c.Add(r.DayCounts)
		s.rows[dayKey{r.Account, r.Day}] = c
	}
	return nil
}

func (s *trafficStore) TrafficOn(_ context.Context, day string) (map[string]DayCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]DayCounts{}
	for k, c := range s.rows {
		if k.day == day {
			out[k.account] = c
		}
	}
	return out, nil
}

func TestDailyCountsByUTCDay(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 23, 59, 0, 0, time.FixedZone("NZDT", 13*3600))}
	d := NewDaily(c.now)
	d.Observe("a", "put", 1<<20, time.Second, OK, false)
	d.Observe("a", "put", 2<<20, time.Second, OK, true)
	d.Observe("a", "get", 4<<20, 2*time.Second, OK, true)
	d.Observe("a", "get", 100, time.Millisecond, OK, false) // too small for speed
	d.Observe("a", "put", 1<<20, time.Second, Throttled, false)
	d.Observe("a", "put", 1<<20, time.Second, Failed, false)
	d.Observe("a", "get", 1<<20, time.Second, Canceled, false)
	d.Observe("a", "delete", 0, time.Millisecond, OK, true)

	got := d.Today("a")
	want := DayCounts{BytesUp: 3 << 20, BytesDown: 4<<20 + 100, UpkeepUp: 2 << 20, UpkeepDown: 4 << 20,
		DataUp: 3 << 20, DataUpNs: int64(2 * time.Second), DataDown: 4 << 20, DataDownNs: int64(2 * time.Second),
		Requests: 7, Errors: 1, Throttled: 1}
	if got != want {
		t.Fatalf("today = %+v, want %+v", got, want)
	}
	day := got.Day("2026-11-29")
	if day.UploadBps != float64(3<<20)/2 || day.DownloadBps != float64(4<<20)/2 {
		t.Fatalf("speeds = %v up, %v down", day.UploadBps, day.DownloadBps)
	}
	if up, down, ku, kd := d.TodayBytes("a"); up != 3<<20 || down != 4<<20+100 || ku != 2<<20 || kd != 4<<20 {
		t.Fatalf("today bytes = %d %d %d %d", up, down, ku, kd)
	}

	// 23:59 in New Zealand is 10:59 UTC: the UTC day changes 13 hours and
	// a minute on.
	c.advance(13 * time.Hour)
	if d.Today("a").BytesUp != 3<<20 {
		t.Fatal("the day changed before UTC midnight")
	}
	c.advance(time.Minute)
	if got := d.Today("a"); got != (DayCounts{}) {
		t.Fatalf("a new UTC day starts at %+v", got)
	}
	d.Observe("a", "put", 5, time.Millisecond, OK, false)
	unsaved := d.Unsaved("a")
	if len(unsaved) != 2 || unsaved["2026-11-29"].BytesUp != 3<<20 || unsaved["2026-11-30"].BytesUp != 5 {
		t.Fatalf("unsaved = %+v", unsaved)
	}
}

func TestDailyFlushAndLoad(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)}
	st := &trafficStore{}
	d := NewDaily(c.now)
	d.Observe("a", "put", 10, time.Millisecond, OK, false)
	d.Observe("b", "get", 20, time.Millisecond, OK, true)

	st.fail = errors.New("disk full")
	if err := d.Flush(ctx, st); err == nil {
		t.Fatal("flush hid the store's failure")
	}
	if d.Today("a").BytesUp != 10 || len(d.Unsaved("a")) != 1 {
		t.Fatal("a failed flush lost counts")
	}
	st.fail = nil
	if err := d.Flush(ctx, st); err != nil {
		t.Fatal(err)
	}
	if len(d.Unsaved("a")) != 0 || d.Today("a").BytesUp != 10 || d.Today("b").UpkeepDown != 20 {
		t.Fatalf("after flush: unsaved %v, today %+v %+v", d.Unsaved("a"), d.Today("a"), d.Today("b"))
	}
	d.Observe("a", "put", 1, time.Millisecond, OK, false)
	if err := d.Flush(ctx, st); err != nil {
		t.Fatal(err)
	}
	if st.rows[dayKey{"a", "2026-11-30"}].BytesUp != 11 || d.Today("a").BytesUp != 11 {
		t.Fatalf("stored %+v, today %+v", st.rows[dayKey{"a", "2026-11-30"}], d.Today("a"))
	}

	// A restart: today's counts come back from the store.
	d2 := NewDaily(c.now)
	if err := d2.Load(ctx, st); err != nil {
		t.Fatal(err)
	}
	d2.Observe("a", "put", 4, time.Millisecond, OK, false)
	if d2.Today("a").BytesUp != 15 || d2.Today("b").BytesDown != 20 {
		t.Fatalf("after a restart: %+v %+v", d2.Today("a"), d2.Today("b"))
	}
	d2.Forget("a")
	if d2.Today("a") != (DayCounts{}) {
		t.Fatal("a forgotten account kept its counts")
	}
}

func TestBackendCountsUpkeepApart(t *testing.T) {
	m := New(nil)
	b := m.Backend(memory.New("disk1", "domain/1"), "folder")
	if err := b.Put(ctx, "x", make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(backend.WithUpkeep(ctx), "y", make([]byte, 30)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get(backend.WithUpkeep(backend.WithUpkeep(ctx)), "x", 0, -1); err != nil {
		t.Fatal(err)
	}
	if c := m.Daily.Today("disk1"); c.BytesUp != 130 || c.UpkeepUp != 30 || c.BytesDown != 100 || c.UpkeepDown != 100 {
		t.Fatalf("today = %+v", c)
	}
	if backend.IsUpkeep(ctx) {
		t.Fatal("a plain context counts as upkeep")
	}
}
