// Package stack assembles Layer 1 -- backends, redundancy and cache -- into
// the storage pool that Layer 2 talks to, and runs the pool's lifecycle:
// create, open, import on new hardware, metadata snapshots and maintenance.
//
//	cache (L1c)  ->  redundancy (L1b)  ->  backends (L1a, one per provider account)
//	                     |                      |
//	               placements.db  <-- snapshots, superblock (pool package)
//
// Backends are built through the provider registry (OpenBackends), so any
// driver that has registered itself can be named in configuration.
package stack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

// Config describes a pool.
type Config struct {
	// PoolName is a human-readable name, recorded in the superblock.
	PoolName string

	// Backends are the provider accounts, opened through the registry by
	// OpenBackends. Their Quota and Drain fields are pool settings.
	Backends []backend.Config

	// Profiles and DefaultProfile are the durability policies. Import may
	// leave them empty to adopt the ones recorded in the superblock.
	Profiles       []redundancy.Profile
	DefaultProfile string

	// PlacementDB is where the placement records live, in the placement
	// driver's terms: for the default SQLite driver, a file path. Required.
	PlacementDB string

	// PlacementDriver names the placement store driver
	// (redundancy.PlacementDriverNamed); default "sqlite".
	PlacementDriver string

	// WorkDir is a local directory for temporary files, such as snapshots
	// on their way to the cloud. Default: the directory of PlacementDB.
	WorkDir string

	// VerifyRangeReads, see redundancy.Options.
	VerifyRangeReads bool

	// Retry is applied to every backend by OpenBackends. The zero value
	// uses backend.DefaultRetryPolicy; Attempts 1 disables retrying.
	Retry backend.RetryPolicy

	// Uploads tunes each backend's limit on uploads at once (ADR-0069).
	Uploads backend.UploadLimits

	// Cache configures the local cache. Nil runs without one.
	Cache *cache.Options

	// KeepSnapshots is how many metadata snapshots stay in the pool. Default 2.
	KeepSnapshots int

	// WrapBackend, if set, wraps each backend OpenBackends opens, inside
	// the retry wrapper: the daemon measures every request this way.
	WrapBackend func(backend.Config, backend.Backend) backend.Backend

	// WrapPlacements, if set, wraps the placement store when it opens.
	WrapPlacements func(redundancy.DurablePlacementStore) redundancy.DurablePlacementStore

	// Traffic and Reserve, see redundancy.Options (ADR-0037). The
	// backends' daily limits and automatic rebalancing are pool settings
	// in Backends.
	Traffic redundancy.Traffic
	Reserve func(total int64) int64

	// OpenRecords opens the journal's sealed batches (JournalOptions.Seal)
	// on Import. Nil: Import restores the snapshot alone (ADR-0066).
	OpenRecords func(ctx context.Context, sealed []byte) ([]byte, error)

	// Journal says a journal will keep the pool's records (RunJournal): a
	// save waits for one to run, and for its batches (ADR-0067). Without
	// it, a save waits for its blocks alone.
	Journal bool
}

// snapshotFlushWait bounds how long a snapshot waits for the cache's
// waiting blocks to upload.
const snapshotFlushWait = 2 * time.Minute

// Meta keys in the placement database.
const (
	metaPoolID    = "pool.id"
	metaPoolName  = "pool.name"
	metaCreated   = "pool.created"
	metaSBGen     = "pool.superblock_generation"
	metaSnapshots = "pool.snapshots"
)

// Stack is an assembled, open pool. It is a blockstore.BlockStore; the
// layers are exposed for the daemon's maintenance, metrics and tools.
type Stack struct {
	blockstore.BlockStore

	PoolID     string
	Name       string
	Backends   []backend.Backend
	Redundancy *redundancy.Store
	Cache      *cache.Cache // nil when running without a cache
	Vault      *pool.Vault

	cfg        Config
	profiles   []redundancy.Profile
	defaultPr  string
	placements redundancy.DurablePlacementStore
	snapMu     sync.Mutex

	// The journal while it runs (ADR-0066), and its asks for a snapshot,
	// which maintenance takes. jnew is closed when jr changes; closed,
	// when the stack closes.
	jmu        sync.Mutex
	jr         *journal
	jnew       chan struct{}
	closed     chan struct{}
	closeOnce  sync.Once
	snapWanted chan struct{}
}

// watchPlacements has the changes to the placement database watched, for
// the journal (ADR-0066): it must be called before the database opens.
// Only the SQLite driver keeps its placements in a file to watch.
func watchPlacements(cfg Config) {
	if cfg.PlacementDriver == "" || cfg.PlacementDriver == "sqlite" {
		sqlitedb.Watched(cfg.PlacementDB)
	}
}

// placementDriver returns the configured placement driver.
func placementDriver(cfg Config) (redundancy.PlacementDriver, error) {
	if cfg.PlacementDB == "" {
		return redundancy.PlacementDriver{}, fmt.Errorf("layer 1: no placement database location")
	}
	d, err := redundancy.PlacementDriverNamed(cfg.PlacementDriver)
	if err != nil {
		return d, fmt.Errorf("layer 1: %w", err)
	}
	if wrap := cfg.WrapPlacements; wrap != nil {
		open := d.Open
		d.Open = func(ctx context.Context, location string) (redundancy.DurablePlacementStore, error) {
			s, err := open(ctx, location)
			if err != nil {
				return nil, err
			}
			return wrap(s), nil
		}
	}
	return d, nil
}

// workDir is where temporary files go.
func (c Config) workDir() string {
	if c.WorkDir != "" {
		return c.WorkDir
	}
	return filepath.Dir(c.PlacementDB)
}

// OpenBackends opens every configured backend through the provider registry
// and wraps it in the retry policy, and in a limit on its uploads at once
// that adjusts itself to its refusals (ADR-0069) -- inside the retries, so
// that it sees each attempt.
func OpenBackends(ctx context.Context, cfg Config) ([]backend.Backend, error) {
	var out []backend.Backend
	for _, bc := range cfg.Backends {
		b, err := backend.Open(ctx, bc)
		if err != nil {
			return nil, fmt.Errorf("layer 1: %w", err)
		}
		if cfg.WrapBackend != nil {
			b = cfg.WrapBackend(bc, b)
		}
		b = backend.LimitUploads(b, cfg.Uploads)
		out = append(out, backend.WithRetry(b, cfg.Retry))
	}
	return out, nil
}

// Create makes a new pool over backends: a fresh pool id, an empty placement
// database, and a superblock on every backend. It refuses a placement
// database that already belongs to a pool.
func Create(ctx context.Context, cfg Config, backends []backend.Backend) (*Stack, error) {
	drv, err := placementDriver(cfg)
	if err != nil {
		return nil, err
	}
	watchPlacements(cfg)
	pl, err := drv.Open(ctx, cfg.PlacementDB)
	if err != nil {
		return nil, fmt.Errorf("layer 1: %w", err)
	}
	removeDB := func(string) { drv.Remove(ctx, cfg.PlacementDB) }
	if id, ok, _ := pl.GetMeta(ctx, metaPoolID); ok {
		pl.Close()
		return nil, fmt.Errorf("layer 1: %s already holds pool %s; use Open", cfg.PlacementDB, id)
	}
	id := pool.NewID()
	for k, v := range map[string]string{
		metaPoolID: id, metaPoolName: cfg.PoolName, metaCreated: time.Now().UTC().Format(time.RFC3339Nano),
	} {
		if v == "" {
			continue
		}
		if err := pl.SetMeta(ctx, k, v); err != nil {
			pl.Close()
			return nil, fmt.Errorf("layer 1: %w", err)
		}
	}
	s, err := assemble(ctx, cfg, backends, pl, id, cfg.Profiles, cfg.DefaultProfile)
	if err != nil {
		pl.Close()
		removeDB(cfg.PlacementDB)
		return nil, err
	}
	if err := s.writeSuperblock(ctx, nil); err != nil {
		s.Close()
		removeDB(cfg.PlacementDB)
		return nil, fmt.Errorf("layer 1: create pool: %w", err)
	}
	return s, nil
}

// Open opens an existing pool from its placement database. If the
// configuration's backends or profiles differ from the superblock, a new
// superblock is written; that is best effort, so Open works while providers
// are unreachable.
func Open(ctx context.Context, cfg Config, backends []backend.Backend) (*Stack, error) {
	drv, err := placementDriver(cfg)
	if err != nil {
		return nil, err
	}
	if ok, err := drv.Exists(ctx, cfg.PlacementDB); err != nil || !ok {
		return nil, fmt.Errorf("layer 1: no placement database at %s; use Create or Import (%v)", cfg.PlacementDB, err)
	}
	watchPlacements(cfg)
	pl, err := drv.Open(ctx, cfg.PlacementDB)
	if err != nil {
		return nil, fmt.Errorf("layer 1: %w", err)
	}
	id, ok, err := pl.GetMeta(ctx, metaPoolID)
	if err != nil || !ok {
		pl.Close()
		return nil, fmt.Errorf("layer 1: %s holds no pool; use Create or Import", cfg.PlacementDB)
	}
	s, err := assemble(ctx, cfg, backends, pl, id, cfg.Profiles, cfg.DefaultProfile)
	if err != nil {
		pl.Close()
		return nil, err
	}
	s.syncSuperblock(ctx)
	return s, nil
}

// ImportReport describes what Import found and restored.
type ImportReport struct {
	PoolID string
	Name   string
	// Snapshot is the metadata snapshot restored, nil if the pool had none.
	Snapshot *pool.SnapshotRef
	// Recovered is the scan for blocks written after the snapshot (or all
	// blocks, when there was no snapshot).
	Recovered redundancy.RecoverReport
	// Attachments names the snapshot parts other than the placement
	// database, for Layer 3 to fetch with RestoreAttachment.
	Attachments []string
	// Journal is what Import made of the changes after the snapshot
	// (ADR-0066): nil when the snapshot names no journal, or Config has no
	// OpenRecords. Layer 3 applies its parts' with ApplyJournal.
	Journal *JournalReport

	batches []*batch
}

// Import brings an existing pool onto new hardware from the cloud alone:
// it finds the pool's superblock (poolID may be empty when the backends hold
// exactly one pool), restores the latest metadata snapshot as the placement
// database, then scans the backends for blocks written after the snapshot.
// cfg.PlacementDB must not exist. Profiles left empty in cfg are taken from
// the superblock.
func Import(ctx context.Context, cfg Config, backends []backend.Backend, poolID string) (*Stack, ImportReport, error) {
	var rep ImportReport
	drv, err := placementDriver(cfg)
	if err != nil {
		return nil, rep, err
	}
	if ok, err := drv.Exists(ctx, cfg.PlacementDB); err != nil || ok {
		return nil, rep, fmt.Errorf("layer 1: %s already exists; Import only fills an empty location (%v)", cfg.PlacementDB, err)
	}
	if poolID == "" {
		ids, err := pool.Discover(ctx, backends)
		if err != nil {
			return nil, rep, fmt.Errorf("layer 1: discover pools: %w", err)
		}
		if len(ids) != 1 {
			return nil, rep, fmt.Errorf("layer 1: %w: found %d pools %v; name the one to import", pool.ErrNoPool, len(ids), ids)
		}
		poolID = ids[0]
	}
	vault := pool.NewVault(poolID, backends)
	sb, err := vault.ReadSuperblock(ctx)
	if err != nil {
		return nil, rep, fmt.Errorf("layer 1: import: %w", err)
	}
	rep.PoolID, rep.Name = poolID, sb.Name

	if sb.Snapshot != nil {
		dir, err := os.MkdirTemp(cfg.workDir(), ".restoring-")
		if err != nil {
			return nil, rep, fmt.Errorf("layer 1: import: %w", err)
		}
		defer os.RemoveAll(dir)
		tmp := filepath.Join(dir, "placements.db")
		if err := vault.RestorePart(ctx, *sb.Snapshot, "placements", tmp); err != nil {
			return nil, rep, fmt.Errorf("layer 1: import: %w", err)
		}
		// The changes made after the snapshot, as far as they reached the
		// accounts (ADR-0066). Whatever goes wrong with them, the snapshot
		// alone still imports.
		if cfg.OpenRecords != nil {
			rep.Journal, rep.batches = importJournal(ctx, vault, *sb.Snapshot, dir, cfg.OpenRecords)
			if err := rep.ApplyJournal(ctx, "placements", tmp); err != nil {
				// Then no part takes the changes: Layer 3's records would
				// name blocks the placements lack. Blocks stored since are
				// found by the scan below, and left to Layer 3.
				rep.Journal.Stopped, rep.Journal.Batches, rep.Journal.Through = err.Error(), 0, sb.Snapshot.Taken
				rep.batches = nil
			}
		}
		if err := drv.Install(ctx, cfg.PlacementDB, tmp); err != nil {
			return nil, rep, fmt.Errorf("layer 1: import: %w", err)
		}
		rep.Snapshot = sb.Snapshot
		for _, p := range sb.Snapshot.Parts {
			if p.Name != "placements" && p.Name != journalPart {
				rep.Attachments = append(rep.Attachments, p.Name)
			}
		}
	}
	watchPlacements(cfg)
	pl, err := drv.Open(ctx, cfg.PlacementDB)
	if err != nil {
		return nil, rep, fmt.Errorf("layer 1: %w", err)
	}
	meta := map[string]string{metaPoolID: poolID, metaPoolName: sb.Name, metaCreated: sb.Created.Format(time.RFC3339Nano),
		metaSBGen: fmt.Sprint(sb.Generation)}
	if sb.Snapshot != nil {
		raw, _ := json.Marshal([]pool.SnapshotRef{*sb.Snapshot})
		meta[metaSnapshots] = string(raw)
	}
	for k, v := range meta {
		if err := pl.SetMeta(ctx, k, v); err != nil {
			pl.Close()
			return nil, rep, err
		}
	}
	profiles, def := cfg.Profiles, cfg.DefaultProfile
	if len(profiles) == 0 {
		profiles, def = sb.Profiles, sb.DefaultProfile
	}
	if cfg.PoolName == "" {
		cfg.PoolName = sb.Name
	}
	s, err := assemble(ctx, cfg, backends, pl, poolID, profiles, def)
	if err != nil {
		pl.Close()
		return nil, rep, err
	}
	if rep.Recovered, err = s.Redundancy.RecoverPlacements(ctx); err != nil {
		s.Close()
		return nil, rep, fmt.Errorf("layer 1: import: %w", err)
	}
	s.syncSuperblock(ctx)
	return s, rep, nil
}

func assemble(ctx context.Context, cfg Config, backends []backend.Backend, pl redundancy.DurablePlacementStore,
	poolID string, profiles []redundancy.Profile, def string) (*Stack, error) {
	quotas := map[string]int64{}
	limits := map[string]redundancy.Limits{}
	var draining, auto []string
	for _, bc := range cfg.Backends {
		if bc.Quota > 0 {
			quotas[bc.Name] = bc.Quota
		}
		if bc.Drain {
			draining = append(draining, bc.Name)
		}
		if bc.DailyUpload > 0 || bc.DailyDownload > 0 {
			limits[bc.Name] = redundancy.Limits{Upload: bc.DailyUpload, Download: bc.DailyDownload}
		}
		if bc.AutoRebalance {
			auto = append(auto, bc.Name)
		}
	}
	red, err := redundancy.New(ctx, redundancy.Options{
		PoolID:           poolID,
		Backends:         backends,
		Quotas:           quotas,
		Draining:         draining,
		Limits:           limits,
		AutoRebalance:    auto,
		Traffic:          cfg.Traffic,
		Reserve:          cfg.Reserve,
		Profiles:         profiles,
		DefaultProfile:   def,
		Placements:       pl,
		VerifyRangeReads: cfg.VerifyRangeReads,
	})
	if err != nil {
		return nil, fmt.Errorf("layer 1: %w", err)
	}
	name := cfg.PoolName
	if name == "" {
		name, _, _ = pl.GetMeta(ctx, metaPoolName)
	}
	s := &Stack{
		BlockStore: red, PoolID: poolID, Name: name, Backends: backends, Redundancy: red,
		Vault: pool.NewVault(poolID, backends), cfg: cfg, profiles: profiles, defaultPr: def, placements: pl,
		snapWanted: make(chan struct{}, 1), jnew: make(chan struct{}), closed: make(chan struct{}),
	}
	if cfg.Cache != nil {
		c, err := cache.New(*cfg.Cache, red)
		if err != nil {
			return nil, fmt.Errorf("layer 1: %w", err)
		}
		s.Cache = c
		s.BlockStore = c
	}
	return s, nil
}

// ---- Superblock ------------------------------------------------------------

func (s *Stack) superblock(snap *pool.SnapshotRef) pool.Superblock {
	sb := pool.Superblock{Name: s.Name, Profiles: s.profiles, DefaultProfile: s.defaultPr, Snapshot: snap}
	if v, ok, _ := s.placements.GetMeta(context.Background(), metaCreated); ok {
		sb.Created, _ = time.Parse(time.RFC3339Nano, v)
	}
	providers := map[string]string{}
	for _, bc := range s.cfg.Backends {
		providers[bc.Name] = bc.Provider
	}
	for _, b := range s.Backends {
		sb.Backends = append(sb.Backends, pool.BackendRef{Name: b.Name(), Provider: providers[b.Name()], Domain: b.Domain()})
	}
	return sb
}

// nextGeneration is one past the newest superblock generation known locally
// or on any backend.
func (s *Stack) nextGeneration(ctx context.Context) uint64 {
	var gen uint64
	if v, ok, _ := s.placements.GetMeta(ctx, metaSBGen); ok {
		fmt.Sscan(v, &gen)
	}
	if sb, err := s.Vault.ReadSuperblock(ctx); err == nil && sb.Generation > gen {
		gen = sb.Generation
	}
	return gen + 1
}

func (s *Stack) latestSnapshot(ctx context.Context) *pool.SnapshotRef {
	list := s.snapshots(ctx)
	if len(list) == 0 {
		return nil
	}
	return &list[len(list)-1]
}

func (s *Stack) snapshots(ctx context.Context) []pool.SnapshotRef {
	var list []pool.SnapshotRef
	if v, ok, _ := s.placements.GetMeta(ctx, metaSnapshots); ok {
		json.Unmarshal([]byte(v), &list)
	}
	return list
}

// writeSuperblock writes a new superblock generation, pointing at snap or,
// when nil, at the latest snapshot already recorded.
func (s *Stack) writeSuperblock(ctx context.Context, snap *pool.SnapshotRef) error {
	if snap == nil {
		snap = s.latestSnapshot(ctx)
	}
	sb := s.superblock(snap)
	sb.Generation = s.nextGeneration(ctx)
	if snap != nil && snap.Generation > sb.Generation {
		sb.Generation = snap.Generation
	}
	if err := s.Vault.WriteSuperblock(ctx, sb); err != nil {
		return err
	}
	return s.placements.SetMeta(ctx, metaSBGen, fmt.Sprint(sb.Generation))
}

// syncSuperblock rewrites the superblock if the configuration changed since
// it was written. Best effort.
func (s *Stack) syncSuperblock(ctx context.Context) {
	cur, err := s.Vault.ReadSuperblock(ctx)
	want := s.superblock(s.latestSnapshot(ctx))
	if err == nil && cur.Name == want.Name && cur.DefaultProfile == want.DefaultProfile &&
		reflect.DeepEqual(cur.Backends, want.Backends) && reflect.DeepEqual(cur.Profiles, want.Profiles) {
		return
	}
	s.writeSuperblock(ctx, nil)
}

// Superblock returns the newest superblock on the backends.
func (s *Stack) Superblock(ctx context.Context) (pool.Superblock, error) {
	return s.Vault.ReadSuperblock(ctx)
}

// Rename gives the pool another name: a new superblock generation on the
// backends, then the placement database. Like every superblock it must
// reach a majority of the backends, or the old name stays; backends that
// missed it catch up at the next superblock, such as the next snapshot.
func (s *Stack) Rename(ctx context.Context, name string) error {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	old := s.Name
	s.Name = name
	if err := s.writeSuperblock(ctx, nil); err != nil {
		// The few backends that took the new name would show it, as the
		// newest generation, until the next superblock: give them the old
		// name again now. Best effort.
		s.Name = old
		s.writeSuperblock(context.WithoutCancel(ctx), nil)
		return fmt.Errorf("layer 1: rename pool: %w", err)
	}
	s.cfg.PoolName = name
	if err := s.placements.SetMeta(ctx, metaPoolName, name); err != nil {
		return fmt.Errorf("layer 1: rename pool: %w", err)
	}
	return nil
}

// WriteKeys keeps the control plane's key slot table, generation gen, with
// the pool on every backend (ADR-0044).
func (s *Stack) WriteKeys(ctx context.Context, gen uint64, raw []byte) error {
	return s.Vault.WriteKeys(ctx, gen, raw)
}

// ReadKeys returns the newest key slot table kept with the pool.
func (s *Stack) ReadKeys(ctx context.Context) (gen uint64, raw []byte, err error) {
	return s.Vault.ReadKeys(ctx)
}

// ---- Snapshots -------------------------------------------------------------

// Attach captures Layer 3's databases for a snapshot: snapshot part name
// to local file, and a cleanup for once the snapshot is done.
type Attach func(ctx context.Context) (files map[string]string, cleanup func(), err error)

// Snapshot takes a metadata snapshot: a consistent copy of the placement
// database plus attachments -- name to local file, such as Layer 3's own
// database -- compressed and replicated to every backend, then recorded in a
// new superblock generation. Layer 3 must capture its attachments before
// calling, so they never refer to a block the placement copy lacks.
// Snapshots beyond KeepSnapshots are deleted. A snapshot taken so names no
// journal (ADR-0066); SnapshotWith takes one that does.
func (s *Stack) Snapshot(ctx context.Context, attachments map[string]string) (pool.SnapshotRef, error) {
	return s.snapshot(ctx, func(context.Context) (map[string]string, func(), error) { return attachments, nil, nil }, false)
}

// SnapshotWith takes a metadata snapshot as Snapshot does, with attach
// capturing Layer 3's databases at the right moment: inside a cycle of
// the journal, if one runs, so the snapshot names the batches that follow
// it (ADR-0066). It holds back cancels from the copies until the blocks
// they name are uploaded (ADR-0035).
func (s *Stack) SnapshotWith(ctx context.Context, attach Attach) (pool.SnapshotRef, error) {
	return s.snapshot(ctx, attach, true)
}

func (s *Stack) snapshot(ctx context.Context, attach Attach, journaled bool) (pool.SnapshotRef, error) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	// The copies may name blocks waiting after a sync; none may be held
	// back before the snapshot uploads them (ADR-0035).
	release := s.HoldCancels()
	defer release()
	var j *journal
	var sc *snapCycle
	if journaled {
		if j = s.journal(); j != nil {
			sc = j.beginSnapshot(ctx)
		}
	}
	ended := false
	defer func() {
		if sc != nil && !ended {
			sc.abort()
		}
	}()
	files, cleanup, err := attach(ctx)
	if err != nil {
		return pool.SnapshotRef{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	for _, reserved := range []string{"placements", journalPart} {
		if _, clash := files[reserved]; clash {
			return pool.SnapshotRef{}, fmt.Errorf("layer 1: attachment name %q is reserved", reserved)
		}
	}
	// Blocks the attachments name may still be journalled in the cache --
	// small blocks waiting for a pack (ADR-0022). Upload them first, so the
	// placement copy has every one; a snapshot that cannot is not taken,
	// and the previous one stands.
	if s.Cache != nil {
		fctx, cancel := context.WithTimeout(ctx, snapshotFlushWait)
		err := s.Cache.Flush(fctx)
		cancel()
		if err != nil {
			return pool.SnapshotRef{}, fmt.Errorf("layer 1: snapshot: blocks waiting to upload: %w", err)
		}
	}
	if sc != nil {
		sc.afterFlush(ctx)
	}
	// What follows is the snapshot itself: upkeep (ADR-0037).
	ctx = backend.WithUpkeep(ctx)
	dir, err := os.MkdirTemp(s.cfg.workDir(), ".snapshot-")
	if err != nil {
		return pool.SnapshotRef{}, err
	}
	defer os.RemoveAll(dir)
	db := filepath.Join(dir, "placements.db")
	if err := s.placements.SnapshotTo(ctx, db); err != nil {
		return pool.SnapshotRef{}, err
	}
	parts := map[string]string{"placements": db}
	for name, path := range files {
		parts[name] = path
	}
	var jref *pool.JournalRef
	if sc != nil {
		ended = true
		if jref = sc.finish(ctx); jref != nil {
			path := filepath.Join(dir, journalPart+".json")
			raw, _ := json.Marshal(jref)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				return pool.SnapshotRef{}, err
			}
			parts[journalPart] = path
		}
	}

	gen := s.nextGeneration(ctx)
	ref, err := s.Vault.WriteSnapshot(ctx, gen, parts)
	if err != nil {
		return pool.SnapshotRef{}, fmt.Errorf("layer 1: snapshot: %w", err)
	}
	if err := s.writeSuperblock(ctx, &ref); err != nil {
		s.Vault.DeleteSnapshot(context.WithoutCancel(ctx), ref)
		return pool.SnapshotRef{}, fmt.Errorf("layer 1: snapshot: %w", err)
	}
	if jref != nil {
		// The batches from jref on follow this snapshot; no earlier one,
		// and no other epoch's, is needed any more. Best effort: those
		// left are deleted after the next snapshot.
		j.committed(*jref)
		if _, err := s.Vault.PruneJournal(ctx, func(epoch string, seq uint64) bool {
			return epoch == jref.Epoch && seq >= jref.From
		}); err != nil && j.opts.OnError != nil {
			j.opts.OnError(fmt.Errorf("journal: deleting old batches: %w", err))
		}
	}

	keep := s.cfg.KeepSnapshots
	if keep <= 0 {
		keep = 2
	}
	list := append(s.snapshots(ctx), ref)
	for len(list) > keep {
		s.Vault.DeleteSnapshot(ctx, list[0])
		list = list[1:]
	}
	raw, _ := json.Marshal(list)
	if err := s.placements.SetMeta(ctx, metaSnapshots, string(raw)); err != nil {
		return ref, err
	}
	return ref, nil
}

// snapshotJournal reads where the journal following snap begins, if snap
// names one.
func snapshotJournal(ctx context.Context, vault *pool.Vault, snap pool.SnapshotRef, dir string) (pool.JournalRef, bool, error) {
	var ref pool.JournalRef
	if _, ok := snap.Part(journalPart); !ok {
		return ref, false, nil
	}
	path := filepath.Join(dir, journalPart+".json")
	if err := vault.RestorePart(ctx, snap, journalPart, path); err != nil {
		return ref, false, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ref, false, err
	}
	if err := json.Unmarshal(raw, &ref); err != nil {
		return ref, false, fmt.Errorf("the snapshot's journal: %w", err)
	}
	return ref, true, nil
}

// LatestSnapshot returns the newest snapshot this pool recorded, or nil.
func (s *Stack) LatestSnapshot(ctx context.Context) *pool.SnapshotRef {
	return s.latestSnapshot(ctx)
}

// RestoreAttachment writes an attachment of the latest snapshot to dst. After
// Import, Layer 3 uses it to recover its own database.
func (s *Stack) RestoreAttachment(ctx context.Context, name, dst string) error {
	snap := s.latestSnapshot(ctx)
	if snap == nil {
		return fmt.Errorf("layer 1: pool %s has no snapshot", s.PoolID)
	}
	return s.Vault.RestorePart(ctx, *snap, name, dst)
}

// ---- Status and lifecycle --------------------------------------------------

// Status is the whole pool at a glance.
type Status struct {
	Name string
	redundancy.Status
	Cache                *cache.Stats // nil without a cache
	SuperblockGeneration uint64
	LastSnapshot         *time.Time
	// Records is the journal (ADR-0066); nil while none runs.
	Records *JournalStatus
}

// Status reports the pool's state without contacting any provider.
func (s *Stack) Status(ctx context.Context) (Status, error) {
	rs, err := s.Redundancy.Status(ctx)
	if err != nil {
		return Status{}, err
	}
	st := Status{Name: s.Name, Status: rs}
	if s.Cache != nil {
		cs := s.Cache.Stats()
		st.Cache = &cs
	}
	if v, ok, _ := s.placements.GetMeta(ctx, metaSBGen); ok {
		fmt.Sscan(v, &st.SuperblockGeneration)
	}
	if snap := s.latestSnapshot(ctx); snap != nil {
		t := snap.Taken
		st.LastSnapshot = &t
	}
	st.Records = s.JournalStatus()
	return st, nil
}

// Config returns the configuration the stack was assembled from.
func (s *Stack) Config() Config { return s.cfg }

// Prefetch implements blockstore.Prefetcher: blocks are fetched ahead into
// the cache (ADR-0023). Without a cache there is nowhere to put them, and it
// does nothing.
func (s *Stack) Prefetch(ctx context.Context, ids []blockstore.BlockID) {
	if s.Cache != nil {
		s.Cache.Prefetch(ctx, ids)
	}
}

// Upload, Cancel and HoldCancels implement blockstore.Waiter through the
// cache (ADR-0035). Without one every Put is stored when it returns, and
// they do nothing.
func (s *Stack) Upload(ctx context.Context, ids []blockstore.BlockID) error {
	if s.Cache != nil {
		return s.Cache.Upload(ctx, ids)
	}
	return nil
}

func (s *Stack) Cancel(ids []blockstore.BlockID) {
	if s.Cache != nil {
		s.Cache.Cancel(ids)
	}
}

func (s *Stack) HoldCancels() (release func()) {
	if s.Cache != nil {
		return s.Cache.HoldCancels()
	}
	return func() {}
}

// ErrClosed ends the saves waiting when the stack closes.
var ErrClosed = errors.New("layer 1: the pool closed")

// Saving implements blockstore.Saver (ADR-0067). Its wait uploads the
// blocks ids still in the cache at once -- small ones in a pack of their
// own if none is due -- then waits for the journal: the first cut begun
// after Saving was called, and every batch up to it, in the accounts.
// Without a journal (Config.Journal), the blocks are all it waits for; if
// the journal stops meanwhile, it waits for the next, whose first snapshot
// holds every change made before it.
func (s *Stack) Saving(ids []blockstore.BlockID) func(ctx context.Context) error {
	j := s.journal()
	var n uint64
	if j != nil {
		n = j.ticket()
	}
	return func(ctx context.Context) error {
		if s.Cache != nil && len(ids) > 0 {
			if err := s.Cache.Settle(ctx, ids); err != nil {
				return fmt.Errorf("layer 1: saving: %w", err)
			}
		}
		for {
			if j != nil {
				err := j.wait(ctx, n)
				if !errors.Is(err, errJournalStopped) {
					return err
				}
			}
			if !s.cfg.Journal {
				return nil
			}
			var err error
			if j, err = s.nextJournal(ctx, j); err != nil {
				return err
			}
			n = j.ticket()
		}
	}
}

// nextJournal waits for a journal other than old to run.
func (s *Stack) nextJournal(ctx context.Context, old *journal) (*journal, error) {
	for {
		s.jmu.Lock()
		j, changed := s.jr, s.jnew
		s.jmu.Unlock()
		if j != nil && j != old {
			return j, nil
		}
		select {
		case <-changed:
		case <-s.closed:
			return nil, ErrClosed
		case <-ctx.Done():
			return nil, fmt.Errorf("layer 1: saving: waiting for the journal: %w", ctx.Err())
		}
	}
}

// setJournal makes j the running journal, or none, and tells the saves
// waiting for one. The caller holds jmu.
func (s *Stack) setJournal(j *journal) {
	s.jr = j
	close(s.jnew)
	s.jnew = make(chan struct{})
}

// ListBlocks pages through every block id in the pool. Layer 3 reconciles
// with it after an import (ADR-0009).
func (s *Stack) ListBlocks(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.Redundancy.ListBlocks(ctx, after, limit)
}

// Close shuts the stack down: the cache first (dirty blocks stay journalled
// on disk), then the placement database. Take a Snapshot first for a clean
// shutdown.
func (s *Stack) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	var errs []error
	if s.Cache != nil {
		errs = append(errs, s.Cache.Close())
	}
	errs = append(errs, s.placements.Close())
	sqlitedb.Unwatch(s.cfg.PlacementDB)
	return errors.Join(errs...)
}
