package stack

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

// The journal (ADR-0066). Every change to the pool's records -- the
// placements here, Layer 3's namespace and the node's system database --
// goes to the accounts within seconds, not only with the next snapshot:
//
//  1. While changes are made, every few seconds, a cycle reads the rows
//     changed in Layer 3's databases (sqlitedb.Watch).
//  2. It uploads every block not yet uploaded: the records just read may
//     name them, and a record never goes up before its blocks.
//  3. It reads the placements changed, which now hold those blocks.
//  4. It seals the three as one numbered batch, which goes whole to as
//     many accounts as the strongest protection in use needs
//     (redundancy.PutRecord), one batch at a time, in order.
//
// A snapshot runs its copies inside a cycle, so it knows exactly which
// batches follow it (pool.JournalRef). Import restores the snapshot, then
// applies the batches in order up to the first one missing.
//
// Each start of the journal begins an epoch: its batches follow only a
// snapshot of the same epoch, so the journal asks for one at once, and
// its batches go up once that snapshot is in the pool. Until then the
// changes are in the epoch before, as far as it went.
//
// A save waits for the journal (ADR-0067). Cuts are numbered as they
// begin; a save takes the number of the next (ticket), which is cut as
// soon as the batch before it is up -- at most one a Gap, longer while the
// accounts refuse uploads for rate (ADR-0068) -- and waits until it has
// ended and every batch up to it is in the accounts (wait). Saves made
// while a batch goes up share the next cut.

// JournalSource is one of Layer 3's databases the journal keeps.
type JournalSource struct {
	// Part is the snapshot part holding the database: "metadata", "system".
	Part  string
	Watch *sqlitedb.Watch
}

// JournalOptions configure a journal (RunJournal).
type JournalOptions struct {
	// Sources are Layer 3's databases. Their records name blocks, so they
	// are read before blocks are uploaded.
	Sources []JournalSource
	// Seal encrypts a batch; Config.OpenRecords opens it on import.
	Seal func(ctx context.Context, plain []byte) ([]byte, error)
	// Profiles returns the profiles the pool's volumes use: batches go to
	// as many accounts as the strongest of them needs. Nil means every
	// profile.
	Profiles func(ctx context.Context) ([]string, error)
	// Every is how often a batch is cut while changes are made. Default 5 s.
	Every time.Duration
	// Gap is the least time between cuts while saves wait for one
	// (ADR-0068). Saves made while a batch goes up share the next; Gap
	// bounds the batches a second when the accounts answer at once.
	// Default 100 ms.
	Gap time.Duration
	// Refusals, if set, counts the uploads the accounts refused for rate
	// since start-up; it only grows. When it grows, the least time between
	// cuts becomes backoffFirst, then doubles at each cut that finds it
	// grown again, up to backoffMax; after quietAfter with no new refusal,
	// it halves at each cut back to Gap.
	Refusals func() uint64
	// OnError, if set, is told why a cycle or an upload failed.
	OnError func(error)
}

const (
	defaultJournalEvery = 5 * time.Second
	defaultJournalGap   = 100 * time.Millisecond
	// The least time between cuts while the accounts refuse uploads for
	// rate (ADR-0068): from backoffFirst, doubling, to backoffMax; back
	// down once they have not for quietAfter. A burst of refusals -- a
	// snapshot's uploads, a big copy -- then slows saves for seconds, not
	// a minute.
	backoffFirst = time.Second
	backoffMax   = 5 * time.Second
	quietAfter   = 10 * time.Second
	// settleWait bounds how long a cycle waits for blocks to upload; one
	// that cannot tries again next time, its changes kept.
	settleWait = time.Minute
	// snapshotAskAgain is how often a new epoch asks again for its first
	// snapshot until one is in the pool.
	snapshotAskAgain = time.Minute
	uploadRetryMax   = time.Minute
	// journalPart is the snapshot part naming the journal that follows.
	journalPart = "journal"
	// maxBatch bounds a batch opened on import.
	maxBatch = 1 << 30
)

// JournalStatus is the journal at a glance.
type JournalStatus struct {
	Epoch string
	// Active: a snapshot of this epoch is in the pool, so changes since go
	// up as they are made.
	Active bool
	// Copies is how many accounts each batch goes to.
	Copies int
	// Waiting counts batches cut and not yet uploaded; Pending says some
	// changes are not yet read into one. Since is when the oldest change
	// not yet in the accounts was made, near enough -- a change is noticed
	// at the next cycle; zero when every change is there.
	Waiting int
	Pending bool
	Since   time.Time
	// LastSaved is when a batch last reached the accounts.
	LastSaved time.Time
	// Error is why the oldest batch waiting has not, if it was tried.
	Error string
	// Gap is the least time between cuts now; Slowed says it is longer
	// than JournalOptions.Gap because accounts refused uploads for rate
	// (ADR-0068).
	Gap    time.Duration
	Slowed bool
}

type journal struct {
	s       *Stack
	opts    JournalOptions
	records []JournalSource // Layer 3's
	placed  JournalSource   // the placements
	kick    chan struct{}

	// cutMu lets one cycle cut at a time; a snapshot holds it across its
	// copies (snapCycle).
	cutMu sync.Mutex

	// soon wakes the cycles when a save waits, or a batch went up;
	// stopped is closed when the journal stops.
	soon     chan struct{}
	stopped  chan struct{}
	stopOnce sync.Once

	mu        sync.Mutex
	epoch     string
	next      uint64 // the number of the next batch
	active    bool
	asked     time.Time // when a snapshot of this epoch was last asked for
	queue     []*sealedBatch
	since     time.Time // the oldest change not yet in a batch
	lastSaved time.Time
	lastErr   error

	// Saves (ADR-0067). Cuts are numbered from 1 as they begin. Every
	// change made before cut saved began is in the accounts; ends are the
	// cuts ended since, in order, waiting for their batches; wanted is the
	// cut the latest save waits for. savedCh is closed when saved grows.
	begun, saved, wanted uint64
	ends                 []cutEnd
	savedCh              chan struct{}
	lastCut              time.Time

	// Pacing (ADR-0068): gap is the least time between cuts now; refused
	// the accounts' refusals counted at the last cut, and lastRefusal when
	// that count last grew.
	gap         time.Duration
	refused     uint64
	lastRefusal time.Time
}

// cutEnd is a cut that has ended: every change made before it began is in
// the epoch's batches below through -- or in its first snapshot, once the
// epoch is active.
type cutEnd struct {
	n       uint64
	epoch   string
	through uint64
}

// errJournalStopped tells a save its journal stopped: the next one holds
// its changes.
var errJournalStopped = errors.New("layer 1: journal: stopped")

type sealedBatch struct {
	epoch string
	seq   uint64
	data  []byte
	since time.Time // the oldest change it holds
}

// cutPart is one database's changes in a batch.
type cutPart struct {
	src JournalSource
	ch  *sqlitedb.Changes
}

// journal returns the running journal, or nil.
func (s *Stack) journal() *journal {
	s.jmu.Lock()
	defer s.jmu.Unlock()
	return s.jr
}

// JournalStatus reports the journal, or nil when none runs.
func (s *Stack) JournalStatus() *JournalStatus {
	j := s.journal()
	if j == nil {
		return nil
	}
	copies, _ := s.Redundancy.RecordCopies()
	// Read first: a change cut since is in a batch, or in a cycle that
	// has marked it waiting.
	pending := j.pending()
	j.mu.Lock()
	defer j.mu.Unlock()
	gap := j.gapNow(time.Now())
	st := &JournalStatus{Epoch: j.epoch, Active: j.active, Copies: copies, Waiting: len(j.queue),
		Pending: pending, Since: j.since, LastSaved: j.lastSaved, Gap: gap, Slowed: gap > j.opts.Gap}
	if len(j.queue) > 0 {
		if b := j.queue[0]; st.Since.IsZero() || b.since.Before(st.Since) {
			st.Since = b.since
		}
		if j.lastErr != nil {
			st.Error = j.lastErr.Error()
		}
	}
	return st
}

// RunJournal keeps the pool's journal until ctx is done, then returns
// ctx.Err(). It fails at once if a database cannot be watched: the
// placements and every source must be SQLite files opened since
// sqlitedb.Watched named them.
func (s *Stack) RunJournal(ctx context.Context, opts JournalOptions) error {
	j, err := s.startJournal(ctx, opts)
	if err != nil {
		return err
	}
	defer j.stop()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		j.upload(ctx)
	}()
	last := time.Now() // the last cycle
	for {
		// A cycle every Every; sooner, once the batch before is up and
		// no less than the gap after the last cut, when a save waits.
		wait := j.opts.Every - time.Since(last)
		if at, gap, ok := j.cutWanted(); ok {
			wait = min(wait, gap-time.Since(at))
		}
		timer := time.NewTimer(max(wait, 0))
		select {
		case <-ctx.Done():
			timer.Stop()
			wg.Wait()
			return ctx.Err()
		case <-j.soon:
			timer.Stop()
			continue
		case <-timer.C:
		}
		last = time.Now()
		j.profiles(ctx)
		j.mu.Lock()
		again := !j.active && time.Now().Sub(j.asked) >= snapshotAskAgain
		j.mu.Unlock()
		if again {
			j.askSnapshot()
		}
		if err := j.cycle(ctx); err != nil && ctx.Err() == nil && opts.OnError != nil {
			opts.OnError(err)
		}
	}
}

// startJournal begins a journal's first epoch and makes it the stack's.
func (s *Stack) startJournal(ctx context.Context, opts JournalOptions) (*journal, error) {
	if opts.Seal == nil {
		return nil, errors.New("layer 1: journal: no sealer")
	}
	if opts.Every <= 0 {
		opts.Every = defaultJournalEvery
	}
	if opts.Gap <= 0 {
		opts.Gap = defaultJournalGap
	}
	var refused uint64
	if opts.Refusals != nil {
		refused = opts.Refusals() // those before it began don't slow it
	}
	j := &journal{s: s, opts: opts, records: opts.Sources,
		placed: JournalSource{Part: "placements", Watch: sqlitedb.Watched(s.cfg.PlacementDB)},
		kick:   make(chan struct{}, 1), soon: make(chan struct{}, 1), stopped: make(chan struct{}),
		savedCh: make(chan struct{}), gap: opts.Gap, refused: refused}
	// Registered before the first epoch begins, so the snapshot it asks
	// for finds it -- and waits for the epoch, on cutMu.
	j.cutMu.Lock()
	defer j.cutMu.Unlock()
	s.jmu.Lock()
	if s.jr != nil {
		s.jmu.Unlock()
		return nil, errors.New("layer 1: journal: already running")
	}
	s.setJournal(j)
	s.jmu.Unlock()
	if err := j.restart(ctx); err != nil {
		s.jmu.Lock()
		s.setJournal(nil)
		s.jmu.Unlock()
		for _, src := range j.all() {
			src.Watch.Stop()
		}
		return nil, fmt.Errorf("layer 1: journal: %w", err)
	}
	j.profiles(ctx)
	return j, nil
}

// stop ends the journal: what it has not uploaded is left to the next
// snapshot, and the saves waiting for it wait for the next journal.
func (j *journal) stop() {
	j.stopOnce.Do(func() {
		s := j.s
		s.jmu.Lock()
		mine := s.jr == j
		if mine {
			s.setJournal(nil)
		}
		s.jmu.Unlock()
		close(j.stopped)
		j.cutMu.Lock() // a snapshot's cycle ends first
		for _, src := range j.all() {
			src.Watch.Stop()
		}
		j.cutMu.Unlock()
		if mine {
			s.Redundancy.SetRecordProfiles(false, nil)
		}
	})
}

// journalStep, when set by a test, is told of each step of a cycle as it
// is done; an error stops the cycle there, as if the node had stopped.
var journalStep func(step string) error

func step(name string) error {
	if journalStep == nil {
		return nil
	}
	return journalStep(name)
}

func (j *journal) all() []JournalSource {
	return append(append([]JournalSource{}, j.records...), j.placed)
}

// profiles tells Layer 1b which profiles the batches must outlast.
func (j *journal) profiles(ctx context.Context) {
	var names []string
	if j.opts.Profiles != nil {
		var err error
		if names, err = j.opts.Profiles(ctx); err != nil {
			return // the last answer stands
		}
	} else {
		for _, p := range j.s.profiles {
			names = append(names, p.Name)
		}
	}
	j.s.Redundancy.SetRecordProfiles(true, names)
}

// restart begins a new epoch: every watch starts afresh from its database
// as it is, and a snapshot is asked for. The caller holds cutMu.
func (j *journal) restart(ctx context.Context) error {
	for _, src := range j.all() {
		if err := src.Watch.Reset(ctx); err != nil {
			return fmt.Errorf("watching %s: %w", src.Part, err)
		}
	}
	j.mu.Lock()
	j.epoch, j.next, j.active = pool.NewEpoch(), 0, false
	// Nothing since is in the accounts until the epoch's first snapshot,
	// which holds every change before it: the saves waiting wait for it.
	j.since = time.Now()
	j.ends = nil
	j.mu.Unlock()
	j.askSnapshot()
	return nil
}

func (j *journal) askSnapshot() {
	j.mu.Lock()
	j.asked = time.Now()
	j.mu.Unlock()
	select {
	case j.s.snapWanted <- struct{}{}:
	default:
	}
}

// pending reports whether any database has changes not yet cut.
func (j *journal) pending() bool {
	for _, src := range j.all() {
		if src.Watch.Pending() {
			return true
		}
	}
	return false
}

// cut reads the changes of srcs. On failure it returns what it cut so far.
func (j *journal) cut(ctx context.Context, srcs ...JournalSource) ([]cutPart, error) {
	var parts []cutPart
	for _, src := range srcs {
		ch, err := src.Watch.Cut(ctx)
		if err != nil {
			return parts, fmt.Errorf("journal: reading the changes to %s: %w", src.Part, err)
		}
		parts = append(parts, cutPart{src, ch})
	}
	return parts, nil
}

// retouch gives back changes that did not make a batch: the next cut
// reads them again.
func retouch(parts []cutPart) {
	for _, p := range parts {
		p.src.Watch.Retouch(p.ch)
	}
}

// failed handles a cycle's failure to cut: a broken watch begins a new
// epoch; any other failure keeps the changes for the next cycle.
func (j *journal) failed(ctx context.Context, parts []cutPart, err error) error {
	if errors.Is(err, sqlitedb.ErrBroken) {
		if rerr := j.restart(ctx); rerr != nil {
			return errors.Join(err, rerr)
		}
		return fmt.Errorf("%w; starting again from a new snapshot", err)
	}
	retouch(parts)
	return err
}

// cycle cuts and queues one batch, if a snapshot of the epoch is in the
// pool, no batch waits to go up, and something changed.
func (j *journal) cycle(ctx context.Context) error {
	j.cutMu.Lock()
	defer j.cutMu.Unlock()
	// The cut is numbered before the changes are looked at: a save that
	// took its number found its changes written already.
	j.mu.Lock()
	ready := j.active && len(j.queue) == 0
	var n uint64
	if ready {
		j.begun++
		n = j.begun
	}
	j.mu.Unlock()
	pending := j.pending()
	j.mu.Lock()
	if pending && j.since.IsZero() {
		j.since = time.Now()
	}
	if ready && pending {
		j.lastCut = time.Now()
		j.pace(j.lastCut)
	}
	j.mu.Unlock()
	if !ready {
		return nil
	}
	if !pending {
		j.ended(n) // every change is in a batch already
		return nil
	}
	// The records read may name blocks waiting after a sync; none of them
	// may be held back before they are uploaded (ADR-0035).
	release := j.s.HoldCancels()
	defer release()
	parts, err := j.cut(ctx, j.records...)
	if err != nil {
		return j.failed(ctx, parts, err)
	}
	if err := step("records cut"); err != nil {
		return err
	}
	if c := j.s.Cache; c != nil {
		sctx, cancel := context.WithTimeout(ctx, settleWait)
		err := c.Settle(sctx, c.Pending())
		cancel()
		if err != nil {
			retouch(parts)
			return fmt.Errorf("journal: blocks waiting to upload: %w", err)
		}
	}
	if err := step("blocks uploaded"); err != nil {
		return err
	}
	more, err := j.cut(ctx, j.placed)
	parts = append(parts, more...)
	if err != nil {
		return j.failed(ctx, parts, err)
	}
	if err := step("placements cut"); err != nil {
		return err
	}
	if err := j.queueBatch(ctx, parts); err != nil {
		return err
	}
	j.ended(n)
	return step("batch queued")
}

// queueBatch seals parts as the next batch and queues it, unless they
// change nothing. The caller holds cutMu.
func (j *journal) queueBatch(ctx context.Context, parts []cutPart) error {
	empty := true
	for _, p := range parts {
		empty = empty && p.ch.Empty()
	}
	j.mu.Lock()
	epoch, seq := j.epoch, j.next
	if empty {
		j.since = time.Time{}
	}
	j.mu.Unlock()
	if empty {
		return nil
	}
	plain, err := encodeBatch(epoch, seq, time.Now(), parts)
	if err == nil {
		var sealed []byte
		if sealed, err = j.opts.Seal(ctx, plain); err == nil {
			j.mu.Lock()
			j.queue = append(j.queue, &sealedBatch{epoch: epoch, seq: seq, data: sealed, since: j.since})
			j.next++
			j.since = time.Time{}
			j.mu.Unlock()
			select {
			case j.kick <- struct{}{}:
			default:
			}
			return nil
		}
	}
	retouch(parts)
	return fmt.Errorf("journal: sealing batch %d: %w", seq, err)
}

// upload sends the queued batches up, in order, until ctx is done.
func (j *journal) upload(ctx context.Context) {
	backoff := time.Second
	for {
		sent, err := j.uploadHead(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			if sent {
				backoff = time.Second
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-j.kick:
				continue
			}
		}
		if j.opts.OnError != nil {
			j.opts.OnError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, uploadRetryMax)
	}
}

// uploadHead uploads the oldest batch waiting, if any: sent says whether
// there was one and it went up.
func (j *journal) uploadHead(ctx context.Context) (sent bool, err error) {
	j.mu.Lock()
	var b *sealedBatch
	if len(j.queue) > 0 {
		b = j.queue[0]
	}
	j.mu.Unlock()
	if b == nil {
		return false, nil
	}
	_, err = j.s.Redundancy.PutRecord(backend.WithUpkeep(ctx), pool.JournalObject(j.s.PoolID, b.epoch, b.seq), b.data)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err != nil {
		j.lastErr = err
		return false, fmt.Errorf("journal: uploading batch %d: %w", b.seq, err)
	}
	if len(j.queue) > 0 && j.queue[0] == b {
		j.queue = j.queue[1:]
	}
	j.lastSaved, j.lastErr = time.Now(), nil
	j.settleEnds()
	j.wake() // a save may wait for the next cut
	return true, nil
}

// ---- Saves ---------------------------------------------------------------------

// ticket returns the number of the next cut, which a save made now waits
// for, and has it cut soon.
func (j *journal) ticket() uint64 {
	j.mu.Lock()
	n := j.begun + 1
	j.wanted = max(j.wanted, n)
	j.mu.Unlock()
	j.wake()
	return n
}

// wait returns once cut n has ended and its batches are in the accounts.
func (j *journal) wait(ctx context.Context, n uint64) error {
	for {
		j.mu.Lock()
		done, ch := j.saved >= n, j.savedCh
		j.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ch:
		case <-j.stopped:
			return errJournalStopped
		case <-ctx.Done():
			return fmt.Errorf("layer 1: saving: the changes are not in the accounts yet: %w", ctx.Err())
		}
	}
}

func (j *journal) wake() {
	select {
	case j.soon <- struct{}{}:
	default:
	}
}

// cutWanted reports whether a save waits for a cut the journal can begin
// now, and when the last cut was.
func (j *journal) cutWanted() (last time.Time, gap time.Duration, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.lastCut, j.gap, j.wanted > j.begun && j.active && len(j.queue) == 0
}

// pace sets the least time before the next cut (ADR-0068): Gap while the
// accounts take uploads; once they refused one for rate, backoffFirst,
// doubling at each cut that finds new refusals, to backoffMax; after
// quietAfter with none, halving at each cut back to Gap. Called with j.mu
// held, at a cut.
func (j *journal) pace(now time.Time) {
	var n uint64
	if j.opts.Refusals != nil {
		n = j.opts.Refusals()
	}
	switch {
	case n > j.refused:
		j.refused, j.lastRefusal = n, now
		j.gap = min(max(2*j.gap, backoffFirst), backoffMax)
	case now.Sub(j.lastRefusal) >= quietAfter:
		j.gap = max(j.gap/2, j.opts.Gap)
	}
}

// gapNow is the least time before the next cut as it stands, for the
// status: the gap, unless the accounts have refused nothing for quietAfter
// and the gap has passed since the last cut. Then the next save's cut goes
// at once and brings the gap down: a journal idle since refusals is not
// slowed. Called with j.mu held.
func (j *journal) gapNow(now time.Time) time.Duration {
	if j.gap > j.opts.Gap && now.Sub(j.lastRefusal) >= quietAfter && now.Sub(j.lastCut) >= j.gap {
		return j.opts.Gap
	}
	return j.gap
}

// ended records that cut n has ended, its changes in the batches queued.
// The caller holds cutMu.
func (j *journal) ended(n uint64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.ends = append(j.ends, cutEnd{n: n, epoch: j.epoch, through: j.next})
	j.settleEnds()
}

// settleEnds moves saved past every cut ended whose batches are in the
// accounts. The caller holds mu.
func (j *journal) settleEnds() {
	moved := false
	for len(j.ends) > 0 && j.active {
		e := j.ends[0]
		if e.epoch == j.epoch && j.waitingBelow(e.through) {
			break
		}
		if e.epoch == j.epoch { // another epoch's never ends; restart drops them
			j.saved, moved = max(j.saved, e.n), true
		}
		j.ends = j.ends[1:]
	}
	if moved {
		close(j.savedCh)
		j.savedCh = make(chan struct{})
	}
}

// waitingBelow reports whether a batch of the epoch numbered below through
// waits to go up. The caller holds mu.
func (j *journal) waitingBelow(through uint64) bool {
	for _, b := range j.queue {
		if b.epoch == j.epoch && b.seq < through {
			return true
		}
	}
	return false
}

// ---- Snapshots ----------------------------------------------------------------

// snapCycle is the cycle a snapshot takes its copies inside: the records
// are cut before Layer 3 copies its databases, the placements after the
// blocks are uploaded and before their copy. Every change cut is in the
// copies; every change after is in a batch from the snapshot's
// JournalRef on.
type snapCycle struct {
	j      *journal
	n      uint64 // the cut's number
	parts  []cutPart
	failed bool // a cut failed: its changes go in the next batch
	broken bool // a watch broke after the copies began: a new epoch follows
}

// beginSnapshot starts a snapshot's cycle; finish or abort ends it.
func (j *journal) beginSnapshot(ctx context.Context) *snapCycle {
	j.cutMu.Lock()
	j.mu.Lock()
	j.begun++
	sc := &snapCycle{j: j, n: j.begun}
	j.mu.Unlock()
	parts, err := j.cut(ctx, j.records...)
	switch {
	case errors.Is(err, sqlitedb.ErrBroken):
		// Nothing is copied yet: the new epoch starts with this snapshot.
		err = j.failed(ctx, parts, err)
		if j.opts.OnError != nil {
			j.opts.OnError(err)
		}
	case err != nil:
		retouch(parts)
		sc.failed = true
	default:
		sc.parts = parts
	}
	return sc
}

// afterFlush cuts the placements, once the blocks are uploaded and before
// the placements are copied.
func (sc *snapCycle) afterFlush(ctx context.Context) {
	if sc.failed {
		return
	}
	parts, err := sc.j.cut(ctx, sc.j.placed)
	sc.parts = append(sc.parts, parts...)
	switch {
	case errors.Is(err, sqlitedb.ErrBroken):
		sc.broken = true
	case err != nil:
		retouch(sc.parts)
		sc.parts, sc.failed = nil, true
	}
}

// finish ends the cycle once the copies are taken: the changes cut go in
// a batch of their own if the epoch's batches go up already -- the
// snapshot before needs them -- and are dropped if not, the copies having
// them. It returns where the batches following the snapshot begin, or nil
// when none can.
func (sc *snapCycle) finish(ctx context.Context) *pool.JournalRef {
	j := sc.j
	defer j.cutMu.Unlock()
	if sc.broken {
		retouch(sc.parts)
		if err := j.failed(ctx, nil, sqlitedb.ErrBroken); j.opts.OnError != nil {
			j.opts.OnError(err)
		}
		return nil
	}
	j.mu.Lock()
	active := j.active
	j.mu.Unlock()
	if active && !sc.failed {
		if err := j.queueBatch(ctx, sc.parts); err != nil {
			if j.opts.OnError != nil {
				j.opts.OnError(err)
			}
		} else {
			j.ended(sc.n)
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !active && !sc.failed {
		// The copies hold the changes cut: they are in the accounts once
		// the snapshot is, and the epoch active.
		j.ends = append(j.ends, cutEnd{n: sc.n, epoch: j.epoch, through: j.next})
	}
	return &pool.JournalRef{Epoch: j.epoch, From: j.next}
}

// abort ends a cycle whose snapshot failed before its copies were all
// taken: the changes cut go in the next batch.
func (sc *snapCycle) abort() {
	retouch(sc.parts)
	sc.j.cutMu.Unlock()
}

// committed hears that a snapshot naming ref is in the pool: the epoch's
// batches go up from now on, and none it holds is needed any more.
func (j *journal) committed(ref pool.JournalRef) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if ref.Epoch == j.epoch && !j.active {
		// The epoch's first snapshot holds every change made before it.
		j.active, j.since = true, time.Time{}
	}
	keep := j.queue[:0:0]
	for _, b := range j.queue {
		if b.epoch == ref.Epoch && b.seq >= ref.From {
			keep = append(keep, b)
		}
	}
	j.queue = keep
	j.settleEnds()
	j.wake()
}

// ---- Batches ------------------------------------------------------------------

// A batch, before it is sealed: deflated,
//
//	magic "TDJB" and version 1
//	epoch, number, when cut (unix nanoseconds)
//	parts: count, then each: name, length and sqlitedb.Changes encoding
//
// with strings as a uvarint length and bytes.
var batchMagic = []byte("TDJB\x01")

type batch struct {
	epoch string
	seq   uint64
	taken time.Time
	parts map[string]*sqlitedb.Changes
}

func encodeBatch(epoch string, seq uint64, taken time.Time, parts []cutPart) ([]byte, error) {
	b := append([]byte{}, batchMagic...)
	b = appendBytes(b, []byte(epoch))
	b = binary.AppendUvarint(b, seq)
	b = binary.AppendVarint(b, taken.UnixNano())
	b = binary.AppendUvarint(b, uint64(len(parts)))
	for _, p := range parts {
		raw, err := p.ch.MarshalBinary()
		if err != nil {
			return nil, err
		}
		b = appendBytes(b, []byte(p.src.Part))
		b = appendBytes(b, raw)
	}
	var z bytes.Buffer
	zw, _ := flate.NewWriter(&z, flate.BestSpeed)
	zw.Write(b)
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return z.Bytes(), nil
}

func appendBytes(b, v []byte) []byte {
	b = binary.AppendUvarint(b, uint64(len(v)))
	return append(b, v...)
}

var errBadBatch = errors.New("not a journal batch")

func decodeBatch(z []byte) (*batch, error) {
	raw, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(z)), maxBatch+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadBatch, err)
	}
	if len(raw) > maxBatch || !bytes.HasPrefix(raw, batchMagic) {
		return nil, errBadBatch
	}
	raw = raw[len(batchMagic):]
	next := func() ([]byte, bool) {
		n, k := binary.Uvarint(raw)
		if k <= 0 || n > uint64(len(raw)-k) {
			return nil, false
		}
		v := raw[k : k+int(n)]
		raw = raw[k+int(n):]
		return v, true
	}
	b := &batch{parts: map[string]*sqlitedb.Changes{}}
	epoch, ok := next()
	if !ok {
		return nil, errBadBatch
	}
	b.epoch = string(epoch)
	seq, k := binary.Uvarint(raw)
	if k <= 0 {
		return nil, errBadBatch
	}
	raw = raw[k:]
	taken, k := binary.Varint(raw)
	if k <= 0 {
		return nil, errBadBatch
	}
	raw = raw[k:]
	b.seq, b.taken = seq, time.Unix(0, taken).UTC()
	n, k := binary.Uvarint(raw)
	if k <= 0 || n > uint64(len(raw)) {
		return nil, errBadBatch
	}
	raw = raw[k:]
	for range n {
		name, ok1 := next()
		data, ok2 := next()
		if !ok1 || !ok2 {
			return nil, errBadBatch
		}
		var ch sqlitedb.Changes
		if err := ch.UnmarshalBinary(data); err != nil {
			return nil, fmt.Errorf("%w: part %s: %v", errBadBatch, name, err)
		}
		b.parts[string(name)] = &ch
	}
	if len(raw) != 0 {
		return nil, errBadBatch
	}
	return b, nil
}

// ---- Import -------------------------------------------------------------------

// JournalReport is what an import made of the changes after its snapshot.
type JournalReport struct {
	// Batches counts the batches applied; Through is when the last was
	// cut -- the records are as they were then -- or the snapshot's time
	// when none was.
	Batches int
	Through time.Time
	// Stopped says why no later change could be applied: a batch missing
	// or unreadable, with later ones found. Empty when the last batch
	// found was applied.
	Stopped string
	// Failed names the parts whose changes could not be applied: they are
	// as the snapshot had them.
	Failed []string
}

// importJournal reads the batches following snap, if it names a journal:
// nil when it does not. A journal that cannot be read is reported, with
// no batch.
func importJournal(ctx context.Context, vault *pool.Vault, snap pool.SnapshotRef, dir string,
	open func(context.Context, []byte) ([]byte, error)) (*JournalReport, []*batch) {
	ref, ok, err := snapshotJournal(ctx, vault, snap, dir)
	if err != nil {
		return &JournalReport{Through: snap.Taken, Stopped: fmt.Sprintf("the snapshot's journal could not be read: %v", err)}, nil
	}
	if !ok {
		return nil, nil
	}
	rep, batches, err := readJournal(ctx, vault, ref, snap.Taken, open)
	if err != nil {
		return &JournalReport{Through: snap.Taken, Stopped: err.Error()}, nil
	}
	return rep, batches
}

// readJournal fetches and opens the batches following snap, in order, up
// to the first missing or unreadable one.
func readJournal(ctx context.Context, vault *pool.Vault, ref pool.JournalRef, taken time.Time,
	open func(context.Context, []byte) ([]byte, error)) (*JournalReport, []*batch, error) {
	rep := &JournalReport{Through: taken}
	copies, err := vault.ListJournal(ctx, ref.Epoch)
	if err != nil {
		return rep, nil, err
	}
	var last uint64
	for seq := range copies {
		last = max(last, seq)
	}
	var out []*batch
	seq := ref.From
	for ; ; seq++ {
		holders, ok := copies[seq]
		if !ok {
			break
		}
		var b *batch
		err := vault.ReadJournal(ctx, ref.Epoch, seq, holders, func(sealed []byte) error {
			plain, err := open(ctx, sealed)
			if err != nil {
				return err
			}
			got, err := decodeBatch(plain)
			if err != nil {
				return err
			}
			if got.epoch != ref.Epoch || got.seq != seq {
				return fmt.Errorf("%w: it says it is batch %d of %s", errBadBatch, got.seq, got.epoch)
			}
			b = got
			return nil
		})
		if err != nil {
			rep.Stopped = fmt.Sprintf("batch %d could not be read: %v", seq, err)
			break
		}
		out = append(out, b)
		rep.Batches++
		rep.Through = b.taken
	}
	if rep.Stopped == "" && len(copies) > 0 && seq <= last {
		rep.Stopped = fmt.Sprintf("batch %d is missing; %d later ones cannot be used", seq, countAbove(copies, seq))
	}
	return rep, out, nil
}

func countAbove(c pool.JournalCopies, seq uint64) int {
	n := 0
	for s := range c {
		if s > seq {
			n++
		}
	}
	return n
}

// ApplyJournal applies, to the database file at path, the changes the
// import found for the snapshot part named part: Layer 3 calls it for its
// own parts before installing them. A part that fails is reported in
// Journal.Failed and left as the snapshot had it; the error says why.
func (r *ImportReport) ApplyJournal(ctx context.Context, part, path string) error {
	if r.Journal == nil {
		return nil
	}
	var changes []*sqlitedb.Changes
	for _, b := range r.batches {
		if ch := b.parts[part]; ch != nil {
			changes = append(changes, ch)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if err := sqlitedb.Apply(ctx, path, changes...); err != nil {
		r.Journal.Failed = append(r.Journal.Failed, part)
		return fmt.Errorf("layer 1: import: applying the changes to %s: %w", part, err)
	}
	return nil
}
