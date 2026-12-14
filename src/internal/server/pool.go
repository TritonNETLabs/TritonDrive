package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/stack"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/dbdriver"
	"github.com/TritonNETLabs/TritonDrive/src/internal/observability"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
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
	members, err := s.accountRows(ctx, inPool)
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
	m  *observability.Metrics // block traffic is measured here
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
	start := time.Now()
	err := w.with(func(b blockstore.BlockStore) error { return b.Put(ctx, id, data) })
	if w.m != nil {
		w.m.ObservePool("put", int64(len(data)), time.Since(start), err)
	}
	return err
}

func (w *switchStore) Get(ctx context.Context, id blockstore.BlockID, off, n int64) ([]byte, error) {
	start := time.Now()
	var out []byte
	err := w.with(func(b blockstore.BlockStore) (err error) { out, err = b.Get(ctx, id, off, n); return })
	if w.m != nil {
		w.m.ObservePool("get", int64(len(out)), time.Since(start), err)
	}
	return out, err
}

// Prefetch implements blockstore.Prefetcher, through the current stack.
func (w *switchStore) Prefetch(ctx context.Context, ids []blockstore.BlockID) {
	if st := w.current(); st != nil {
		st.Prefetch(ctx, ids)
	}
}

// Saving implements blockstore.Saver through the current stack (ADR-0067).
// A save waiting when the stack is swapped waits for the next: its blocks
// were uploaded or are still in the cache, and its first snapshot holds
// every change to the records.
func (w *switchStore) Saving(ids []blockstore.BlockID) func(context.Context) error {
	st := w.current()
	if st == nil {
		return func(context.Context) error { return fmt.Errorf("%w: %w", ErrNoPool, blockstore.ErrUnavailable) }
	}
	wait := st.Saving(ids)
	return func(ctx context.Context) error {
		for {
			err := wait(ctx)
			if !errors.Is(err, stack.ErrClosed) || ctx.Err() != nil {
				return err
			}
			next := w.current()
			if next == nil || next == st {
				return err
			}
			st, wait = next, next.Saving(ids)
		}
	}
}

// Upload, Cancel and HoldCancels implement blockstore.Waiter through the
// current stack (ADR-0035). An upload keeps the stack from being swapped
// under it; a stack swapped since uploads what it was holding when it
// opens again, so a cancel or a hold that misses it loses nothing.
func (w *switchStore) Upload(ctx context.Context, ids []blockstore.BlockID) error {
	return w.with(func(b blockstore.BlockStore) error { return b.(*stack.Stack).Upload(ctx, ids) })
}

func (w *switchStore) Cancel(ids []blockstore.BlockID) {
	if st := w.current(); st != nil {
		st.Cancel(ids)
	}
}

func (w *switchStore) HoldCancels() (release func()) {
	if st := w.current(); st != nil {
		return st.HoldCancels()
	}
	return func() {}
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

type poolRecord = systemstore.Pool

func (s *Server) poolRecord(ctx context.Context) (r poolRecord, ok bool, err error) {
	err = s.view(ctx, func(tx systemstore.Tx) error {
		r, ok, err = tx.Pool()
		return err
	})
	return r, ok, err
}

// inPool is the filter for the pool's member accounts.
var (
	inPool      = systemstore.AccountFilter{InPool: true}
	allAccounts = systemstore.AccountFilter{}
)

func (s *Server) stackConfig(ctx context.Context, name string, members []accountRow) (stack.Config, error) {
	cfg := stack.Config{
		PoolName:        name,
		PlacementDB:     s.location("placements"),
		PlacementDriver: s.cfg.Database,
		WorkDir:         s.cfg.DataDir,
		Profiles:        layerProfiles(len(members)),
		DefaultProfile:  defaultProfile,
		Retry:           s.cfg.Retry,
		KeepSnapshots:   3,
		WrapBackend: func(bc backend.Config, b backend.Backend) backend.Backend {
			return s.metrics.Backend(b, bc.Provider)
		},
		WrapPlacements: s.metrics.Placements,
		Traffic:        s.metrics.Daily,
		Reserve:        redundancy.DefaultReserve,
		OpenRecords:    s.sealer.OpenBytes,
		Journal:        fileDatabases(s.cfg), // saves wait for it (ADR-0067)
	}
	if s.cfg.CacheBytes > 0 {
		cfg.Cache = &cache.Options{Dir: s.path("cache"), MaxBytes: s.cfg.CacheBytes}
		if s.cfg.Pack {
			cfg.Cache.Pack = &cache.PackOptions{Linger: s.cfg.PackLinger}
		}
	}
	for _, a := range members {
		settings, err := s.settingsOf(ctx, a)
		if err != nil {
			return stack.Config{}, err
		}
		cfg.Backends = append(cfg.Backends, backend.Config{
			Name: a.Name, Provider: a.Provider, Domain: a.Domain, Settings: settings, Quota: a.Quota, Drain: a.Draining,
			DailyUpload: a.DailyUpload, DailyDownload: a.DailyDownload, AutoRebalance: a.AutoRebalance,
			SaveSettings: s.saveSettings(a.Name),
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
	members, err := s.accountRows(ctx, inPool)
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
	// Logged writes, like blocks waiting on the cache, are on this node's
	// disk alone until merged: only with a cache (ADR-0054).
	var wlog *vfs.LogOptions
	if s.cfg.WriteLog && s.cfg.CacheBytes > 0 {
		wlog = &vfs.LogOptions{Dir: s.path("writelog")}
	}
	if fileDatabases(s.cfg) {
		sqlitedb.Watched(s.location("metadata")) // for the pool's journal (ADR-0066)
	}
	f, err := vfs.Open(ctx, vfs.Options{
		MetaPath:    s.location("metadata"),
		MetaDriver:  s.cfg.Database,
		WrapMeta:    s.metrics.Namespace,
		Blocks:      &s.store,
		Keys:        s.cfg.Keys,
		Crypto:      s.cfg.Crypto,
		Profiles:    profileNames(),
		FreeSpace:   s.freeSpace,
		DeleteGrace: grace,
		WriteLog:    wlog,
		Now:         s.cfg.Now,
	})
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	if ls, ok := f.LogStats(); ok && (ls.Recovered > 0 || ls.Lost > 0) {
		s.log.Info("took back synced writes not merged before the node stopped",
			"bytes", ls.Recovered, "dropped_records", ls.Lost)
	}
	f.Watch(s.files.tell)
	// What was guarded of the filesystem before -- another pool's, whose
	// inode ids this one's may repeat -- is all let go first (ADR-0043).
	done, err := s.guards.attach(ctx, f)
	if err != nil {
		f.Close()
		return fmt.Errorf("server: %w", err)
	}
	s.fsMu.Lock()
	s.fs = f
	s.fsMu.Unlock()
	done()
	s.access.changed()
	// Private volumes start locked (ADR-0045).
	s.forgetPrivate()
	if err := s.renamed(ctx, f); err != nil {
		s.log.Warn("a volume's rename is not finished; it is tried again at the next rename or start", "err", err)
	}
	s.refreshLocked(ctx)
	return nil
}

// fileWatchers are told of the volumes' changes, whichever filesystem the
// pool opens.
type fileWatchers struct {
	mu   sync.RWMutex
	next int
	fns  map[int]func(vfs.Change)
}

func (w *fileWatchers) tell(c vfs.Change) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, fn := range w.fns {
		fn(c)
	}
}

// WatchFiles calls fn with every change to the volumes, as vfs.FS.Watch
// does, from whichever filesystem the pool opens: the SMB mount drops what
// the kernel cached of other protocols' changes (ADR-0028). fn must return
// quickly. The returned function stops the calls.
func (s *Server) WatchFiles(fn func(vfs.Change)) (stop func()) {
	w := &s.files
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fns == nil {
		w.fns = map[int]func(vfs.Change){}
	}
	id := w.next
	w.next++
	w.fns[id] = fn
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.fns, id)
	}
}

// fileGuards are called before the volumes' changes, on whichever
// filesystem the pool opens (ADR-0043). Each is registered with the
// filesystem itself, so one without any costs a change nothing.
type fileGuards struct {
	mu    sync.Mutex
	next  int
	fns   map[int]vfs.GuardFunc
	fs    *vfs.FS
	stops map[int]func()
}

// attach registers the guards with f, in place of the filesystem before,
// after each has been called for every file. done is called once f is in
// place.
func (g *fileGuards) attach(ctx context.Context, f *vfs.FS) (done func(), err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var dones []func()
	done = func() {
		for _, d := range dones {
			d()
		}
	}
	for _, fn := range g.fns {
		d, err := fn(ctx, nil)
		if err != nil {
			done()
			return nil, err
		}
		dones = append(dones, d)
	}
	for _, stop := range g.stops {
		stop()
	}
	g.fs, g.stops = f, map[int]func(){}
	for id, fn := range g.fns {
		g.stops[id] = f.Guard(fn)
	}
	return done, nil
}

// GuardFiles calls fn before every change to the volumes, as vfs.FS.Guard
// does, on whichever filesystem the pool opens -- and for every file, with
// nil ids, before one is put in place of another: the NFSv4 server recalls
// the delegations its clients cache files under (ADR-0043). The returned
// function stops the calls.
func (s *Server) GuardFiles(fn vfs.GuardFunc) (stop func()) {
	g := &s.guards
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fns == nil {
		g.fns, g.stops = map[int]vfs.GuardFunc{}, map[int]func(){}
	}
	id := g.next
	g.next++
	g.fns[id] = fn
	if g.fs != nil {
		g.stops[id] = g.fs.Guard(fn)
	}
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.fns, id)
		if stop, ok := g.stops[id]; ok {
			stop()
			delete(g.stops, id)
		}
	}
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
	members, err := s.accountRows(ctx, inPool)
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
		wg.Add(7)
		go func() {
			defer wg.Done()
			s.snapshotLoop(ctx)
		}()
		go func() {
			defer wg.Done()
			s.runJournal(ctx, st)
		}()
		go func() {
			defer wg.Done()
			s.sweepLoop(ctx)
		}()
		go func() {
			defer wg.Done()
			s.tangLoop(ctx)
		}()
		go func() {
			defer wg.Done()
			st.RunMaintenance(ctx, stack.MaintenanceOptions{
				Snapshot:    s.cfg.SnapshotEvery,
				PackGrace:   max(time.Hour, 3*s.cfg.SnapshotEvery), // as for released blocks (ADR-0013)
				Attachments: s.attachments,
				OnError: func(task string, err error) {
					s.log.Warn("pool maintenance failed", "task", task, "err", err)
				},
				OnRun: s.taskRan,
			})
		}()
		go func() {
			defer wg.Done()
			s.purgeLoop(ctx)
		}()
		go func() {
			defer wg.Done()
			s.moveLoop(ctx, st)
		}()
		wg.Wait()
	}()
	s.maint = m
}

// journalEvery is how often the journal sends the changes made, and
// journalGap the least time between batches while saves wait; zero is
// Layer 1's default. Variables for the tests.
var journalEvery, journalGap time.Duration

// runJournal keeps the pool's journal (ADR-0066) until ctx is done:
// every change to the pool's records goes to the accounts within seconds.
func (s *Server) runJournal(ctx context.Context, st *stack.Stack) {
	if !fileDatabases(s.cfg) {
		return
	}
	var mu sync.Mutex
	var last string
	var lastAt time.Time
	warn := func(msg string, err error) {
		// Once a minute while the same thing goes wrong.
		mu.Lock()
		defer mu.Unlock()
		if e := err.Error(); e != last || s.now().Sub(lastAt) >= time.Minute {
			last, lastAt = e, s.now()
			s.log.Warn(msg, "err", err)
		}
	}
	// Until it runs, the changes are only on this node, and saves wait.
	s.journal.stopped(nil)
	opts := stack.JournalOptions{
		Every: journalEvery,
		Gap:   journalGap,
		Sources: []stack.JournalSource{
			{Part: "metadata", Watch: sqlitedb.Watched(s.location("metadata"))},
			{Part: "system", Watch: sqlitedb.Watched(s.location("system"))},
		},
		Seal:     s.sealer.SealBytes,
		Profiles: s.volumeProfiles,
		Refusals: s.metrics.UploadRefusals, // fewer batches while accounts refuse (ADR-0068)
		OnError: func(err error) {
			warn("keeping the pool's changes in its accounts failed", err)
		},
	}
	// A new or imported pool's namespace opens after its maintenance
	// starts: the journal starts once it is open, and again if it stops.
	wait := 50 * time.Millisecond
	for {
		if _, err := s.FS(); err == nil {
			err := st.RunJournal(ctx, opts)
			if ctx.Err() != nil {
				return
			}
			s.journal.stopped(err)
			warn("the pool's changes reach its accounts only with each snapshot", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, 5*time.Second)
	}
}

// volumeProfiles names the profiles the pool's volumes use: the journal's
// batches outlast what the strongest of them does (ADR-0066).
func (s *Server) volumeProfiles(ctx context.Context) ([]string, error) {
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	vs, err := f.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range vs {
		p := v.Profile
		if p == "" {
			p = defaultProfile
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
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
		err = s.sys.Export(ctx, sys)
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
	// The copies are taken inside the snapshot, in step with the pool's
	// journal (ADR-0066), and no block they name is held back (ADR-0035).
	if _, err := st.SnapshotWith(ctx, s.attachments); err != nil {
		return err
	}
	// Key slot changes the pool's copy missed (ADR-0044).
	s.saveKeysLater(ctx)
	return nil
}

// Snapshot takes a pool metadata snapshot now.
func (s *Server) Snapshot(ctx context.Context) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if err := s.snapshot(ctx); err != nil {
		return err
	}
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.snapshot", Text: "Saved a copy of the storage pool's records to its accounts."})
	return nil
}

// ---- Pool lifecycle ------------------------------------------------------------------

func validPoolName(name string) error {
	if name == "" || len(name) > 64 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return invalid("pool names are 1-64 printable characters")
	}
	return nil
}

// lifecycles returns the drivers that manage where the placements and the
// namespace live.
func (s *Server) lifecycles() (placements, namespace dbdriver.Lifecycle, err error) {
	pd, err := redundancy.PlacementDriverNamed(s.cfg.Database)
	if err != nil {
		return nil, nil, err
	}
	md, err := meta.DriverNamed(s.cfg.Database)
	if err != nil {
		return nil, nil, err
	}
	return pd.Lifecycle, md.Lifecycle, nil
}

// setAside moves a leftover placement store and namespace out of the way,
// keeping them, so a new or imported pool starts clean.
func (s *Server) setAside(ctx context.Context) {
	pl, ns, err := s.lifecycles()
	if err != nil {
		return
	}
	tag := fmt.Sprintf("old-%d", s.now().Unix())
	if err := pl.Retire(ctx, s.location("placements"), tag); err != nil {
		s.log.Warn("setting aside the old placement store failed", "err", err)
	}
	if err := ns.Retire(ctx, s.location("metadata"), tag); err != nil {
		s.log.Warn("setting aside the old namespace failed", "err", err)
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
	if err := sized(rows); err != nil {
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
	s.setAside(ctx)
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
	s.saveKeysLater(ctx)
	var names []string
	for _, r := range rows {
		names = append(names, r.Name)
	}
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.add", Text: "Made storage pool " + name + " from cloud accounts " + list(names) + "."})
	return nil
}

// adopt records a new or imported pool and puts it in service.
func (s *Server) adopt(ctx context.Context, st *stack.Stack, name string, rows []accountRow) error {
	err := s.update(ctx, func(tx systemstore.Tx) error {
		if err := tx.CreatePool(systemstore.Pool{Name: name, PoolID: st.PoolID, Created: s.now()}); err != nil {
			return err
		}
		for _, r := range rows {
			if err := tx.SetAccountPool(r.Name, true, false); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		st.Close()
		return err
	}
	s.start(st)
	return nil
}

// setMembership records an account's pool membership and draining state.
func (s *Server) setMembership(ctx context.Context, name string, inPool, draining bool) error {
	return s.update(ctx, func(tx systemstore.Tx) error { return tx.SetAccountPool(name, inPool, draining) })
}

// RenamePool gives the storage pool another name. The name is a label,
// shown here and when importing the pool: shares, buckets and addresses go
// by volume and share names, and encryption by the pool's ID.
func (s *Server) RenamePool(ctx context.Context, to string) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if err := validPoolName(to); err != nil {
		return err
	}
	rec, ok, err := s.poolRecord(ctx)
	if err != nil {
		return err
	} else if !ok {
		return ErrNoPool
	}
	if to == rec.Name {
		s.unchanged(ctx)
		return nil
	}
	st := s.store.current()
	if st == nil {
		return fmt.Errorf("%w: the storage pool isn't open yet; try again once it is", ErrConflict)
	}
	// The accounts first: a majority must take the new name.
	if err := st.Rename(ctx, to); err != nil {
		if st.Name == to { // the accounts have it; this node's copy failed
			return err
		}
		s.log.Warn("renaming the storage pool failed", "to", to, "err", err)
		return fmt.Errorf("%w: too few of the pool's accounts answered, so it keeps the name %s. Check the accounts, then try again",
			ErrUnavailable, rec.Name)
	}
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.RenamePool(to) }); err != nil {
		st.Rename(context.WithoutCancel(ctx), rec.Name) // best effort: the accounts follow this node's record
		return err
	}
	s.log.Info("storage pool renamed", "from", rec.Name, "to", to)
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.rename", Text: "Renamed storage pool " + rec.Name + " to " + to + ".",
		Changes: []Change{{What: "Name", From: rec.Name, To: to}}})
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
	if err := sized([]accountRow{r}); err != nil {
		return err
	}
	if err := s.setMembership(ctx, name, true, false); err != nil {
		return err
	}
	if err := s.reload(ctx); err != nil {
		s.setMembership(ctx, name, false, false)
		return err
	}
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.account.add", Text: "Added cloud account " + name + " to the storage pool."})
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
		members, err := s.accountRows(ctx, systemstore.AccountFilter{InPool: true, NotDraining: true, Except: name})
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
	if err := s.setMembership(ctx, name, true, draining); err != nil {
		return err
	}
	if err := st.Redundancy.SetDraining(name, draining); err != nil {
		return err
	}
	if draining {
		if s.job("drain:"+name, func(ctx context.Context) error {
			_, err := st.Redundancy.Drain(ctx, name)
			return err
		}) {
			s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.account.drain", Text: "Started " + jobText("drain:"+name) + ". Its data moves to the other accounts in the background."})
		} else {
			s.unchanged(ctx)
		}
	} else if r.Draining {
		s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.account.keep", Text: "Stopped " + jobText("drain:"+name) + ". It keeps the pool's data again."})
	} else {
		s.unchanged(ctx)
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
	live, _ := s.backendStatus(ctx)
	if b, ok := live[name]; !ok || b.Shards > 0 {
		return fmt.Errorf("%w: %s still holds %d shards; wait for the drain to finish", ErrConflict, name, b.Shards)
	}
	if err := s.setMembership(ctx, name, false, false); err != nil {
		return err
	}
	if err := s.reload(ctx); err != nil {
		s.setMembership(ctx, name, true, true)
		return err
	}
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.account.remove", Text: "Took cloud account " + name + " out of the storage pool."})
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
		j := s.jobs[name]
		t := s.now()
		j.Running, j.Finished = false, &t
		if err != nil {
			j.Error = err.Error()
		}
		s.busyMu.Unlock()
		switch {
		case s.bg.Err() != nil:
			// The node is stopping.
		case err != nil:
			s.recordByNode(Entry{Area: AreaStorage, Action: "job.failed", Text: "Stopped " + jobText(name) + ": " + err.Error() + "."})
		default:
			s.recordByNode(Entry{Area: AreaStorage, Action: "job.done", Text: "Finished " + jobText(name) + "."})
		}
	}()
	return true
}

// jobText says what a job does.
func jobText(name string) string {
	if account, ok := strings.CutPrefix(name, "drain:"); ok {
		return "moving the pool's data off cloud account " + account
	}
	switch name {
	case "scrub:" + string(redundancy.ScrubLight):
		return "a light scrub of the storage pool"
	case "scrub:" + string(redundancy.ScrubDeep):
		return "a deep scrub of the storage pool"
	case "rebalance":
		return "rebalancing the storage pool"
	}
	return name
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
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.scrub", Text: "Started " + jobText("scrub:"+string(mode)) + "."})
	return nil
}

// ---- Status -------------------------------------------------------------------------

// backendStatus is Layer 1's view of each pool member, and the pool's
// balance.
func (s *Server) backendStatus(ctx context.Context) (map[string]redundancy.BackendStatus, redundancy.Balance) {
	out := map[string]redundancy.BackendStatus{}
	var bal redundancy.Balance
	if st := s.store.current(); st != nil {
		if rs, err := st.Redundancy.Status(ctx); err == nil {
			for _, b := range rs.Backends {
				out[b.Name] = b
			}
			bal = rs.Balance
		}
	}
	return out, bal
}

// ---- Rebalancing (ADR-0037) ------------------------------------------------------------

// Rebalance starts moving the pool's data so that every account is left with
// the same free space, across every account. It pauses when the accounts'
// daily limits are near and goes on the next UTC day. It takes over from
// automatic rebalancing.
func (s *Server) Rebalance(ctx context.Context) error {
	st := s.store.current()
	if st == nil {
		return ErrNoPool
	}
	if !s.job("rebalance", func(ctx context.Context) error {
		_, err := st.Redundancy.Rebalance(ctx, redundancy.RebalanceOptions{WaitForLimits: true})
		return err
	}) {
		return fmt.Errorf("%w: rebalancing is already running", ErrConflict)
	}
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.rebalance", Text: "Started " + jobText("rebalance") + "."})
	return nil
}

// StopRebalance stops rebalancing, manual or automatic, at the next shard.
func (s *Server) StopRebalance(ctx context.Context) error {
	st := s.store.current()
	if st == nil {
		return ErrNoPool
	}
	st.Redundancy.StopRebalance()
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.rebalance.stop", Text: "Stopped rebalancing the storage pool."})
	return nil
}

// Space is the pool's room for data, and what rebalancing would gain
// (ADR-0037).
type Space struct {
	// Profile is the redundancy profile the figures are for: the one
	// holding the most data.
	Profile string `json:"profile"`
	// Room is how much more data it can take now; After after rebalancing
	// every account, AutoAfter after automatic rebalancing between the
	// accounts that allow it. -1 when no limit is known.
	Room      int64 `json:"room"`
	After     int64 `json:"after"`
	AutoAfter int64 `json:"auto_after"`
	// ToMove and AutoToMove are the data each would move; Days and
	// AutoDays how many UTC days that takes within the accounts' daily
	// limits, 0 when none applies.
	ToMove     int64 `json:"to_move"`
	AutoToMove int64 `json:"auto_to_move"`
	Days       int   `json:"days"`
	AutoDays   int   `json:"auto_days"`
	// Rebalance is the current or last run; nil when none has run since
	// the pool opened.
	Rebalance *RebalanceRun `json:"rebalance,omitempty"`
}

// RebalanceRun is a rebalancing run.
type RebalanceRun struct {
	Running  bool       `json:"running"`
	Auto     bool       `json:"auto"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished,omitempty"`
	// ToMove is the data it set out to move; Moved what it has.
	ToMove int64 `json:"to_move"`
	Moved  int64 `json:"moved"`
	// PausedUntil is when a run waiting for the next UTC day goes on.
	PausedUntil *time.Time `json:"paused_until,omitempty"`
	// Stopped is why it ended: balanced, daily-limits, stuck or canceled.
	Stopped string `json:"stopped,omitempty"`
	Error   string `json:"error,omitempty"`
}

func spaceOf(bal redundancy.Balance, run redundancy.RebalanceState) *Space {
	sp := &Space{Profile: bal.Profile, ToMove: bal.ToMove, AutoToMove: bal.AutoToMove, Days: bal.Days, AutoDays: bal.AutoDays}
	for _, p := range bal.Profiles {
		if p.Name == bal.Profile {
			sp.Room, sp.After, sp.AutoAfter = p.Room, p.After, p.AutoAfter
		}
	}
	if !run.Started.IsZero() {
		r := &RebalanceRun{Running: run.Running, Auto: run.Auto, Started: run.Started, ToMove: run.ToMove, Moved: run.Moved,
			Stopped: run.Stopped, Error: run.Error}
		if !run.Finished.IsZero() {
			t := run.Finished
			r.Finished = &t
		}
		if !run.PausedUntil.IsZero() {
			t := run.PausedUntil
			r.PausedUntil = &t
		}
		sp.Rebalance = r
	}
	return sp
}

// PoolStatus is the pool at a glance.
type PoolStatus struct {
	Exists  bool      `json:"exists"`
	Name    string    `json:"name,omitempty"`
	ID      string    `json:"id,omitempty"`
	Created time.Time `json:"created,omitempty"`
	// Health is "healthy", "degraded" (some blocks lack redundancy, being
	// repaired), "attention" (an account is unreachable, full or refuses
	// its credentials, or too few take uploads for a volume's profile:
	// Blocked) or "lost" (some blocks cannot be rebuilt: the files
	// using them cannot be read, ADR-0040), the worst that applies.
	Health         string    `json:"health,omitempty"`
	Accounts       []Account `json:"accounts,omitempty"`
	Blocks         int64     `json:"blocks"`
	LogicalBytes   int64     `json:"logical_bytes"`
	StoredBytes    int64     `json:"stored_bytes"`
	DegradedBlocks int64     `json:"degraded_blocks"`
	// LostBlocks are blocks too few of whose shards are left to rebuild
	// them; LostFiles lists the files they leave unreadable.
	LostBlocks     int64      `json:"lost_blocks"`
	RepairQueue    int        `json:"repair_queue"`
	LastLightScrub *time.Time `json:"last_light_scrub,omitempty"`
	LastDeepScrub  *time.Time `json:"last_deep_scrub,omitempty"`
	LastSnapshot   *time.Time `json:"last_snapshot,omitempty"`
	Jobs           []Job      `json:"jobs,omitempty"`
	// Packs reports small blocks packed together (ADR-0022).
	Packs *PackStatus `json:"packs,omitempty"`
	// Space is the room for data and what rebalancing would gain.
	Space *Space `json:"space,omitempty"`
	// Blocked lists the profiles volumes use whose new data can't be
	// saved now: fewer accounts take uploads than they need (ADR-0065).
	Blocked []BlockedProfile `json:"blocked,omitempty"`
	// Changes is the journal: changes to the records reach the accounts
	// as they are made (ADR-0066). Nil when it does not run.
	Changes *ChangesStatus `json:"changes,omitempty"`
	// FastSaves names the volumes with faster saves: their saves return
	// before they reach the accounts (ADR-0067).
	FastSaves []string `json:"fast_saves,omitempty"`
}

// ChangesStatus is the pool's journal at a glance (ADR-0066).
type ChangesStatus struct {
	// Saving: changes go to the accounts within seconds. False until the
	// first snapshot after the node starts.
	Saving bool `json:"saving"`
	// Copies is how many accounts each change goes to.
	Copies int `json:"copies"`
	// Since is when the oldest change not yet in the accounts was made;
	// omitted when every change is there.
	Since *time.Time `json:"since,omitempty"`
	// LastSaved is when changes last reached the accounts.
	LastSaved *time.Time `json:"last_saved,omitempty"`
	// Error says why the changes waiting have not gone up, once tried.
	Error string `json:"error,omitempty"`
	// SlowedTo is set while accounts refuse uploads for sending too fast:
	// changes go at most this often, in seconds, and saves wait longer
	// (ADR-0068).
	SlowedTo float64 `json:"slowed_to,omitempty"`
}

func changesStatus(j *stack.JournalStatus) *ChangesStatus {
	if j == nil {
		return nil
	}
	c := &ChangesStatus{Saving: j.Active, Copies: j.Copies, Error: j.Error}
	if j.Slowed {
		c.SlowedTo = j.Gap.Seconds()
	}
	switch {
	case !j.Since.IsZero():
		t := j.Since
		c.Since = &t
	case j.Pending:
		// Made since the last cycle, which notices them within seconds.
		t := time.Now()
		c.Since = &t
	}
	if !j.LastSaved.IsZero() {
		t := j.LastSaved
		c.LastSaved = &t
	}
	return c
}

// BlockedProfile is a profile that volumes use and too few accounts take
// uploads for: writes to those volumes fail until more do (ADR-0065).
type BlockedProfile struct {
	Profile string `json:"profile"`
	Label   string `json:"label"`
	// Needs is how many accounts its writes need, Taking how many take
	// uploads now.
	Needs   int      `json:"needs"`
	Taking  int      `json:"taking"`
	Volumes []string `json:"volumes"`
}

// blockedProfiles lists the profiles among profiles that volumes use and
// too few accounts take uploads for, with those volumes.
func (s *Server) blockedProfiles(ctx context.Context, profiles []redundancy.ProfileStatus) ([]BlockedProfile, error) {
	var short []redundancy.ProfileStatus
	for _, p := range profiles {
		if p.Taking < p.WriteQuorum {
			short = append(short, p)
		}
	}
	if len(short) == 0 {
		return nil, nil
	}
	f, err := s.FS()
	if err != nil {
		return nil, nil // no file system yet: no volume to write to
	}
	vs, err := f.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	var out []BlockedProfile
	for _, p := range short {
		b := BlockedProfile{Profile: p.Name, Label: p.Name, Needs: p.WriteQuorum, Taking: p.Taking}
		for _, c := range catalogue {
			if c.p.Name == p.Name {
				b.Label = c.label
			}
		}
		for _, v := range vs {
			if v.Profile == p.Name {
				b.Volumes = append(b.Volumes, v.Name)
			}
		}
		if len(b.Volumes) > 0 {
			out = append(out, b)
		}
	}
	return out, nil
}

// PackStatus is how small blocks are packed (ADR-0022).
type PackStatus struct {
	On     bool  `json:"on"`
	Packs  int64 `json:"packs"`
	Pieces int64 `json:"pieces"`
	// Bytes is what the packs take; LiveBytes what their pieces use. The
	// difference is deleted pieces' space, given back by compaction.
	Bytes     int64 `json:"bytes"`
	LiveBytes int64 `json:"live_bytes"`
	// WaitingBlocks and WaitingBytes are small blocks saved on this node's
	// disk only, until their pack goes up.
	WaitingBlocks int   `json:"waiting_blocks"`
	WaitingBytes  int64 `json:"waiting_bytes"`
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
	ps.Blocks, ps.LogicalBytes, ps.DegradedBlocks, ps.LostBlocks = full.Blocks, full.LogicalBytes, full.DegradedBlocks, full.LostBlocks
	ps.RepairQueue, ps.LastSnapshot = full.RepairQueueDepth, full.LastSnapshot
	ps.Changes = changesStatus(full.Records)
	if ps.Changes == nil && fileDatabases(s.cfg) {
		ps.Changes = s.journal.status()
	}
	ps.Space = spaceOf(full.Balance, full.Rebalance)
	ps.Packs = &PackStatus{On: s.cfg.Pack && s.cfg.CacheBytes > 0, Packs: full.Packs, Pieces: full.Pieces,
		Bytes: full.PackBytes, LiveBytes: full.PieceBytes}
	if c := full.Cache; c != nil {
		ps.Packs.WaitingBlocks, ps.Packs.WaitingBytes = c.WaitingBlocks, c.WaitingBytes
	}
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
	if ps.Blocked, err = s.blockedProfiles(ctx, full.Profiles); err != nil {
		return PoolStatus{}, err
	}
	if len(ps.Blocked) > 0 {
		ps.Health = "attention"
	}
	if f, err := s.FS(); err == nil {
		vs, err := f.Volumes(ctx)
		if err != nil {
			return PoolStatus{}, err
		}
		for _, v := range vs {
			if v.FastSaves {
				ps.FastSaves = append(ps.FastSaves, v.Name)
			}
		}
	}
	if ps.LostBlocks > 0 {
		// Only those a file or a snapshot's version still uses count: a lost
		// file deleted stops mattering at once, though its block waits for
		// the grace period before it goes (ADR-0013).
		if ps.LostBlocks, err = s.lostInUse(ctx, st); err != nil {
			return PoolStatus{}, err
		}
	}
	if ps.LostBlocks > 0 {
		ps.Health = "lost"
	}
	return ps, nil
}

// lostInUse counts the lost blocks, as Layer 3 knows them, that a file or
// a snapshot's version still uses.
func (s *Server) lostInUse(ctx context.Context, st *stack.Stack) (int64, error) {
	ids, err := st.Redundancy.LostBlocks(ctx)
	if err != nil {
		return 0, err
	}
	f, err := s.FS()
	if err != nil {
		return int64(len(ids)), nil // no file system yet: count them all
	}
	return f.Referenced(ctx, ids)
}

// LostFiles lists the files lost blocks leave unreadable (ADR-0040), in
// every volume, as they are now. It reads every file's record: the pool
// page asks only when the pool has lost blocks.
func (s *Server) LostFiles(ctx context.Context) ([]vfs.BlockUser, error) {
	st := s.store.current()
	if st == nil {
		return nil, ErrNoPool
	}
	ids, err := st.Redundancy.LostBlocks(ctx)
	if err != nil || len(ids) == 0 {
		return []vfs.BlockUser{}, err
	}
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	files, err := f.FilesUsing(ctx, ids)
	if files == nil {
		files = []vfs.BlockUser{}
	}
	return files, err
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
	// Keys says what importing it needs (ADR-0044): "held", nothing, this
	// node holds its keys; "slots", its recovery key or a passphrase, of
	// the kinds Unlock lists; "legacy", a pool from before key slots, the
	// recovery key downloaded then, unless this node was started with it;
	// "" when its key slots could not be read.
	Keys   string   `json:"keys"`
	Unlock []string `json:"unlock,omitempty"`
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
		fp.Keys, fp.Unlock = s.poolKeys(ctx, pool.NewVault(id, backends))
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
	// Changes are the changes made after the snapshot that came back
	// from the pool's journal (ADR-0066); nil when it kept none.
	Changes *ImportedChanges `json:"changes,omitempty"`
}

// ImportedChanges says how far the journal brought an import past its
// snapshot.
type ImportedChanges struct {
	// Batches counts the batches of changes applied; Through is when the
	// last was made: the pool is as it was then.
	Batches int       `json:"batches"`
	Through time.Time `json:"through"`
	// Stopped says why later changes could not be brought back, if any
	// were found.
	Stopped string `json:"stopped,omitempty"`
	// Failed names records left as the snapshot had them: "metadata"
	// (volumes and files), "system" (users and shares).
	Failed []string `json:"failed,omitempty"`
}

// ImportPool adopts an existing pool from the named accounts: its blocks,
// its volumes and files from the newest metadata snapshot, and the shares
// and share users recorded with it. Accounts the pool used must be
// registered here under the same names. secret opens the pool's key slots:
// one of its recovery keys or passphrases (ADR-0044); none is needed when
// this node holds its keys.
func (s *Server) ImportPool(ctx context.Context, poolID string, accounts []string, secret string) (ImportReport, error) {
	rep, err := s.importPool(ctx, poolID, accounts, secret)
	if err == nil {
		// The pool's people may hold private volumes' keys and, at this
		// node's own level, unlock it (ADR-0049).
		s.privateChanged(ctx)
	}
	return rep, err
}

// importPool is ImportPool, under poolMu.
func (s *Server) importPool(ctx context.Context, poolID string, accounts []string, secret string) (ImportReport, error) {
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
	if err := sized(rows); err != nil {
		return rep, err
	}
	cfg, backends, err := s.backendsFor(ctx, rows)
	if err != nil {
		return rep, err
	}
	cfg.Profiles, cfg.DefaultProfile = nil, "" // adopt the superblock's
	id := poolID
	if id == "" {
		if ids, err := pool.Discover(ctx, backends); err == nil && len(ids) == 1 {
			id = ids[0]
		}
	}
	var unlocked *keys.Unlocked
	if redundancy.ValidatePoolID(id) == nil {
		if unlocked, err = s.unlockPool(ctx, pool.NewVault(id, backends), secret); err != nil {
			return rep, err
		}
	}
	plDriver, nsDriver, err := s.lifecycles()
	if err != nil {
		return rep, err
	}
	s.setAside(ctx)
	st, ir, err := stack.Import(ctx, cfg, backends, poolID)
	if err != nil {
		plDriver.Remove(ctx, s.location("placements"))
		return rep, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	rep.Name, rep.ID = ir.Name, ir.PoolID
	if ir.Snapshot != nil {
		t := ir.Snapshot.Taken
		rep.Snapshot = &t
	}
	fail := func(err error) (ImportReport, error) {
		st.Close()
		s.setAside(ctx)
		return rep, err
	}
	// Snapshot parts arrive sealed; they are opened into the portable
	// snapshot format in a scratch directory, then installed or merged.
	scratch, err := os.MkdirTemp(s.cfg.DataDir, ".import-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(scratch)
	restore := func(part string) (string, bool, error) {
		if !slices.Contains(ir.Attachments, part) {
			return "", false, nil
		}
		dst := filepath.Join(scratch, part+".db")
		sealed := dst + ".sealed"
		if err := st.RestoreAttachment(ctx, part, sealed); err != nil {
			return "", false, fmt.Errorf("%w: restore %s: %v", ErrUnavailable, part, err)
		}
		if err := s.sealer.OpenFile(ctx, sealed, dst); err != nil {
			return "", false, fmt.Errorf("%w: the pool's metadata is sealed with a key this node lacks; give the pool's recovery key or a passphrase: %v", ErrDenied, err)
		}
		return dst, true, nil
	}
	// The changes made after the snapshot, as far as the journal kept
	// them, go on each record before it is used (ADR-0066). One that
	// cannot take them stays as the snapshot had it.
	apply := func(part, path string) {
		if err := ir.ApplyJournal(ctx, part, path); err != nil {
			s.log.Warn("bringing back the changes made after the pool's last snapshot failed", "records", part, "err", err)
		}
	}
	if snap, ok, err := restore("metadata"); err != nil {
		return fail(err)
	} else if ok {
		apply("metadata", snap)
		if err := nsDriver.Install(ctx, s.location("metadata"), snap); err != nil {
			return fail(err)
		}
	}
	sysPath, gotSystem, err := restore("system")
	if err != nil {
		return fail(err)
	}
	if gotSystem {
		apply("system", sysPath)
	}
	if j := ir.Journal; j != nil {
		rep.Changes = &ImportedChanges{Batches: j.Batches, Through: j.Through, Stopped: j.Stopped, Failed: j.Failed}
	}
	if unlocked != nil {
		if err := s.cfg.Keeper.Adopt(unlocked); err != nil {
			return fail(fmt.Errorf("server: adopting the pool's keys: %w", err))
		}
	}
	if err := s.adopt(ctx, st, ir.Name, rows); err != nil {
		return fail(err)
	}
	if err := s.openFS(ctx); err != nil {
		s.stopPool()
		s.update(ctx, func(tx systemstore.Tx) error { return tx.DeletePool() })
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
		s.access.changed()
		if err != nil {
			s.log.Warn("restoring shares from the imported pool failed", "err", err)
		}
		if err := s.ensureIDs(ctx); err != nil {
			s.log.Warn("giving ids to users and groups after the import failed", "err", err)
		}
		s.changes.notify()
	}
	s.saveKeysLater(ctx)
	s.Record(ctx, Entry{Area: AreaStorage, Action: "pool.import", Text: "Imported storage pool " + rep.Name + ", with " + count(rep.Volumes, "volume", "volumes") +
		", " + count(rep.Shares, "share", "shares") + " and " + count(rep.Users, "user", "users") + "."})
	return rep, nil
}
