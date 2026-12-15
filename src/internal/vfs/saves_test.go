package vfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// Saves wait for the clouds (ADR-0067): a sync, a flush, a close of a
// handle that wrote, returns once the pool says its blocks and the records
// naming them are there -- unless the volume has faster saves.

// saverStore is a pool that tells saves when they are in the clouds: a
// save waits until the test opens the gate.
type saverStore struct {
	blockstore.BlockStore
	mu    sync.Mutex
	saves [][]blockstore.BlockID // the blocks of each save begun
	gate  chan struct{}
}

func (s *saverStore) Saving(ids []blockstore.BlockID) func(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves = append(s.saves, slices.Clone(ids))
	gate := s.gate
	return func(ctx context.Context) error {
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// open lets every save waiting, and every save after, through.
func (s *saverStore) open() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.gate:
	default:
		close(s.gate)
	}
}

// shut makes saves from now on wait again.
func (s *saverStore) shut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate = make(chan struct{})
}

func (s *saverStore) begun() [][]blockstore.BlockID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.saves)
}

// begunAtLeast returns the saves begun once there are at least n, for
// saves begun in the background: under a busy machine, the 50 ms a test
// waits to see a save still waiting may pass before it has begun.
func (s *saverStore) begunAtLeast(n int) [][]blockstore.BlockID {
	deadline := time.Now().Add(10 * time.Second)
	for {
		saves := s.begun()
		if len(saves) >= n || time.Now().After(deadline) {
			return saves
		}
		time.Sleep(time.Millisecond)
	}
}

func saverFixture(t *testing.T, wait time.Duration) (*fixture, *saverStore) {
	s := &saverStore{gate: make(chan struct{})}
	x := newFixture(t, func(o *Options) {
		s.BlockStore = o.Blocks
		o.Blocks = s
		o.SaveWait = wait
	})
	t.Cleanup(s.open) // nothing may wait when the fixture closes
	return x, s
}

// inBackground runs fn, and returns its error once it is done.
func inBackground(fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	return done
}

func stillWaiting(t *testing.T, done <-chan error, what string) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s returned before it was in the clouds: %v", what, err)
	case <-time.After(50 * time.Millisecond):
	}
}

func finished(t *testing.T, done <-chan error, what string) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s still waits", what)
	}
}

// TestSavesWaitForTheClouds: a sync, a flush and a close each wait for
// the pool, with the blocks the handle's commits published; meanwhile the
// file is free to other handles.
func TestSavesWaitForTheClouds(t *testing.T) {
	x, s := saverFixture(t, time.Minute)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	data := pattern(2*tBlock+10, 1)
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	sync := inBackground(f.Sync)
	stillWaiting(t, sync, "a sync")
	// The save begins once the sync has committed, and only then do other
	// handles see the writes: on a busy machine, maybe after the 50 ms.
	saves := s.begunAtLeast(1)
	if len(saves) != 1 {
		t.Fatalf("%d saves begun, want 1", len(saves))
	}
	// Another handle reads and writes the file meanwhile; this one reads.
	other := mustOpen(t, v, "f", os.O_RDWR)
	got := make([]byte, len(data))
	if _, err := other.ReadAt(got, 0); err != nil || string(got) != string(data) {
		t.Fatalf("another handle read %q, %v while a save waited", got, err)
	}
	if _, err := f.ReadAt(got[:5], 0); err != nil {
		t.Fatalf("the saving handle could not read while its save waited: %v", err)
	}
	if ids := x.blocksOfFile(v, "f"); !sameIDs(saves[0], ids) {
		t.Errorf("the save waits for %d blocks, want the file's %d", len(saves[0]), len(ids))
	}
	s.open()
	finished(t, sync, "a sync")

	// Nothing new: no wait. A read-only handle's close: no wait.
	s.shut()
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if n := len(s.begun()); n != 1 {
		t.Errorf("syncs and closes with nothing new began %d saves, want none", n-1)
	}

	if _, err := f.WriteAt([]byte("flushed"), 3); err != nil {
		t.Fatal(err)
	}
	flush := inBackground(func() error { return f.FlushContext(ctx) })
	stillWaiting(t, flush, "a flush")
	s.open()
	finished(t, flush, "a flush")

	s.shut()
	if _, err := f.WriteAt([]byte("closed"), 40); err != nil {
		t.Fatal(err)
	}
	closed := inBackground(f.Close)
	stillWaiting(t, closed, "a close")
	s.open()
	finished(t, closed, "a close")
	if n := len(s.begun()); n != 3 {
		t.Errorf("%d saves begun, want 3: the sync, the flush, the close", n)
	}
}

func sameIDs(a, b []blockstore.BlockID) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	cmp := func(x, y blockstore.BlockID) int { return slices.Compare(x[:], y[:]) }
	slices.SortFunc(a, cmp)
	slices.SortFunc(b, cmp)
	return slices.Equal(a, b)
}

// TestFastSaves: a volume with faster saves never waits for the clouds,
// and the setting holds for handles already open and after a restart.
func TestFastSaves(t *testing.T) {
	x, s := saverFixture(t, time.Minute)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	if err := x.fs.SetFastSaves(ctx, "v", true); err != nil {
		t.Fatal(err)
	}
	if !v.FastSaves() {
		t.Fatal("a Volume looked up before did not see faster saves")
	}
	if _, err := f.WriteAt(pattern(tBlock, 2), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := v.Save(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(s.begun()); n != 0 {
		t.Errorf("faster saves began %d saves", n)
	}
	info, err := v.Info(ctx)
	if err != nil || !info.FastSaves {
		t.Fatalf("volume info: %+v, %v", info, err)
	}
	if err := x.fs.SetFastSaves(ctx, "missing", true); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("faster saves for a volume that isn't there: %v", err)
	}

	// Off again: the next save waits.
	if err := x.fs.SetFastSaves(ctx, "v", false); err != nil {
		t.Fatal(err)
	}
	g := mustOpen(t, v, "f", os.O_RDWR)
	if _, err := g.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	closed := inBackground(g.Close)
	stillWaiting(t, closed, "a close with faster saves off")
	s.open()
	finished(t, closed, "a close with faster saves off")
}

// TestSaveGivesUp: a save not in the clouds within SaveWait fails with
// ErrNotSaved, and the handle's next save waits for it again. The waits
// are counted.
func TestSaveGivesUp(t *testing.T) {
	x, s := saverFixture(t, 50*time.Millisecond)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	if _, err := f.WriteAt(pattern(tBlock, 3), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); !errors.Is(err, ErrNotSaved) {
		t.Fatalf("a save out of time: %v", err)
	}
	s.open()
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	saves := s.begun()
	if len(saves) != 2 || !sameIDs(saves[0], saves[1]) {
		t.Errorf("saves begun: %d, want the failed one again", len(saves))
	}
	info, _ := v.Info(ctx)
	if w := info.Saves; w.Saves != 2 || w.Failed != 1 || w.Longest < 50*time.Millisecond || w.Average <= 0 {
		t.Errorf("save waits: %+v", w)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCommitIsNoSave: a commit for a paused writer does not wait; the
// handle's next save waits for what it published.
func TestCommitIsNoSave(t *testing.T) {
	x, s := saverFixture(t, time.Minute)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	if _, err := f.WriteAt(pattern(tBlock+5, 4), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.CommitContext(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(s.begun()); n != 0 {
		t.Fatalf("a commit began %d saves", n)
	}
	committed := x.blocksOfFile(v, "f")
	closed := inBackground(f.Close)
	stillWaiting(t, closed, "the close after a commit")
	if saves := s.begunAtLeast(1); len(saves) != 1 || !sameIDs(saves[0], committed) {
		t.Errorf("the close waits for %v, want the commit's blocks", saves)
	}
	s.open()
	finished(t, closed, "the close after a commit")
}

// TestSharedHandleSaves: writers sharing a handle each wait for their own
// save, whichever began first.
func TestSharedHandleSaves(t *testing.T) {
	x, s := saverFixture(t, time.Minute)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
	if _, err := f.WriteAt(pattern(tBlock, 5), 0); err != nil {
		t.Fatal(err)
	}
	first := inBackground(func() error { return f.SyncRangeContext(ctx, 0, tBlock) })
	stillWaiting(t, first, "the first writer's sync")
	if _, err := f.WriteAt(pattern(tBlock, 6), tBlock); err != nil {
		t.Fatal(err)
	}
	second := inBackground(func() error { return f.SyncRangeContext(ctx, tBlock, tBlock) })
	stillWaiting(t, second, "the second writer's sync")
	if n := len(s.begunAtLeast(2)); n != 2 {
		t.Fatalf("%d saves begun, want one each", n)
	}
	s.open()
	finished(t, first, "the first writer's sync")
	finished(t, second, "the second writer's sync")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestFolderSave: a volume's Save waits for the records alone.
func TestFolderSave(t *testing.T) {
	x, s := saverFixture(t, time.Minute)
	v := x.volume("v", 0)
	if err := v.Mkdir(ctx, "/d", 0o755); err != nil {
		t.Fatal(err)
	}
	done := inBackground(func() error { return v.Save(ctx) })
	stillWaiting(t, done, "a folder sync")
	if saves := s.begunAtLeast(1); len(saves) != 1 || len(saves[0]) != 0 {
		t.Errorf("a folder sync began %v, want a save of no blocks", saves)
	}
	s.open()
	finished(t, done, "a folder sync")
}

// TestUploadWaitsForItsName: an upload is saved once, when it is put
// where it goes: its pieces are written without waiting, and the last
// step waits for the whole file, its blocks and its new name.
func TestUploadWaitsForItsName(t *testing.T) {
	x, s := saverFixture(t, time.Minute)
	v := x.volume("v", 0)
	data := pattern(tBlock+5, 3)
	u, err := v.StartUpload(ctx, "/up.bin", int64(len(data)), "admin")
	if err != nil {
		t.Fatal(err)
	}
	before := len(s.begun())
	for off := 0; off < len(data); off += tBlock {
		piece := data[off:min(off+tBlock, len(data))]
		if _, err := v.WriteUpload(ctx, u.ID, int64(off), bytes.NewReader(piece)); err != nil {
			t.Fatal(err)
		}
	}
	if saves := s.begun()[before:]; len(saves) != 0 {
		t.Errorf("writing an upload's pieces began saves %v", saves)
	}
	var to string
	done := inBackground(func() (err error) {
		to, err = v.FinishUpload(ctx, u.ID, ExistsFail, "admin")
		return err
	})
	stillWaiting(t, done, "putting an upload in place")
	saves := s.begunAtLeast(before + 1)[before:]
	if len(saves) != 1 || len(saves[0]) != 2 {
		t.Errorf("putting an upload in place began %v, want one save of its two blocks", saves)
	}
	s.open()
	finished(t, done, "putting an upload in place")
	if got, err := v.ReadFile(ctx, "/up.bin"); to != "/up.bin" || err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the upload at %q: %d bytes, %v", to, len(got), err)
	}
	if b, err := v.Stat(ctx, "/up.bin"); err != nil || len(saves) == 1 && !sameIDs(saves[0], blocksIn(t, v, "/up.bin")) {
		t.Errorf("the save's blocks %v are not the file's (%+v, %v)", saves, b, err)
	}
}

// blocksIn is the blocks of the file at p.
func blocksIn(t *testing.T, v *Volume, p string) []blockstore.BlockID {
	t.Helper()
	n, err := v.lookup(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := blocksOf(n.Content)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}
