package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/stack"
	"github.com/TritonNETLabs/TritonDrive/src/internal/observability"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Metrics returns the node's instruments.
func (s *Server) Metrics() *observability.Metrics { return s.metrics }

// ---- Speed tests ----------------------------------------------------------------------

const (
	// A speed test moves speedTestBlocks objects of speedTestBlock bytes
	// each way: a small block's size (ADR-0071), like much of the pool's
	// own traffic.
	speedTestBlock  = 4 << 20
	speedTestBlocks = 2
	speedTestStats  = 5
	speedTestTime   = 3 * time.Minute
	speedTestPrefix = "td/speedtest/"
	speedSetting    = "speedtest/"
)

// SpeedTest measures an account now: it uploads and downloads a few
// block-sized test objects under td/speedtest/, times some small requests,
// and deletes the objects. The result is kept, shown in the web
// application and exported to Prometheus. One test runs per account at a
// time.
func (s *Server) SpeedTest(ctx context.Context, name string) (observability.SpeedTest, error) {
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return observability.SpeedTest{}, err
	}
	settings, err := s.settingsOf(ctx, r)
	if err != nil {
		return observability.SpeedTest{}, err
	}
	mu, _ := s.speedTests.LoadOrStore(name, &sync.Mutex{})
	if !mu.(*sync.Mutex).TryLock() {
		return observability.SpeedTest{}, fmt.Errorf("%w: a speed test of %s is already running", ErrConflict, name)
	}
	defer mu.(*sync.Mutex).Unlock()

	b, err := backend.Open(ctx, backend.Config{Name: r.Name, Provider: r.Provider, Domain: r.Domain, Settings: settings,
		SaveSettings: s.saveSettings(r.Name)})
	if err != nil {
		return observability.SpeedTest{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	// Measured like the pool's traffic, so the test shows in the
	// account's recent figures too.
	b = s.metrics.Backend(b, r.Provider)
	tctx, cancel := context.WithTimeout(ctx, speedTestTime)
	defer cancel()
	res := runSpeedTest(backend.WithUpkeep(tctx), b)
	res.At = s.now().UTC()
	if res.Error != "" {
		s.log.Warn("speed test failed", "account", name, "err", res.Error)
	}
	raw, _ := json.Marshal(res)
	if err := s.setSetting(ctx, speedSetting+name, raw); err != nil {
		return res, err
	}
	s.metrics.SetSpeedTest(name, res)
	return res, nil
}

func runSpeedTest(ctx context.Context, b backend.Backend) observability.SpeedTest {
	var res observability.SpeedTest
	tag := make([]byte, 8)
	rand.Read(tag)
	data := make([]byte, speedTestBlock)
	rand.Read(data)
	var ids []backend.ObjectID
	for i := range speedTestBlocks {
		ids = append(ids, backend.ObjectID(fmt.Sprintf("%s%s-%d", speedTestPrefix, hex.EncodeToString(tag), i)))
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for _, id := range ids {
			b.Delete(dctx, id)
		}
	}()
	fail := func(stage string, err error) observability.SpeedTest {
		res.Error = fmt.Sprintf("%s: %v", stage, err)
		return res
	}
	start := time.Now()
	for _, id := range ids {
		if err := b.Put(ctx, id, data); err != nil {
			return fail("upload", err)
		}
	}
	up := time.Since(start)
	start = time.Now()
	for _, id := range ids {
		got, err := b.Get(ctx, id, 0, -1)
		if err != nil {
			return fail("download", err)
		}
		if len(got) != len(data) {
			return fail("download", fmt.Errorf("got %d bytes, want %d", len(got), len(data)))
		}
	}
	down := time.Since(start)
	var lat []time.Duration
	for range speedTestStats {
		start := time.Now()
		if _, err := b.Stat(ctx, ids[0]); err != nil {
			return fail("latency", err)
		}
		lat = append(lat, time.Since(start))
	}
	slices.Sort(lat)
	res.Bytes = int64(len(data) * len(ids))
	res.UploadBps = float64(res.Bytes) / up.Seconds()
	res.DownloadBps = float64(res.Bytes) / down.Seconds()
	res.Latency = lat[len(lat)/2].Seconds()
	return res
}

// loadSpeedTests restores the kept speed test results at start-up.
func (s *Server) loadSpeedTests(ctx context.Context) {
	rows, err := s.accountRows(ctx, allAccounts)
	if err != nil {
		return
	}
	for _, r := range rows {
		raw, ok, err := s.setting(ctx, speedSetting+r.Name)
		if err != nil || !ok {
			continue
		}
		var t observability.SpeedTest
		if json.Unmarshal(raw, &t) == nil {
			s.metrics.SetSpeedTest(r.Name, t)
		}
	}
}

// ---- The performance page ---------------------------------------------------------------

// AccountPerformance is how fast one account has been.
type AccountPerformance struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	InPool   bool   `json:"in_pool"`
	// Recent is the last 5 minutes, Hour the last 60; History has one
	// point per minute for the last hour, oldest first.
	Recent    observability.Window     `json:"recent"`
	Hour      observability.Window     `json:"hour"`
	History   []observability.Point    `json:"history"`
	SpeedTest *observability.SpeedTest `json:"speed_test,omitempty"`
}

// CachePerformance is the local cache's state.
type CachePerformance struct {
	Hits       uint64  `json:"hits"`
	Misses     uint64  `json:"misses"`
	HitRatio   float64 `json:"hit_ratio"` // since the node started; 0 without reads
	UsedBytes  int64   `json:"used_bytes"`
	MaxBytes   int64   `json:"max_bytes"`
	DirtyBytes int64   `json:"dirty_bytes"`
}

// Performance is the node's speed at a glance.
type Performance struct {
	Accounts []AccountPerformance `json:"accounts"`
	// Pool is block traffic between the files and the pool, cache hits
	// included: what people's reads and writes cost.
	Pool struct {
		Recent  observability.Window  `json:"recent"`
		Hour    observability.Window  `json:"hour"`
		History []observability.Point `json:"history"`
	} `json:"pool"`
	Cache *CachePerformance `json:"cache,omitempty"`
}

// Performance reports every account's recent speed, the pool's traffic and
// the cache.
func (s *Server) Performance(ctx context.Context) (Performance, error) {
	rows, err := s.accountRows(ctx, allAccounts)
	if err != nil {
		return Performance{}, err
	}
	tests := s.metrics.SpeedTests()
	var p Performance
	p.Accounts = []AccountPerformance{}
	for _, r := range rows {
		ap := AccountPerformance{Name: r.Name, Provider: r.Provider, InPool: r.InPool,
			Recent: s.metrics.Accounts.Window(r.Name, 5), Hour: s.metrics.Accounts.Window(r.Name, 60),
			History: s.metrics.Accounts.History(r.Name, 60)}
		if t, ok := tests[r.Name]; ok {
			ap.SpeedTest = &t
		}
		p.Accounts = append(p.Accounts, ap)
	}
	p.Pool.Recent, p.Pool.Hour = s.metrics.Pool.Window("pool", 5), s.metrics.Pool.Window("pool", 60)
	p.Pool.History = s.metrics.Pool.History("pool", 60)
	if st := s.store.current(); st != nil && st.Cache != nil {
		cs := st.Cache.Stats()
		c := &CachePerformance{Hits: cs.Hits, Misses: cs.Misses, UsedBytes: cs.UsedBytes, MaxBytes: s.cfg.CacheBytes, DirtyBytes: cs.DirtyBytes}
		if n := cs.Hits + cs.Misses; n > 0 {
			c.HitRatio = float64(cs.Hits) / float64(n)
		}
		p.Cache = c
	}
	return p, nil
}

// ---- Prometheus: the pool's state ---------------------------------------------------------

// poolCollector exports the pool's state when Prometheus scrapes. Layer 1's
// status sums the placement database, so it is cached briefly.
type poolCollector struct {
	s *Server

	mu   sync.Mutex
	at   time.Time
	st   *stack.Status
	lost int64 // lost blocks a file or snapshot still uses
	vols []volumeGauge
	err  error
}

type volumeGauge struct {
	name, profile string
	used, quota   int64
	fast          bool
	saves         vfs.SaveWaits
}

const poolStatusTTL = 15 * time.Second

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc(observability.Namespace+"_"+name, help, labels, nil)
}

var (
	poolUpDesc            = desc("pool_up", "1 when a storage pool is open.")
	nodeLockedDesc        = desc("node_locked", "1 while TritonDrive waits to be unlocked (ADR-0049).")
	poolLostDesc          = desc("pool_lost_blocks", "Blocks too few of whose shards are left to rebuild them, that a file or a snapshot still uses (ADR-0040).")
	accountProblemDesc    = desc("account_problem", "1 while an account refuses its credentials or does not answer, by kind (refused, unreachable) (ADR-0041).", "account", "kind")
	alertsDesc            = desc("alerts_total", "Alerts sent to a channel, and given up, since start-up, by result (sent, failed) (ADR-0050).", "result")
	poolBlocksDesc        = desc("pool_blocks", "Blocks stored in the pool.")
	poolLogicalDesc       = desc("pool_logical_bytes", "Bytes of encrypted blocks in the pool, before redundancy.")
	poolDegradedDesc      = desc("pool_degraded_blocks", "Blocks missing at least one copy or shard.")
	poolRepairDesc        = desc("pool_repair_queue_depth", "Blocks waiting for repair.")
	poolSnapshotDesc      = desc("pool_last_snapshot_timestamp_seconds", "When the pool's metadata was last snapshotted to the cloud.")
	poolScrubDesc         = desc("pool_last_scrub_timestamp_seconds", "When the last scrub finished, by kind (light, deep).", "kind")
	poolCountersDesc      = desc("pool_events_total", "Redundancy events since start-up, by event.", "event")
	accountStoredDesc     = desc("account_stored_bytes", "Bytes the pool stores in each account.", "account")
	accountShardsDesc     = desc("account_shards", "Shards the pool stores in each account.", "account")
	accountAvailDesc      = desc("account_available_bytes", "Room left for new shards in each account; -1 when unlimited.", "account")
	accountHealthyDesc    = desc("account_healthy", "0 when an account failed recently with a transient error.", "account")
	accountDrainingDesc   = desc("account_draining", "1 while an account is being drained.", "account")
	cacheEventsDesc       = desc("cache_events_total", "Local cache events since start-up, by event (hit, miss, eviction, corrupt_dropped, flushed, flush_error, backpressure_wait, lost_dirty, admit_error; fetching ahead: prefetched, kept, ahead_used, ahead_unused, prefetch_skipped; range_fetched: first reads that fetched only their range; after a sync: upload_canceled, held_uploaded).", "event")
	cacheBytesDesc        = desc("cache_bytes", "Local cache size, by state (used, dirty, waiting_for_pack, held, max). Dirty, waiting and held blocks are on this disk only; held ones, which nothing refers to any more, are not uploaded.", "state")
	cacheReadDesc         = desc("cache_read_bytes_total", "Bytes read from cached block files to answer hits. Compared with the pool's read bytes, how much the cache reads per byte it serves.")
	poolPacksDesc         = desc("pool_packs", "Packs of small blocks in the pool, by state (live, retired) (ADR-0022).", "state")
	poolPackBytesDesc     = desc("pool_pack_bytes", "Bytes of packs, and of the live pieces in them: the difference is deleted pieces' space, until compaction.", "kind")
	poolPiecesDesc        = desc("pool_pieces", "Small blocks stored inside packs.")
	volumeUsedDesc        = desc("volume_used_bytes", "Bytes of file content in each volume.", "volume", "profile")
	volumeQuotaDesc       = desc("volume_quota_bytes", "Each volume's size limit; 0 when unlimited.", "volume", "profile")
	saveWaitsDesc         = desc("save_waits_total", "Saves that waited for the accounts since start-up (ADR-0067), by volume and outcome: saved, or failed (not there within the time a save waits).", "volume", "outcome")
	saveWaitDesc          = desc("save_wait_seconds_total", "Time saves waited for the accounts since start-up, by volume.", "volume")
	accountUploadsDesc    = desc("account_uploads_at_once", "How many uploads each account takes at once now (ADR-0069): from 4, one more after as many taken in a row, to 16; half when it refuses one for sending too fast.", "account")
	accountPaceDesc       = desc("account_uploads_per_second", "How many uploads a second an account is held to, once it has refused some for sending too fast (ADR-0070): half what it took in the second before; a quarter more after a second's worth taken. Absent while it is not held.", "account")
	journalGapDesc        = desc("journal_gap_seconds", "The least time between batches of the pool's changes now (ADR-0068): 0.1 s, longer while accounts refuse uploads for sending too fast.")
	fastSavesDesc         = desc("volume_fast_saves", "1 if a volume has faster saves: they return before they are in the accounts (ADR-0067).", "volume")
	fileCommitsDesc       = desc("file_commits_total", "Commits of files' buffered writes, by cause: close, sync, full (more blocks buffered than a handle may hold), merge (logged writes merged into blocks), and the protocols' syncs (nfs-commit, nfs-stable, flush, fsync, pause).", "cause")
	fileBlocksDesc        = desc("file_blocks_committed_total", "Blocks files' commits stored, by cause and kind: full, tail (a file's last block, to its end), partial (bytes never written, zeros for now) and patched (written parts over the block's latest version). A tail or partial block written again is stored again.", "cause", "kind")
	fileReadBackDesc      = desc("file_blocks_read_back_total", "Blocks read back from a file's committed version to change part of them.")
	writeLogSyncsDesc     = desc("write_log_syncs_total", "Syncs the write log took instead of a commit (ADR-0054).")
	writeLogBytesDesc     = desc("write_log_written_bytes_total", "Bytes the write log took.")
	writeLogMergesDesc    = desc("write_log_merges_total", "Merges of logged writes into blocks, by outcome: ok, or failed (tried again).", "outcome")
	writeLogFsyncsDesc    = desc("write_log_fsyncs_total", "Fsyncs of the write log; syncs waiting at once share one.")
	writeLogPendingDesc   = desc("write_log_pending_bytes", "Bytes logged and not merged into blocks yet: on this node's disk alone.")
	writeLogDiskDesc      = desc("write_log_disk_bytes", "Bytes of the write log's segments on disk.")
	writeLogLostDesc      = desc("write_log_lost_blocks_total", "Blocks a merge could not read, lost or damaged in the pool; what was logged of them was dropped.")
	writeLogBrokenDesc    = desc("write_log_broken", "1 if the write log failed and takes no more: syncs commit as without it.")
	writeLogRecoveredDesc = desc("write_log_recovered_bytes", "Bytes read back from the write log at this start: synced, and not merged before the node stopped.")
	writeLogDroppedDesc   = desc("write_log_dropped_records", "Records read back from the write log at this start that went nowhere: their file was deleted, or its key no longer opens them.")
)

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{poolUpDesc, nodeLockedDesc, poolLostDesc, accountProblemDesc, alertsDesc, poolBlocksDesc, poolLogicalDesc, poolDegradedDesc, poolRepairDesc,
		poolSnapshotDesc, poolScrubDesc, poolCountersDesc, accountStoredDesc, accountShardsDesc, accountAvailDesc,
		accountHealthyDesc, accountDrainingDesc, cacheEventsDesc, cacheBytesDesc, cacheReadDesc, volumeUsedDesc, volumeQuotaDesc, saveWaitsDesc, saveWaitDesc, fastSavesDesc, journalGapDesc,
		accountUploadsDesc, accountPaceDesc, poolPacksDesc, poolPackBytesDesc, poolPiecesDesc, fileCommitsDesc, fileBlocksDesc, fileReadBackDesc,
		writeLogSyncsDesc, writeLogBytesDesc, writeLogMergesDesc, writeLogFsyncsDesc, writeLogPendingDesc, writeLogDiskDesc, writeLogLostDesc, writeLogBrokenDesc,
		writeLogRecoveredDesc, writeLogDroppedDesc} {
		ch <- d
	}
}

// collectWrites exports what files' commits stored. The counters are live:
// unlike the pool's status they cost nothing to read.
func (c *poolCollector) collectWrites(ch chan<- prometheus.Metric) {
	f, err := c.s.FS()
	if err != nil {
		return
	}
	cnt := func(d *prometheus.Desc, v uint64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), labels...)
	}
	ws := f.WriteStats()
	for cause, n := range ws.Commits {
		cnt(fileCommitsDesc, n, cause)
	}
	for cause, kinds := range ws.Blocks {
		for kind, n := range kinds {
			cnt(fileBlocksDesc, n, cause, kind)
		}
	}
	cnt(fileReadBackDesc, ws.ReadBack)
	if ls, ok := f.LogStats(); ok {
		gauge := func(d *prometheus.Desc, v float64) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v)
		}
		cnt(writeLogSyncsDesc, ls.Syncs)
		cnt(writeLogBytesDesc, ls.Written)
		cnt(writeLogMergesDesc, ls.Merges, "ok")
		cnt(writeLogMergesDesc, ls.Failed, "failed")
		cnt(writeLogFsyncsDesc, ls.Stats.Syncs)
		cnt(writeLogLostDesc, ls.LostBlocks)
		gauge(writeLogPendingDesc, float64(ls.Pending))
		gauge(writeLogDiskDesc, float64(ls.Bytes))
		broken := 0.0
		if ls.Broken != "" {
			broken = 1
		}
		gauge(writeLogBrokenDesc, broken)
		gauge(writeLogRecoveredDesc, float64(ls.Recovered))
		gauge(writeLogDroppedDesc, float64(ls.Lost))
	}
}

func (c *poolCollector) refresh() (*stack.Status, int64, []volumeGauge) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < poolStatusTTL {
		return c.st, c.lost, c.vols
	}
	c.at, c.st, c.lost, c.vols = time.Now(), nil, 0, nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st := c.s.store.current(); st != nil {
		if full, err := st.Status(ctx); err == nil {
			c.st = &full
			if full.LostBlocks > 0 {
				if c.lost, err = c.s.lostInUse(ctx, st); err != nil {
					c.lost = full.LostBlocks
				}
			}
		}
	}
	if f, err := c.s.FS(); err == nil {
		if vols, err := f.Volumes(ctx); err == nil {
			for _, v := range vols {
				c.vols = append(c.vols, volumeGauge{name: v.Name, profile: v.Profile, used: v.Used, quota: v.Quota, fast: v.FastSaves, saves: v.Saves})
			}
		}
	}
	return c.st, c.lost, c.vols
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	g := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	cnt := func(d *prometheus.Desc, v uint64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), labels...)
	}
	c.collectWrites(ch)
	g(nodeLockedDesc, boolf(c.s.Locked()))
	cnt(alertsDesc, c.s.alerts.sent.Load(), "sent")
	cnt(alertsDesc, c.s.alerts.failed.Load(), "failed")
	st, lost, vols := c.refresh()
	if st == nil {
		g(poolUpDesc, 0)
		return
	}
	g(poolUpDesc, 1)
	g(poolLostDesc, float64(lost))
	g(poolBlocksDesc, float64(st.Blocks))
	g(poolLogicalDesc, float64(st.LogicalBytes))
	g(poolDegradedDesc, float64(st.DegradedBlocks))
	g(poolRepairDesc, float64(st.RepairQueueDepth))
	if st.LastSnapshot != nil {
		g(poolSnapshotDesc, float64(st.LastSnapshot.Unix()))
	}
	if r := st.LastLightScrub; r != nil {
		g(poolScrubDesc, float64(r.Finished.Unix()), "light")
	}
	if r := st.LastDeepScrub; r != nil {
		g(poolScrubDesc, float64(r.Finished.Unix()), "deep")
	}
	g(poolPacksDesc, float64(st.Packs-st.RetiredPacks), "live")
	g(poolPacksDesc, float64(st.RetiredPacks), "retired")
	g(poolPackBytesDesc, float64(st.PackBytes), "pack")
	g(poolPackBytesDesc, float64(st.PieceBytes), "live")
	g(poolPiecesDesc, float64(st.Pieces))
	if cur := c.s.store.current(); cur != nil {
		if j := cur.JournalStatus(); j != nil {
			g(journalGapDesc, j.Gap.Seconds())
		}
	}
	k := st.Counters
	for ev, v := range map[string]uint64{
		"degraded_write": k.DegradedWrites, "reconstructed_read": k.ReconstructedReads, "throttled_read": k.ThrottledReads, "corrupt_shard": k.CorruptShards,
		"shard_rebuilt": k.ShardsRebuilt, "shard_moved": k.ShardsMoved, "repair_dropped": k.RepairsDropped, "unrecoverable": k.Unrecoverable,
		"pack_written": k.PacksWritten, "piece_packed": k.PiecesPacked, "piece_moved": k.PiecesMoved, "pack_purged": k.PacksPurged,
		"pack_read_whole": k.PacksReadWhole, "pack_read_shared": k.PackReadsShared, "piece_rescued": k.PiecesRescued,
	} {
		cnt(poolCountersDesc, v, ev)
	}
	for _, b := range st.Backends {
		g(accountStoredDesc, float64(b.Bytes), b.Name)
		g(accountShardsDesc, float64(b.Shards), b.Name)
		g(accountAvailDesc, float64(b.Available), b.Name)
		g(accountHealthyDesc, boolf(b.Healthy), b.Name)
		g(accountDrainingDesc, boolf(b.Draining), b.Name)
		if b.UploadsAtOnce > 0 {
			g(accountUploadsDesc, float64(b.UploadsAtOnce), b.Name)
		}
		if b.UploadsPerSecond > 0 {
			g(accountPaceDesc, b.UploadsPerSecond, b.Name)
		}
		for _, kind := range []string{redundancy.ProblemRefused, redundancy.ProblemUnreachable} {
			g(accountProblemDesc, boolf(b.Problem != nil && b.Problem.Kind == kind), b.Name, kind)
		}
	}
	if cs := st.Cache; cs != nil {
		for ev, v := range map[string]uint64{
			"hit": cs.Hits, "miss": cs.Misses, "eviction": cs.Evictions, "corrupt_dropped": cs.CorruptDropped,
			"flushed": cs.Flushed, "flush_error": cs.FlushErrors, "backpressure_wait": cs.BackpressureWaits,
			"lost_dirty": cs.LostDirty, "admit_error": cs.AdmitErrors,
			"prefetched": cs.Prefetched, "kept": cs.Kept, "ahead_used": cs.AheadUsed, "ahead_unused": cs.AheadUnused,
			"prefetch_skipped": cs.PrefetchSkipped, "range_fetched": cs.RangeFetched,
			"upload_canceled": cs.Canceled, "held_uploaded": cs.HeldUploaded,
		} {
			cnt(cacheEventsDesc, v, ev)
		}
		g(cacheBytesDesc, float64(cs.UsedBytes), "used")
		g(cacheBytesDesc, float64(cs.DirtyBytes), "dirty")
		g(cacheBytesDesc, float64(cs.WaitingBytes), "waiting_for_pack")
		g(cacheBytesDesc, float64(cs.HeldBytes), "held")
		g(cacheBytesDesc, float64(c.s.cfg.CacheBytes), "max")
		cnt(cacheReadDesc, cs.ReadBytes)
	}
	for _, v := range vols {
		g(volumeUsedDesc, float64(v.used), v.name, v.profile)
		g(volumeQuotaDesc, float64(v.quota), v.name, v.profile)
		cnt(saveWaitsDesc, v.saves.Saves-v.saves.Failed, v.name, "saved")
		cnt(saveWaitsDesc, v.saves.Failed, v.name, "failed")
		ch <- prometheus.MustNewConstMetric(saveWaitDesc, prometheus.CounterValue, v.saves.Waited.Seconds(), v.name)
		fast := 0.0
		if v.fast {
			fast = 1
		}
		g(fastSavesDesc, fast, v.name)
	}
}

func boolf(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
