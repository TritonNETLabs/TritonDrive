package server

import (
	"bytes"
	"io"
	"testing"
)

// TestPoolFetchesAhead reads a file from start to end through the server,
// with a cache too small to hold it: the pool passes the reader's requests
// to fetch ahead down to the cache (ADR-0023), which fetches the next
// blocks before the reader reaches them.
func TestPoolFetchesAhead(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.CacheBytes = 8 << 10 })
	x.admin()
	x.pool(2)
	if _, err := x.s.CreateVolume(ctx, "v", "mirror", 0); err != nil {
		t.Fatal(err)
	}
	v, _ := x.s.Volume(ctx, "v")
	data := make([]byte, 64<<10)
	for i := range data {
		data[i] = byte(1 + i%251)
	}
	if err := v.WriteFile(ctx, "big", data, 0o644); err != nil {
		t.Fatal(err)
	}
	before := x.s.store.current().Cache.Stats()

	f, err := v.Open(ctx, "big")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(io.NewSectionReader(f, 0, int64(len(data))))
	f.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back: %v", err)
	}
	waitFor(t, "blocks fetched ahead and read", func() bool {
		st := x.s.store.current().Cache.Stats()
		return st.Prefetched > before.Prefetched && st.AheadUsed > before.AheadUsed
	})
	wantMetrics(t, scrape(t, x.s),
		`tritondrive_cache_events_total{event="prefetched"}`,
		`tritondrive_cache_events_total{event="ahead_used"}`,
		`tritondrive_cache_events_total{event="ahead_unused"}`,
		`tritondrive_cache_events_total{event="kept"}`,
		`tritondrive_cache_events_total{event="prefetch_skipped"}`,
		`tritondrive_pool_events_total{event="pack_read_whole"}`,
	)
}
