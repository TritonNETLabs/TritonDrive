package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/stack"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
)

// ---- Durability profiles ---------------------------------------------------------

// Profile describes a durability profile a volume can use.
type Profile struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Description string `json:"description"`
	// Needs is how many accounts (failure domains) the profile spreads over;
	// Survives how many of them can be lost without losing data.
	Needs    int     `json:"needs"`
	Survives int     `json:"survives"`
	Overhead float64 `json:"overhead"` // bytes stored per byte of data
	// Available is whether the pool has enough accounts for it.
	Available bool `json:"available"`
	// FreeData is how much more data it can take; -1 when unknown.
	FreeData int64 `json:"free_data"`
	// Blocks and Bytes are what the pool stores under it.
	Blocks int64 `json:"blocks"`
	Bytes  int64 `json:"bytes"`
}

var catalogue = []struct {
	p            redundancy.Profile
	label, about string
}{
	{redundancy.Profile{Name: "single", Scheme: redundancy.SchemeReplica, Copies: 1},
		"Single copy", "No redundancy: losing an account loses the data stored in it."},
	{redundancy.Profile{Name: "mirror", Scheme: redundancy.SchemeReplica, Copies: 2},
		"Mirror", "Every block on two accounts, like RAID 1. Survives losing one account; uses twice the space."},
	{redundancy.Profile{Name: "mirror3", Scheme: redundancy.SchemeReplica, Copies: 3},
		"Triple mirror", "Every block on three accounts. Survives losing two accounts; uses three times the space."},
	{redundancy.Profile{Name: "parity", Scheme: redundancy.SchemeReedSolomon, DataShards: 2, ParityShards: 1},
		"Parity", "Erasure coded over three accounts, like RAID 5. Survives losing one account; uses 1.5 times the space."},
	{redundancy.Profile{Name: "parity2", Scheme: redundancy.SchemeReedSolomon, DataShards: 4, ParityShards: 2},
		"Double parity", "Erasure coded over six accounts, like RAID 6. Survives losing two accounts; uses 1.5 times the space."},
}

const defaultProfile = "single"

func profileNames() []string {
	var out []string
	for _, c := range catalogue {
		out = append(out, c.p.Name)
	}
	return out
}

func profileNeeds(name string) int {
	for _, c := range catalogue {
		if c.p.Name == name {
			return c.p.TotalShards()
		}
	}
	return 0
}

// layerProfiles are the profiles Layer 1 can satisfy with this many
// failure domains.
func layerProfiles(domains int) []redundancy.Profile {
	var out []redundancy.Profile
	for _, c := range catalogue {
		if c.p.TotalShards() <= domains {
			out = append(out, c.p)
		}
	}
	return out
}

// Profiles lists every durability profile, marking those the pool can use.
func (s *Server) Profiles(ctx context.Context) ([]Profile, error) {
	members, err := s.accountRows(ctx, "WHERE in_pool = 1")
	if err != nil {
		return nil, err
	}
	live := map[string]redundancy.ProfileStatus{}
	if st := s.store.current(); st != nil {
		if rs, err := st.Redundancy.Status(ctx); err == nil {
			for _, p := range rs.Profiles {
				live[p.Name] = p
			}
		}
	}
	var out []Profile
	for _, c := range catalogue {
		p := Profile{
			Name: c.p.Name, Label: c.label, Description: c.about, Needs: c.p.TotalShards(),
			Survives:  c.p.TotalShards() - c.p.RequiredShards(),
			Overhead:  float64(c.p.TotalShards()) / float64(c.p.RequiredShards()),
			Available: len(members) >= c.p.TotalShards(), FreeData: -1,
		}
		if l, ok := live[p.Name]; ok {
			p.FreeData, p.Blocks, p.Bytes = l.FreeData, l.Blocks, l.Bytes
		}
		out = append(out, p)
	}
	return out, nil
}

// ---- The switchable block store ---------------------------------------------------

// switchStore is the Layer 1 the filesystem talks to. Reconfiguring the pool
// swaps the stack behind it, waiting for in-flight block operations, so the
// filesystem and its open files live on across the change.
type switchStore struct {
	mu sync.RWMutex
	st *stack.Stack
}

func (w *switchStore) current() *stack.Stack {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.st
}

func (w *switchStore) with(fn func(blockstore.BlockStore) error) error {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.st == nil {
		return fmt.Errorf("%w: %w", ErrNoPool, blockstore.ErrUnavailable)
	}
	return fn(w.st)
}

func (w *switchStore) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	return w.with(func(b blockstore.BlockStore) error { return b.Put(ctx, id, data) })
}

func (w *switchStore) Get(ctx context.Context, id blockstore.BlockID, off, n int64) ([]byte, error) {
	var out []byte
	err := w.with(func(b blockstore.BlockStore) (err error) { out, err = b.Get(ctx, id, off, n); return })
	return out, err
}

func (w *switchStore) Delete(ctx context.Context, id blockstore.BlockID) error {
	return w.with(func(b blockstore.BlockStore) error { return b.Delete(ctx, id) })
}

func (w *switchStore) Stat(ctx context.Context, id blockstore.BlockID) (blockstore.Info, error) {
	var out blockstore.Info
	err := w.with(func(b blockstore.BlockStore) (err error) { out, err = b.Stat(ctx, id); return })
	return out, err
}

// swap replaces the stack while no block operation is in flight.
func (w *switchStore) swap(fn func(old *stack.Stack) *stack.Stack) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.st = fn(w.st)
}

// ---- Pool records -------------------------------------------------------------------

type poolRecord struct {
	Name, PoolID string
	Created      time.Time
}

func (s *Server) poolRecord(ctx context.Context) (poolRecord, bool, error) {
	var r poolRecord
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT name, pool_id, created FROM pool WHERE id = 1`).Scan(&r.Name, &r.PoolID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	r.Created = time.Unix(0, created).UTC()
	return r, err == nil, err
}

func (s *Server) stackConfig(ctx context.Context, name string, members []accountRow) (stack.Config, error) {
	cfg := stack.Config{
		PoolName:       name,
		PlacementDB:    s.path("placements.db"),
		Profiles:       layerProfiles(len(members)),
		DefaultProfile: defaultProfile,
		Retry:          s.cfg.Retry,
		KeepSnapshots:  3,
	}
	if s.cfg.CacheBytes > 0 {
		cfg.Cache = &cache.Options{Dir: s.path("cache"), MaxBytes: s.cfg.CacheBytes}
	}
	for _, a := range members {
		settings, err := s.settingsOf(ctx, a)
		if err != nil {
			return stack.Config{}, err
		}
		cfg.Backends = append(cfg.Backends, backend.Config{
			Name: a.Name, Provider: a.Provider, Domain: a.Domain, Settings: settings, Quota: a.Quota, Drain: a.Draining,
		})
	}
	return cfg, nil
}

// openPool reopens the pool recorded in the system database, at start-up.
func (s *Server) openPool(ctx context.Context) error {
	rec, ok, err := s.poolRecord(ctx)
	if err != nil || !ok {
		return err
	}
	members, err := s.accountRows(ctx, "WHERE in_pool = 1")
	if err != nil {
		return err
	}
	cfg, err := s.stackConfig(ctx, rec.Name, members)
	if err != nil {
		return err
	}
	backends, err := stack.OpenBackends(ctx, cfg)
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	st, err := stack.Open(ctx, cfg, backends)
	if err != nil {
		return fmt.Errorf("server: open pool: %w", err)
	}
	if err := s.openFS(ctx); err != nil {
		st.Close()
		return err
	}
	s.start(st)
	return nil
}

func (s *Server) openFS(ctx context.Context) error {
	grace := max(time.Hour, 3*s.cfg.SnapshotEvery)
	f, err := vfs.Open(ctx, vfs.Options{
		MetaPath:    s.path("metadata.db"),
		Blocks:      &s.store,
		Keys:        s.cfg.Keys,
		Crypto:      s.cfg.Crypto,
		Profiles:    profileNames(),
		FreeSpace:   s.freeSpace,
		DeleteGrace: grace,
		Now:         s.cfg.Now,
	})
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	s.fsMu.Lock()
	s.fs = f
	s.fsMu.Unlock()
	return nil
}

func (s *Server) freeSpace(ctx context.Context, profile string) (int64, error) {
	st := s.store.current()
	if st == nil {
		return 0, ErrNoPool
	}
	return st.Redundancy.FreeSpace(profile)
}

// start puts a stack in service and starts its maintenance.
func (s *Server) start(st *stack.Stack) {
	s.store.swap(func(*stack.Stack) *stack.Stack { return st })
	s.startMaintenance(st)
}

// stopPool stops maintenance and closes the stack.
func (s *Server) stopPool() {
	s.stopMaintenance()
	s.store.swap(func(old *stack.Stack) *stack.Stack {
		if old != nil {
			old.Close()
		}
		return nil
	})
}

// reload reassembles Layer 1 from the current pool members, keeping the
// previous stack if the new one cannot open. Called with poolMu held.
func (s *Server) reload(ctx context.Context) error {
	rec, ok, err := s.poolRecord(ctx)
	if err != nil || !ok {
		return err
	}
	members, err := s.accountRows(ctx, "WHERE in_pool = 1")
	if err != nil {
		return err
	}
	cfg, err := s.stackConfig(ctx, rec.Name, members)
	if err != nil {
		return err
	}
	backends, err := stack.OpenBackends(ctx, cfg)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	s.stopMaintenance()
	var openErr error
	s.store.swap(func(old *stack.Stack) *stack.Stack {
		var prev stack.Config
		var prevBackends []backend.Backend
		if old != nil {
			prev, prevBackends = old.Config(), old.Backends
			old.Close()
		}
		st, err := stack.Open(ctx, cfg, backends)
		if err == nil {
			return st
		}
		openErr = err
		if old == nil {
			return nil
		}
		back, perr := stack.Open(ctx, prev, prevBackends)
		if perr != nil {
			openErr = errors.Join(err, perr)
			return nil
		}
		return back
	})
	if st := s.store.current(); st != nil {
		s.startMaintenance(st)
	}
	if openErr != nil {
		return fmt.Errorf("%w: %v", ErrConflict, openErr)
	}
	return nil
}

// ---- Maintenance -----------------------------------------------------------------

type maintenance struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Server) startMaintenance(st *stack.Stack) {
	ctx, cancel := context.WithCancel(s.bg)
	m := &maintenance{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(m.done)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			st.RunMaintenance(ctx, stack.MaintenanceOptions{
				Snapshot:    s.cfg.SnapshotEvery,
				Attachments: s.attachments,
				OnError: func(task string, err error) {
					s.log.Warn("pool maintenance failed", "task", task, "err", err)
				},
			})
		}()
		go func() {
			defer wg.Done()
			s.purgeLoop(ctx)
		}()
		wg.Wait()
	}()
	s.maint = m
}

func (s *Server) stopMaintenance() {
	if s.maint != nil {
		s.maint.cancel()
		<-s.maint.done
		s.maint = nil
	}
}

func (s *Server) purgeLoop(ctx context.Context) {
	t := time.NewTicker(min(10*time.Minute, s.cfg.SnapshotEvery))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if f, err := s.FS(); err == nil {
				if _, err := f.Purge(ctx); err != nil && ctx.Err() == nil {
					s.log.Warn("purging released blocks failed", "err", err)
				}
			}
		}
	}
}

// attachments captures Layer 3's namespace and the system database for a
// pool snapshot, both sealed by Layer 2.
func (s *Server) attachments(ctx context.Context) (map[string]string, func(), error) {
	f, err := s.FS()
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp(s.cfg.DataDir, ".snapshot-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	plain := filepath.Join(dir, "metadata.db")
	sys := filepath.Join(dir, "system.db")
	out := map[string]string{"metadata": filepath.Join(dir, "metadata.sealed"), "system": filepath.Join(dir, "system.sealed")}
	err = f.SnapshotTo(ctx, plain)
	if err == nil {
		_, err = s.db.ExecContext(ctx, `VACUUM INTO ?`, sys)
	}
	if err == nil {
		err = s.sealer.SealFile(ctx, plain, out["metadata"])
	}
	if err == nil {
		err = s.sealer.SealFile(ctx, sys, out["system"])
	}
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	os.Remove(plain)
	os.Remove(sys)
	return out, cleanup, nil
}

// snapshot takes a pool metadata snapshot now.
func (s *Server) snapshot(ctx context.Context) error {
	st := s.store.current()
	if st == nil {
		return ErrNoPool
	}
	files, cleanup, err := s.attachments(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	_, err = st.Snapshot(ctx, files)
	return err
}

// Snapshot takes a pool metadata snapshot now.
func (s *Server) Snapshot(ctx context.Context) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	return s.snapshot(ctx)
}

// ---- Pool lifecycle ------------------------------------------------------------------

func validPoolName(name string) error {
	if name == "" || len(name) > 64 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return invalid("pool names are 1-64 printable characters")
	}
	return nil
}

// moveAside renames a leftover local file so a new pool starts clean.
func (s *Server) moveAside(name string) {
	p := s.path(name)
	if _, err := os.Stat(p); err == nil {
		dst := fmt.Sprintf("%s.old-%d", p, s.now().Unix())
		for _, suffix := range []string{"", "-wal", "-shm"} {
			os.Rename(p+suffix, dst+suffix)
		}
	}
}

// selectAccounts loads the named accounts for a new pool.
func (s *Server) selectAccounts(ctx context.Context, names []string) ([]accountRow, error) {
	if len(names) == 0 {
		return nil, invalid("choose at least one account")
	}
	var out []accountRow
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			return nil, invalid("account %s is listed twice", n)
		}
		seen[n] = true
		r, err := s.accountRow(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// CreatePool creates the storage pool over the named accounts.
func (s *Server) CreatePool(ctx context.Context, name string, accounts []string) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if err := validPoolName(name); err != nil {
		return err
	}
	if _, ok, err := s.poolRecord(ctx); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("%w: a pool already exists", ErrConflict)
	}
	rows, err := s.selectAccounts(ctx, accounts)
	if err != nil {
		return err
	}
	cfg, err := s.stackConfig(ctx, name, rows)
	if err != nil {
		return err
	}
	backends, err := stack.OpenBackends(ctx, cfg)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	s.moveAside("placements.db")
	s.moveAside("metadata.db")
	st, err := stack.Create(ctx, cfg, backends)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if err := s.adopt(ctx, st, name, rows); err != nil {
		return err
	}
	if err := s.openFS(ctx); err != nil {
		s.stopPool()
		return err
	}
	return nil
}

// adopt records a new or imported pool and puts it in service.
func (s *Server) adopt(ctx context.Context, st *stack.Stack, name string, rows []accountRow) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		st.Close()
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO pool (id, name, pool_id, created) VALUES (1, ?, ?, ?)`, name, st.PoolID, s.now().UnixNano()); err != nil {
		st.Close()
		return err
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET in_pool = 1, draining = 0 WHERE name = ?`, r.Name); err != nil {
			st.Close()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		st.Close()
		return err
	}
	s.start(st)
	return nil
}

// AddToPool adds a registered account to the pool.
func (s *Server) AddToPool(ctx context.Context, name string) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if _, ok, err := s.poolRecord(ctx); err != nil {
		return err
	} else if !ok {
		return ErrNoPool
	}
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return err
	}
	if r.InPool {
		return fmt.Errorf("%w: %s is already in the pool", ErrConflict, name)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE accounts SET in_pool = 1, draining = 0 WHERE name = ?`, name); err != nil {
		return err
	}
	if err := s.reload(ctx); err != nil {
		s.db.ExecContext(ctx, `UPDATE accounts SET in_pool = 0 WHERE name = ?`, name)
		return err
	}
	return nil
}

// profilesInUse returns the most accounts any volume's profile needs.
func (s *Server) profilesInUse(ctx context.Context) (int, string, error) {
	f, err := s.FS()
	if err != nil {
		return 0, "", err
	}
	vols, err := f.Volumes(ctx)
	if err != nil {
		return 0, "", err
	}
	needs, which := 0, ""
	for _, v := range vols {
		if n := profileNeeds(v.Profile); n > needs {
			needs, which = n, v.Name
		}
	}
	return needs, which, nil
}

// SetDraining starts or stops moving the pool's data off an account, so it
// can be removed. Draining runs in the background.
func (s *Server) SetDraining(ctx context.Context, name string, draining bool) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return err
	}
	if !r.InPool {
		return fmt.Errorf("%w: %s is not in the pool", ErrConflict, name)
	}
	st := s.store.current()
	if st == nil {
		return ErrNoPool
	}
	if draining {
		members, err := s.accountRows(ctx, "WHERE in_pool = 1 AND draining = 0 AND name <> ?", name)
		if err != nil {
			return err
		}
		needs, vol, err := s.profilesInUse(ctx)
		if err != nil {
			return err
		}
		if len(members) < max(needs, 1) {
			return fmt.Errorf("%w: volume %s needs %d accounts; only %d would remain", ErrConflict, vol, max(needs, 1), len(members))
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE accounts SET draining = ? WHERE name = ?`, draining, name); err != nil {
		return err
	}
	if err := st.Redundancy.SetDraining(name, draining); err != nil {
		return err
	}
	if draining {
		s.job("drain:"+name, func(ctx context.Context) error {
			_, err := st.Redundancy.Drain(ctx, name)
			return err
		})
	}
	return nil
}

// RemoveFromPool takes a drained account out of the pool.
func (s *Server) RemoveFromPool(ctx context.Context, name string) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return err
	}
	if !r.InPool {
		return fmt.Errorf("%w: %s is not in the pool", ErrConflict, name)
	}
	if !r.Draining {
		return fmt.Errorf("%w: drain %s before removing it", ErrConflict, name)
	}
	if b, ok := s.backendStatus(ctx)[name]; !ok || b.Shards > 0 {
		return fmt.Errorf("%w: %s still holds %d shards; wait for the drain to finish", ErrConflict, name, b.Shards)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE accounts SET in_pool = 0, draining = 0 WHERE name = ?`, name); err != nil {
		return err
	}
	if err := s.reload(ctx); err != nil {
		s.db.ExecContext(ctx, `UPDATE accounts SET in_pool = 1, draining = 1 WHERE name = ?`, name)
		return err
	}
	return nil
}

// ---- Background jobs -----------------------------------------------------------------

// Job is a long pool operation running in the background.
type Job struct {
	Name     string     `json:"name"`
	Running  bool       `json:"running"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished,omitempty"`
	Error    string     `json:"error,omitempty"`
}

func (s *Server) job(name string, run func(ctx context.Context) error) bool {
	s.busyMu.Lock()
	if j, ok := s.jobs[name]; ok && j.Running {
		s.busyMu.Unlock()
		return false
	}
	s.jobs[name] = &Job{Name: name, Running: true, Started: s.now()}
	s.busyMu.Unlock()
	go func() {
		err := run(s.bg)
		s.busyMu.Lock()
		defer s.busyMu.Unlock()
		j := s.jobs[name]
		t := s.now()
		j.Running, j.Finished = false, &t
		if err != nil {
			j.Error = err.Error()
		}
	}()
	return true
}

// Jobs lists background jobs, newest first.
func (s *Server) Jobs() []Job {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	var out []Job
	for _, j := range s.jobs {
		out = append(out, *j)
	}
	slices.SortFunc(out, func(a, b Job) int { return b.Started.Compare(a.Started) })
	return out
}

// Scrub starts a scrub: light checks every shard exists, deep reads and
// verifies everything. Problems found are repaired.
func (s *Server) Scrub(ctx context.Context, deep bool) error {
	st := s.store.current()
	if st == nil {
		return ErrNoPool
	}
	mode := redundancy.ScrubLight
	if deep {
		mode = redundancy.ScrubDeep
	}
	if !s.job("scrub:"+string(mode), func(ctx context.Context) error {
		_, err := st.Redundancy.Scrub(ctx, redundancy.ScrubOptions{Mode: mode})
		return err
	}) {
		return fmt.Errorf("%w: a %s scrub is already running", ErrConflict, mode)
	}
	return nil
}

// ---- Status -------------------------------------------------------------------------

func (s *Server) backendStatus(ctx context.Context) map[string]redundancy.BackendStatus {
	out := map[string]redundancy.BackendStatus{}
	if st := s.store.current(); st != nil {
		if rs, err := st.Redundancy.Status(ctx); err == nil {
			for _, b := range rs.Backends {
				out[b.Name] = b
			}
		}
	}
	return out
}

// PoolStatus is the pool at a glance.
type PoolStatus struct {
	Exists  bool      `json:"exists"`
	Name    string    `json:"name,omitempty"`
	ID      string    `json:"id,omitempty"`
	Created time.Time `json:"created,omitempty"`
	// Health is "healthy", "degraded" (some blocks lack redundancy, being
	// repaired) or "attention" (an account is unreachable or full).
	Health         string     `json:"health,omitempty"`
	Accounts       []Account  `json:"accounts,omitempty"`
	Blocks         int64      `json:"blocks"`
	LogicalBytes   int64      `json:"logical_bytes"`
	StoredBytes    int64      `json:"stored_bytes"`
	DegradedBlocks int64      `json:"degraded_blocks"`
	RepairQueue    int        `json:"repair_queue"`
	LastLightScrub *time.Time `json:"last_light_scrub,omitempty"`
	LastDeepScrub  *time.Time `json:"last_deep_scrub,omitempty"`
	LastSnapshot   *time.Time `json:"last_snapshot,omitempty"`
	Jobs           []Job      `json:"jobs,omitempty"`
}

// PoolStatus reports the pool.
func (s *Server) PoolStatus(ctx context.Context) (PoolStatus, error) {
	rec, ok, err := s.poolRecord(ctx)
	if err != nil || !ok {
		return PoolStatus{}, err
	}
	ps := PoolStatus{Exists: true, Name: rec.Name, ID: rec.PoolID, Created: rec.Created, Health: "healthy", Jobs: s.Jobs()}
	accounts, err := s.Accounts(ctx)
	if err != nil {
		return PoolStatus{}, err
	}
	for _, a := range accounts {
		if a.InPool {
			ps.Accounts = append(ps.Accounts, a)
			ps.StoredBytes += a.Stored
		}
	}
	st := s.store.current()
	if st == nil {
		ps.Health = "attention"
		return ps, nil
	}
	full, err := st.Status(ctx)
	if err != nil {
		return PoolStatus{}, err
	}
	ps.Blocks, ps.LogicalBytes, ps.DegradedBlocks = full.Blocks, full.LogicalBytes, full.DegradedBlocks
	ps.RepairQueue, ps.LastSnapshot = full.RepairQueueDepth, full.LastSnapshot
	if r := full.LastLightScrub; r != nil {
		ps.LastLightScrub = &r.Finished
	}
	if r := full.LastDeepScrub; r != nil {
		ps.LastDeepScrub = &r.Finished
	}
	if ps.DegradedBlocks > 0 {
		ps.Health = "degraded"
	}
	for _, b := range full.Backends {
		if !b.Healthy || b.Full {
			ps.Health = "attention"
		}
	}
	return ps, nil
}

// ---- Import ---------------------------------------------------------------------------

// FoundPool is a pool discovered in registered accounts.
type FoundPool struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Created      time.Time  `json:"created"`
	Updated      time.Time  `json:"updated"`
	LastSnapshot *time.Time `json:"last_snapshot,omitempty"`
	// Accounts lists the account names the pool had when last written.
	Accounts []string `json:"accounts"`
}

func (s *Server) backendsFor(ctx context.Context, rows []accountRow) (stack.Config, []backend.Backend, error) {
	cfg, err := s.stackConfig(ctx, "", rows)
	if err != nil {
		return cfg, nil, err
	}
	b, err := stack.OpenBackends(ctx, cfg)
	if err != nil {
		return cfg, nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return cfg, b, nil
}

// ScanPools looks for existing TritonDrive pools in the named accounts.
func (s *Server) ScanPools(ctx context.Context, accounts []string) ([]FoundPool, error) {
	rows, err := s.selectAccounts(ctx, accounts)
	if err != nil {
		return nil, err
	}
	_, backends, err := s.backendsFor(ctx, rows)
	if err != nil {
		return nil, err
	}
	ids, err := pool.Discover(ctx, backends)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	var out []FoundPool
	for _, id := range ids {
		sb, err := pool.NewVault(id, backends).ReadSuperblock(ctx)
		if err != nil {
			continue
		}
		fp := FoundPool{ID: id, Name: sb.Name, Created: sb.Created, Updated: sb.Updated}
		if sb.Snapshot != nil {
			t := sb.Snapshot.Taken
			fp.LastSnapshot = &t
		}
		for _, b := range sb.Backends {
			fp.Accounts = append(fp.Accounts, b.Name)
		}
		out = append(out, fp)
	}
	return out, nil
}

// ImportReport says what an import restored.
type ImportReport struct {
	Name     string     `json:"name"`
	ID       string     `json:"id"`
	Volumes  int        `json:"volumes"`
	Shares   int        `json:"shares"`
	Users    int        `json:"users"`
	Orphans  int        `json:"orphans_deleted"`
	Snapshot *time.Time `json:"snapshot,omitempty"`
}

// ImportPool adopts an existing pool from the named accounts: its blocks,
// its volumes and files from the newest metadata snapshot, and the shares
// and share users recorded with it. Accounts the pool used must be
// registered here under the same names.
func (s *Server) ImportPool(ctx context.Context, poolID string, accounts []string) (ImportReport, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	var rep ImportReport
	if _, ok, err := s.poolRecord(ctx); err != nil {
		return rep, err
	} else if ok {
		return rep, fmt.Errorf("%w: a pool already exists", ErrConflict)
	}
	rows, err := s.selectAccounts(ctx, accounts)
	if err != nil {
		return rep, err
	}
	cfg, backends, err := s.backendsFor(ctx, rows)
	if err != nil {
		return rep, err
	}
	cfg.Profiles, cfg.DefaultProfile = nil, "" // adopt the superblock's
	s.moveAside("placements.db")
	s.moveAside("metadata.db")
	st, ir, err := stack.Import(ctx, cfg, backends, poolID)
	if err != nil {
		os.Remove(s.path("placements.db"))
		return rep, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	rep.Name, rep.ID = ir.Name, ir.PoolID
	if ir.Snapshot != nil {
		t := ir.Snapshot.Taken
		rep.Snapshot = &t
	}
	fail := func(err error) (ImportReport, error) {
		st.Close()
		s.moveAside("placements.db")
		s.moveAside("metadata.db")
		return rep, err
	}
	restore := func(part, dst string) (bool, error) {
		if !slices.Contains(ir.Attachments, part) {
			return false, nil
		}
		sealed := dst + ".sealed"
		defer os.Remove(sealed)
		if err := st.RestoreAttachment(ctx, part, sealed); err != nil {
			return false, fmt.Errorf("%w: restore %s: %v", ErrUnavailable, part, err)
		}
		if err := s.sealer.OpenFile(ctx, sealed, dst); err != nil {
			return false, fmt.Errorf("%w: the pool's metadata is sealed with a different key; install the pool's recovery key first: %v", ErrDenied, err)
		}
		return true, nil
	}
	if _, err := restore("metadata", s.path("metadata.db")); err != nil {
		return fail(err)
	}
	sysPath := s.path("import-system.db")
	defer os.Remove(sysPath)
	gotSystem, err := restore("system", sysPath)
	if err != nil {
		return fail(err)
	}
	if err := s.adopt(ctx, st, ir.Name, rows); err != nil {
		return fail(err)
	}
	if err := s.openFS(ctx); err != nil {
		s.stopPool()
		s.db.ExecContext(ctx, `DELETE FROM pool`)
		return rep, err
	}
	f, _ := s.FS()
	rec, err := f.Reconcile(ctx, st.ListBlocks)
	if err != nil {
		s.log.Warn("reconciling the imported pool failed; it will be retried", "err", err)
	}
	rep.Orphans = rec.Deleted
	if vols, err := f.Volumes(ctx); err == nil {
		rep.Volumes = len(vols)
	}
	if gotSystem {
		rep.Users, rep.Shares, err = s.mergeSystem(ctx, sysPath)
		if err != nil {
			s.log.Warn("restoring shares from the imported pool failed", "err", err)
		}
	}
	return rep, nil
}

// mergeSystem copies users, shares and share access from an imported
// system database, keeping anything that already exists here.
func (s *Server) mergeSystem(ctx context.Context, path string) (users, shares int, err error) {
	if _, err := s.db.ExecContext(ctx, `ATTACH DATABASE ? AS imported`, path); err != nil {
		return 0, 0, err
	}
	defer s.db.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE imported`)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	// Databases from before schema 2 have no identity provider links.
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA imported.user_version`).Scan(&version); err != nil {
		return 0, 0, err
	}
	copyUsers := `INSERT OR IGNORE INTO users (name, hash, admin, created) SELECT name, hash, admin, created FROM imported.users`
	if version >= 2 {
		copyUsers = `INSERT OR IGNORE INTO users (name, hash, admin, created, issuer, subject) SELECT name, hash, admin, created, issuer, subject FROM imported.users`
	}
	res, err := tx.ExecContext(ctx, copyUsers)
	if err != nil {
		return 0, 0, err
	}
	n, _ := res.RowsAffected()
	users = int(n)
	res, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO shares (name, volume, path, created) SELECT name, volume, path, created FROM imported.shares`)
	if err != nil {
		return 0, 0, err
	}
	n, _ = res.RowsAffected()
	shares = int(n)
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO share_access (share_id, user_id, writable)
		SELECT s.id, u.id, a.writable FROM imported.share_access a
		JOIN imported.shares os ON os.id = a.share_id JOIN imported.users ou ON ou.id = a.user_id
		JOIN shares s ON s.name = os.name JOIN users u ON u.name = ou.name`); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO settings (key, value) SELECT key, value FROM imported.settings`); err != nil {
		return 0, 0, err
	}
	return users, shares, tx.Commit()
}
