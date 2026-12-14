package vfs

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Saves (ADR-0067). A save -- a sync, a flush, a close of a handle that
// wrote -- returns once what it saved is in the clouds: its blocks, and
// the records naming them. A volume with faster saves keeps the older
// promise: a save is durable on the node's disk when it returns, and in
// the clouds within seconds (ADR-0035, ADR-0054).

// ErrNotSaved is a save that waited SaveWait and is not in the clouds yet.
// What it saved is on the node, and goes on being sent.
var ErrNotSaved = errors.New("not stored off this node yet; it is still being sent")

// defaultSaveWait is how long a save waits for the clouds: below the time
// SMB clients give a request.
const defaultSaveWait = 30 * time.Second

// SaveWaits is how long a volume's saves waited for the clouds since the
// node started.
type SaveWaits struct {
	// Saves counts the saves that waited; Failed, those that gave up;
	// Waited is the time they waited in all.
	Saves, Failed uint64
	Waited        time.Duration
	// Average and Longest are of the last saves, up to recentSaves.
	Average, Longest time.Duration
}

// recentSaves is how many saves SaveWaits.Average and Longest are of.
const recentSaves = 100

type saveStats struct {
	mu  sync.Mutex
	vol map[int64]*volumeSaves
}

type volumeSaves struct {
	total  SaveWaits
	recent [recentSaves]time.Duration
	n      int // saves in recent, at most recentSaves
	next   int
}

func (s *saveStats) record(vol int64, d time.Duration, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vol == nil {
		s.vol = map[int64]*volumeSaves{}
	}
	v := s.vol[vol]
	if v == nil {
		v = &volumeSaves{}
		s.vol[vol] = v
	}
	v.total.Saves++
	v.total.Waited += d
	if failed {
		v.total.Failed++
	}
	v.recent[v.next] = d
	v.next = (v.next + 1) % recentSaves
	v.n = min(v.n+1, recentSaves)
}

func (s *saveStats) of(vol int64) SaveWaits {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.vol[vol]
	if v == nil {
		return SaveWaits{}
	}
	out := v.total
	var sum time.Duration
	for _, d := range v.recent[:v.n] {
		sum += d
		out.Longest = max(out.Longest, d)
	}
	if v.n > 0 {
		out.Average = sum / time.Duration(v.n)
	}
	return out
}

// awaitSave waits for a save of the volume vol, at most SaveWait, and
// counts how long it took.
func (f *FS) awaitSave(ctx context.Context, vol int64, wait func(context.Context) error) error {
	start := time.Now()
	wctx, cancel := context.WithTimeout(ctx, f.opts.SaveWait)
	defer cancel()
	err := wait(wctx)
	f.saves.record(vol, time.Since(start), err != nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotSaved, err)
	}
	return nil
}

// FastSaves reports whether the volume has faster saves: they return once
// durable on the node's disk, not once in the clouds.
func (v *Volume) FastSaves() bool {
	return v.fs.changes.fastSaves(v.rec)
}

// saver returns the pool as a blockstore.Saver if the volume's saves wait
// for the clouds: none with faster saves, nor on a pool that cannot tell.
func (v *Volume) saver() (blockstore.Saver, bool) {
	if v.at != nil || v.FastSaves() {
		return nil, false
	}
	s, ok := v.fs.blocks.(blockstore.Saver)
	return s, ok
}

// Save returns once every change made so far to the pool's records -- the
// volume's names, folders and files, and the rest -- is in the clouds, as
// a file's save does. With faster saves it returns at once. A mount's
// folder sync comes here.
func (v *Volume) Save(ctx context.Context) error {
	s, ok := v.saver()
	if !ok {
		return nil
	}
	return v.fs.awaitSave(ctx, v.rec.ID, s.Saving(nil))
}

// SaveFile waits, as a save does, until the file at p is in the clouds:
// its blocks, and the records naming it there (ADR-0067). It is the save
// of a file written aside and put in place -- an upload -- whose own close
// was not one (File.CloseUnsaved).
func (v *Volume) SaveFile(ctx context.Context, p string) error {
	s, ok := v.saver()
	if !ok {
		return nil
	}
	c, err := clean(p)
	if err != nil {
		return pathErr("save", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err != nil {
		return pathErr("save", c, err)
	}
	var ids []blockstore.BlockID
	if n.Kind == meta.File && len(n.Content) > 0 {
		if ids, err = blocksOf(n.Content); err != nil {
			return pathErr("save", c, err)
		}
	}
	return pathErr("save", c, v.fs.awaitSave(ctx, v.rec.ID, s.Saving(ids)))
}

// SetFastSaves turns a volume's faster saves on or off, at once, for the
// handles open on it too. Saves begun before keep their promise.
func (f *FS) SetFastSaves(ctx context.Context, name string, on bool) error {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	if err := f.meta.SetFastSaves(ctx, v.ID, on); err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	f.changes.setFast(v.ID, on)
	return nil
}

// noWait is the wait of a save with nothing to wait for.
func noWait() error { return nil }

// startSave begins saving what the handle committed since its last save
// that went through, and returns the wait for it. The wait holds nothing:
// the file is free to other handles, and to this one, meanwhile. Saves
// begun together share a wait; one begun after another handle's commit
// waits for it too. Called with f.mu held, on a volume whose saves wait.
func (f *File) startSave(ctx context.Context, s blockstore.Saver, op string) func() error {
	if f.saved == f.commits {
		return noWait
	}
	gen := f.commits
	ids := make([]blockstore.BlockID, 0, len(f.toSave))
	for id := range f.toSave {
		ids = append(ids, id)
	}
	wait := s.Saving(ids)
	return func() error {
		if err := f.v.fs.awaitSave(ctx, f.v.rec.ID, wait); err != nil {
			return f.err(op, err) // the handle's next save waits for them again
		}
		f.mu.Lock()
		f.saved = max(f.saved, gen)
		for _, id := range ids {
			delete(f.toSave, id)
		}
		f.mu.Unlock()
		return nil
	}
}

// committed notes a commit's blocks for the handle's next save: those it
// published, less those it released. Called with f.mu held.
func (f *File) committed(publish, release []blockstore.BlockID) {
	f.commits++
	if f.toSave == nil {
		f.toSave = map[blockstore.BlockID]bool{}
	}
	for _, id := range publish {
		f.toSave[id] = true
	}
	for _, id := range release {
		delete(f.toSave, id)
	}
}

// storeLeft stores in the pool what the handle's earlier syncs left on the
// node's disk: blocks waiting (ADR-0035) and logged writes (ADR-0054), as
// Close does. Called with f.mu held.
func (f *File) storeLeft(ctx context.Context) error {
	if err := f.storeWaiting(ctx); err != nil {
		return err
	}
	return f.settleLogged(ctx)
}
