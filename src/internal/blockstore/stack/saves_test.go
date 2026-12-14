package stack

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

// Saves (ADR-0067): a save returns once its blocks, and every change to
// the records made before it, are in the accounts.

// begin begins a save and waits for it in the background.
func begin(s *Stack, ids ...blockstore.BlockID) <-chan error {
	wait := s.Saving(ids)
	done := make(chan error, 1)
	go func() { done <- wait(ctx) }()
	return done
}

// waiting checks a save has not returned yet.
func waiting(t *testing.T, done <-chan error, when string) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s, the save returned: %v", when, err)
	case <-time.After(50 * time.Millisecond):
	}
}

// returned waits for a save to return, and checks it saved.
func returned(t *testing.T, done <-chan error, when string) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s, the save is still waiting", when)
	}
}

// TestSaveWaitsForItsBatch: a save returns once the batch cut after it is
// in the accounts, not before; a node lost then has it back on import.
func TestSaveWaitsForItsBatch(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	j := journalled(t, e, l)
	l.save(e.stack, "a", 1, 2000)
	done := begin(e.stack)
	select {
	case <-j.soon:
	default:
		t.Error("a save did not ask for a cut")
	}
	waiting(t, done, "before a cut")
	cycleNow(t, j)
	waiting(t, done, "with its batch cut and not uploaded")
	uploadNow(t, j)
	returned(t, done, "with its batch uploaded")

	want := l.files()
	lose(t, e, l)
	s, _, got := importAgain(t, e)
	sameFiles(t, got, want)
	readable(t, s, got)
}

// TestSavesShareABatch: saves begun before a cut share its batch; one
// begun while a batch goes up waits for the next.
func TestSavesShareABatch(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	j := journalled(t, e, l)
	l.save(e.stack, "a", 1, 2000)
	first := begin(e.stack)
	l.save(e.stack, "b", 2, 2000)
	second := begin(e.stack)
	before := journalObjects(e)
	cycleNow(t, j)
	l.save(e.stack, "c", 3, 2000)
	third := begin(e.stack)
	cycleNow(t, j) // a batch waits to go up: no cut
	uploadNow(t, j)
	returned(t, first, "the first save")
	returned(t, second, "the second save")
	if n := journalObjects(e) - before; n != 2 {
		t.Errorf("two saves before a cut sent %d batch copies, want 2: one batch on two accounts", n)
	}
	waiting(t, third, "a save after the cut, before the next")
	cycleNow(t, j)
	uploadNow(t, j)
	returned(t, third, "the third save")
}

// TestSaveWithNothingNew: a save whose changes went in a batch already
// waits only for that batch.
func TestSaveWithNothingNew(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	j := journalled(t, e, l)
	l.save(e.stack, "a", 1, 2000)
	cycleNow(t, j)
	done := begin(e.stack)
	cycleNow(t, j) // nothing to cut; a batch waits to go up
	waiting(t, done, "with the batch holding its changes not uploaded")
	uploadNow(t, j)
	cycleNow(t, j) // nothing to cut: every change is in the accounts
	returned(t, done, "with nothing left to send")
}

// TestSaveUploadsItsBlocks: a save's blocks go up at once -- a small one
// in a pack of its own -- even with no journal to wait for.
func TestSaveUploadsItsBlocks(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	id, data := blockstoretest.NewBlock(7, 3000)
	if err := e.stack.Put(ctx, id, data); err != nil {
		t.Fatal(err)
	}
	if len(e.stack.Cache.Pending()) == 0 {
		t.Fatal("a small block went up before its pack was due")
	}
	returned(t, begin(e.stack, id), "a save without a journal")
	if p := e.stack.Cache.Pending(); len(p) != 0 {
		t.Errorf("after the save, %d blocks wait in the cache", len(p))
	}
	if _, err := e.stack.Redundancy.Stat(ctx, id); err != nil {
		t.Errorf("the saved block is not in the pool: %v", err)
	}
}

// TestSaveWaitsForTheFirstSnapshot: after a restart, until the new
// epoch's first snapshot is in, a save waits for it; the snapshot holds
// its changes.
func TestSaveWaitsForTheFirstSnapshot(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	j, err := e.stack.startJournal(ctx, JournalOptions{Sources: []JournalSource{{Part: "metadata", Watch: l.watch}}, Seal: seal})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.stop)
	l.save(e.stack, "a", 1, 2000)
	done := begin(e.stack)
	cycleNow(t, j)
	waiting(t, done, "before the epoch's first snapshot")
	snapshotNow(t, e, l)
	returned(t, done, "with the first snapshot in")

	// A save begun while the snapshot copies waits for a cut after it.
	l.save(e.stack, "b", 2, 2000)
	sc := j.beginSnapshot(ctx)
	late := begin(e.stack)
	sc.abort()
	waiting(t, late, "after a cut begun before the save")
	cycleNow(t, j)
	uploadNow(t, j)
	returned(t, late, "with a batch cut after it")
}

// TestSaveOutlivesItsJournal: a journal that stops hands its saves to the
// next, whose first snapshot holds their changes. With no journal meant to
// run, a save waits for its blocks alone.
func TestSaveOutlivesItsJournal(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	e.stack.cfg.Journal = true
	j := journalled(t, e, l)
	l.save(e.stack, "a", 1, 2000)
	done := begin(e.stack)
	j.stop()
	waiting(t, done, "with no journal running")
	j2, err := e.stack.startJournal(ctx, JournalOptions{Sources: []JournalSource{{Part: "metadata", Watch: l.watch}}, Seal: seal})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j2.stop)
	waiting(t, done, "before the new journal's first snapshot")
	snapshotNow(t, e, l)
	returned(t, done, "with the new journal's first snapshot in")

	j2.stop()
	e.stack.cfg.Journal = false
	returned(t, begin(e.stack), "with no journal meant to run")
}

// TestSaveEndsWithTheStack: a save waiting for a journal fails when the
// stack closes, and one whose time is up says why.
func TestSaveEndsWithTheStack(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	e.stack.cfg.Journal = true
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := e.stack.Saving(nil)(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a save out of time: %v", err)
	}
	done := begin(e.stack)
	waiting(t, done, "with no journal running")
	e.stack.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("a save when the stack closed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a save still waits after the stack closed")
	}
	e.stack = nil
}

// TestRunJournalCutsForSaves: the running journal cuts at once for a
// save, then no sooner than a Gap after its last cut.
func TestRunJournalCutsForSaves(t *testing.T) {
	e := newEnv(t, 4, packingCache())
	l := newL3(t, t.TempDir())
	rctx, stop := context.WithCancel(ctx)
	ran := make(chan error, 1)
	go func() {
		ran <- e.stack.RunJournal(rctx, JournalOptions{Sources: []JournalSource{{Part: "metadata", Watch: l.watch}}, Seal: seal,
			Every: time.Hour, Gap: 300 * time.Millisecond})
	}()
	t.Cleanup(func() {
		stop()
		<-ran
	})
	select {
	case <-e.stack.snapWanted:
	case <-time.After(10 * time.Second):
		t.Fatal("the journal did not ask for a snapshot")
	}
	snapshotNow(t, e, l)

	l.save(e.stack, "a", 1, 2000)
	start := time.Now()
	returned(t, begin(e.stack), "the first save")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the first save waited %v with every account up", d)
	}
	l.save(e.stack, "b", 2, 2000)
	start = time.Now()
	returned(t, begin(e.stack), "the second save")
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Errorf("the second save waited %v: its cut came sooner than the gap after the first", d)
	}

	// With the accounts down, a save waits until they are back.
	for _, p := range e.providers {
		p.SetOffline(true)
	}
	l.save(e.stack, "c", 3, 2000) // in the cache: its pack can't go up
	done := begin(e.stack)
	time.Sleep(time.Second)
	waiting(t, done, "with every account offline")
	for _, p := range e.providers {
		p.SetOffline(false)
	}
	returned(t, done, "with the accounts back")
}
