package vfs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/writelog"
)

// ---- The write log (ADR-0054) ------------------------------------------------------
//
// A sync that changes only parts of blocks within a file does not re-encrypt
// them: the bytes, sealed by the file's key, go to the write log on the
// node's disk, one fsync shared by every sync waiting at the time. The file's
// node keeps them, and every handle reads them over the latest committed
// version. They are merged into blocks later, many writes at once, in one
// commit: when the file has been quiet a while, when they are old or many,
// and before anything that needs them in the blocks -- a commit of the file,
// a snapshot, a change of its time, a volume made private or locked.

// LogOptions configures the write log.
type LogOptions struct {
	// Dir is the folder of the log's segments. Required.
	Dir string
	// A file's logged writes are merged once none has been logged for
	// Quiet, once the oldest is MaxAge old, or once MaxBytes are logged.
	// Defaults 1s, 10s and 64 MiB.
	Quiet, MaxAge time.Duration
	MaxBytes      int64
	// MaxTotal caps the bytes logged and not merged, every file's: past
	// it, syncs commit as they do without the log. Default 256 MiB.
	MaxTotal int64
	// SegmentSize is how large a segment of the log grows. Default 64 MiB.
	SegmentSize int64
	// Tick is how often merges are looked for. Default 250ms.
	Tick time.Duration
}

func (o LogOptions) withDefaults() LogOptions {
	if o.Quiet <= 0 {
		o.Quiet = time.Second
	}
	if o.MaxAge <= 0 {
		o.MaxAge = 10 * time.Second
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 64 << 20
	}
	if o.MaxTotal <= 0 {
		o.MaxTotal = 256 << 20
	}
	if o.Tick <= 0 {
		o.Tick = 250 * time.Millisecond
	}
	return o
}

// CauseMerge is the commit cause of merging logged writes; BlockPatched the
// kind of block a commit stores by applying a patch over the block's latest
// version.
const (
	CauseMerge   = "merge"
	BlockPatched = "patched"
)

// LogStats describes the write log.
type LogStats struct {
	writelog.Stats
	Syncs   uint64 `json:"syncs"`   // syncs logged
	Written uint64 `json:"written"` // bytes logged
	Pending int64  `json:"pending"` // bytes logged and not merged yet
	Merges  uint64 `json:"merges"`
	Failed  uint64 `json:"failed"` // merges that failed, and will be tried again
	// Recovered is the bytes read back from the log at start, not merged
	// before the node stopped: they are merged soon.
	Recovered int64 `json:"recovered"`
	// Lost counts records read back at start that could not be opened:
	// of a file gone, or that no longer opens with its key.
	Lost int `json:"lost"`
	// LostBlocks counts blocks a merge could not read -- lost or damaged
	// in the pool -- whose logged writes were dropped with them.
	LostBlocks uint64 `json:"lost_blocks"`
	// Broken says why the log takes nothing more; "" if it does.
	Broken string `json:"broken,omitempty"`
}

// LogStats returns the write log's figures, and false if there is none.
func (f *FS) LogStats() (LogStats, bool) {
	if f.wlog == nil {
		return LogStats{}, false
	}
	st := LogStats{Stats: f.wlog.Stats(), Syncs: f.logCount.syncs.Load(), Written: f.logCount.written.Load(),
		Pending: f.nodes.total.Load(), Merges: f.logCount.merges.Load(), Failed: f.logCount.failed.Load(), Lost: f.logCount.lost,
		Recovered: f.logCount.recovered, LostBlocks: f.logCount.lostBlocks.Load()}
	if err := f.wlog.Broken(); err != nil {
		st.Broken = err.Error()
	}
	return st, true
}

type logCounters struct {
	syncs, written, merges, failed, lostBlocks atomic.Uint64
	lost                                       int   // set at Open
	recovered                                  int64 // set at Open
}

// ---- Nodes -----------------------------------------------------------------------

// node is what the filesystem keeps of a file while it is open or has
// writes logged: those writes, which every handle reads over the latest
// committed version, and a count of commits that tells handles when their
// version is no longer the latest.
type node struct {
	ino, vol int64
	refs     int // open handles; nodeTable.mu

	mu      sync.RWMutex
	ver     uint64 // counts the file's commits while the node lives
	active  *layer // logged writes; new ones go here
	merging *layer // logged writes being merged; nil if none
	mtime   time.Time
	failed  time.Time                   // when a merge last failed
	waits   map[blockstore.BlockID]bool // blocks merges stored that may still wait (ADR-0035)
	// retention is the file's, set while the node lived (ADR-0074): its
	// handles log no more writes while it is active.
	retention Retention
}

// layer is logged writes by block.
type layer struct {
	blocks      map[int64]*patch
	hi          uint64 // the last record's seq
	bytes       int64
	first, last time.Time // when the oldest and newest were logged
}

func newLayer() *layer { return &layer{blocks: map[int64]*patch{}} }

func (l *layer) empty() bool { return l == nil || len(l.blocks) == 0 }

// patchOf returns block i's logged writes; nil if none, or l is.
func (l *layer) patchOf(i int64) *patch {
	if l == nil {
		return nil
	}
	return l.blocks[i]
}

// put adds bytes written at off of block i.
func (l *layer) put(i, off int64, data []byte) {
	p := l.blocks[i]
	if p == nil {
		p = &patch{}
		l.blocks[i] = p
	}
	before := p.bytes
	p.put(off, data)
	l.bytes += p.bytes - before
}

// logged reports whether the node holds logged writes. Called with mu held.
func (n *node) logged() bool { return !n.active.empty() || n.merging != nil }

// overlay copies the logged writes of block i in [off, off+len(dst)) of
// the block over dst. Called with mu held.
func (n *node) overlay(dst []byte, i, off int64) {
	for _, l := range []*layer{n.merging, n.active} {
		if l != nil {
			if p := l.blocks[i]; p != nil {
				p.read(dst, off)
			}
		}
	}
}

type nodeTable struct {
	mu    sync.RWMutex
	m     map[int64]*node
	total atomic.Int64 // bytes logged and not merged, every file's
}

func (t *nodeTable) get(ino int64) *node {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.m[ino]
}

// ensure returns the file's node, making it if needed; acquire also counts
// a handle.
func (t *nodeTable) ensure(ino, vol int64, acquire bool) *node {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[int64]*node{}
	}
	n := t.m[ino]
	if n == nil {
		n = &node{ino: ino, vol: vol, ver: 1, active: newLayer(), waits: map[blockstore.BlockID]bool{}}
		t.m[ino] = n
	}
	if acquire {
		n.refs++
	}
	return n
}

// release counts a handle gone.
func (t *nodeTable) release(n *node) {
	t.mu.Lock()
	n.refs--
	t.mu.Unlock()
	t.drop(n)
}

// drop forgets the node if no handle has it and nothing of it is logged.
func (t *nodeTable) drop(n *node) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n.refs > 0 || t.m[n.ino] != n {
		return
	}
	n.mu.RLock()
	busy := n.logged()
	n.mu.RUnlock()
	if !busy {
		delete(t.m, n.ino)
	}
}

// logged returns the nodes holding logged writes, of one volume or all (0).
func (t *nodeTable) logged(vol int64) []*node {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []*node
	for _, n := range t.m {
		n.mu.RLock()
		if n.logged() && (vol == 0 || n.vol == vol) {
			out = append(out, n)
		}
		n.mu.RUnlock()
	}
	return out
}

// loggedTime returns the time of the file's last logged write, if it has
// writes logged and not merged.
func (t *nodeTable) loggedTime(ino int64) (time.Time, bool) {
	n := t.get(ino)
	if n == nil {
		return time.Time{}, false
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.mtime, n.logged()
}

// recordAAD binds a record to its file and offset.
func recordAAD(ino, off int64) []byte {
	b := make([]byte, 0, 16)
	b = binary.LittleEndian.AppendUint64(b, uint64(ino))
	return binary.LittleEndian.AppendUint64(b, uint64(off))
}

// ---- Merging -------------------------------------------------------------------

// kickMerge asks the merge loop to look now.
func (f *FS) kickMerge() {
	select {
	case f.mergeKick <- struct{}{}:
	default:
	}
}

// mergeLoop merges files' logged writes when they are due, until Close.
func (f *FS) mergeLoop() {
	defer close(f.mergeDone)
	tick := time.NewTicker(f.logOpts.Tick)
	defer tick.Stop()
	for {
		select {
		case <-f.mergeStop:
			return
		case <-tick.C:
		case <-f.mergeKick:
		}
		f.mergeDue(context.Background())
	}
}

// mergeDue merges the files whose logged writes are due. A file whose merge
// failed is tried again after a few seconds.
func (f *FS) mergeDue(ctx context.Context) {
	now := f.opts.Now()
	full := f.nodes.total.Load() > f.logOpts.MaxTotal/2
	for _, n := range f.nodes.logged(0) {
		n.mu.RLock()
		a := n.active
		due := full || n.merging != nil || a.bytes >= f.logOpts.MaxBytes ||
			!a.empty() && (now.Sub(a.last) >= f.logOpts.Quiet || now.Sub(a.first) >= f.logOpts.MaxAge)
		if time.Since(n.failed) < 5*time.Second {
			due = false
		}
		n.mu.RUnlock()
		if due {
			f.mergeNode(ctx, n)
		}
	}
}

// settle merges the logged writes of a volume's files, or of every file's
// (volume 0).
func (f *FS) settle(ctx context.Context, volume int64) error {
	if f.wlog == nil {
		return nil
	}
	var first error
	for _, n := range f.nodes.logged(volume) {
		if err := f.mergeNode(ctx, n); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// settleFile merges one file's logged writes.
func (f *FS) settleFile(ctx context.Context, ino int64) error {
	if f.wlog == nil {
		return nil
	}
	if n := f.nodes.get(ino); n != nil {
		return f.mergeNode(ctx, n)
	}
	return nil
}

// MergeLogged merges every file's logged writes into its blocks now.
func (f *FS) MergeLogged(ctx context.Context) error { return f.settle(ctx, 0) }

// mergeNode merges a file's logged writes under the file's lock.
func (f *FS) mergeNode(ctx context.Context, n *node) error {
	done, gerr := f.guard(context.WithoutCancel(ctx), n.ino)
	if gerr != nil {
		done = unguarded
	}
	defer done()
	unlock := f.locks.Lock(n.ino)
	err := f.mergeLocked(ctx, n)
	unlock()
	f.nodes.drop(n)
	return err
}

// mergeLocked merges the file's logged writes into its blocks: each block
// they touch, as the latest version has it, with them over it, is stored,
// and the new version published, as a commit does. Then the log is told
// they are merged. Called with the file's lock held. On failure they stay
// logged, to be merged again.
func (f *FS) mergeLocked(ctx context.Context, n *node) error {
	if f.wlog == nil {
		return nil
	}
	n.mu.Lock()
	if n.merging == nil {
		if n.active.empty() {
			n.mu.Unlock()
			return nil
		}
		n.merging, n.active = n.active, newLayer()
	}
	m, mtime := n.merging, n.mtime
	n.mu.Unlock()
	err := f.mergeLayer(ctx, n, m, mtime)
	if err != nil {
		f.logCount.failed.Add(1)
		n.mu.Lock()
		n.failed = time.Now()
		n.mu.Unlock()
	}
	return err
}

func (f *FS) mergeLayer(ctx context.Context, n *node, m *layer, mtime time.Time) error {
	in, err := f.meta.Get(ctx, n.ino)
	if errors.Is(err, fs.ErrNotExist) || err == nil && in.Content == nil {
		f.dropLogged(n)
		return nil
	}
	// Writes logged after a retention began change nothing (ADR-0074):
	// those before were merged when it was set.
	if err == nil && retentionOf(in).Active(f.opts.Now()) {
		f.dropLogged(n)
		return nil
	}
	if err != nil {
		return err
	}
	if err := f.unlocked(in.Volume); err != nil {
		return err
	}
	var cur crypto.FileMeta
	if err := cur.UnmarshalBinary(in.Content); err != nil {
		return err
	}
	rec, err := f.meta.VolumeByID(ctx, in.Volume)
	if err != nil {
		return mapErr(err)
	}
	_, profile := f.changes.of(rec)
	pctx := blockstore.WithProfile(ctx, profile)
	w, waits := f.blocks.(blockstore.Waiter)
	wctx := pctx
	if waits {
		// Blocks of a file written at random are likely to change again:
		// they wait on the cache before they go up (ADR-0035).
		wctx = blockstore.WithWait(pctx)
	}
	var added, removed []blockstore.BlockID
	fail := func(err error) error {
		f.meta.Discard(context.WithoutCancel(ctx), added)
		if waits {
			if _, gone := f.referenced(context.WithoutCancel(ctx), added); len(gone) > 0 {
				w.Cancel(gone)
			}
		}
		return mapErr(err)
	}
	block := cur.BlockPlainSize()
	idx := make([]int64, 0, len(m.blocks))
	for i := range m.blocks {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	stored := 0
	for _, i := range idx {
		start := i * block
		bn := min(block, cur.Size-start)
		if bn <= 0 {
			continue // past the end: truncated since
		}
		buf := make([]byte, bn)
		if _, err := f.engine.ReadAt(ctx, cur, buf, start); err != nil && err != io.EOF {
			if errors.Is(err, blockstore.ErrNotFound) || errors.Is(err, crypto.ErrAuth) {
				// The block is lost or damaged: what was logged of it is
				// lost with it, as a write needing it fails without the
				// log. The file's other blocks are merged.
				f.logCount.lostBlocks.Add(1)
				continue
			}
			return fail(err)
		}
		m.blocks[i].read(buf, 0)
		up, err := f.engine.WriteAt(wctx, cur, buf, start)
		added = append(added, up.Added...)
		if err != nil {
			return fail(err)
		}
		removed = append(removed, up.Removed...)
		cur = up.Meta
		stored++
	}
	publish, superseded, release := settleBlocks(added, removed)
	f.keyGate.RLock()
	if err = f.unlocked(in.Volume); err == nil {
		cur.Key, err = f.engine.Rewrap(f.keyCtx(ctx, in.Volume), cur.Key)
	}
	var content []byte
	if err == nil {
		content, err = cur.MarshalBinary()
	}
	if err == nil {
		mt := in.MTime
		if mtime.After(mt) {
			mt = mtime
		}
		err = f.meta.Apply(ctx, meta.Change{
			Volume:  in.Volume,
			Content: &meta.ContentUpdate{Inode: n.ino, Old: in.Content, Size: cur.Size, Content: content, MTime: mt},
			Added:   publish, Removed: release,
		})
	}
	f.keyGate.RUnlock()
	if errors.Is(err, fs.ErrNotExist) {
		fail(err)
		f.dropLogged(n)
		return nil
	}
	if err != nil {
		return fail(err)
	}
	f.meta.Discard(context.WithoutCancel(ctx), superseded)
	f.writes.commit(CauseMerge, map[string]uint64{BlockPatched: uint64(stored)})
	f.logCount.merges.Add(1)

	// What an earlier merge stored and this one replaced need never go up.
	n.mu.Lock()
	var replaced []blockstore.BlockID
	if waits {
		replaced = append(replaced, superseded...)
		for _, id := range release {
			if n.waits[id] {
				replaced = append(replaced, id)
				delete(n.waits, id)
			}
		}
		for _, id := range publish {
			n.waits[id] = true
		}
	}
	n.merging = nil
	n.ver++
	n.mu.Unlock()
	if len(replaced) > 0 {
		if _, gone := f.referenced(context.WithoutCancel(ctx), replaced); len(gone) > 0 {
			w.Cancel(gone)
		}
	}
	f.nodes.total.Add(-m.bytes)
	f.tell(ctx, Change{Inode: n.ino, Content: true})
	f.markMerged(n.ino, m.hi)
	return nil
}

// storeMerged stores in the pool the blocks the file's merges left waiting
// that something still refers to, and lets the rest go.
func (f *FS) storeMerged(ctx context.Context, n *node) error {
	w, ok := f.blocks.(blockstore.Waiter)
	n.mu.Lock()
	ids := make([]blockstore.BlockID, 0, len(n.waits))
	for id := range n.waits {
		ids = append(ids, id)
	}
	clear(n.waits)
	n.mu.Unlock()
	if !ok || len(ids) == 0 {
		return nil
	}
	up, gone := f.referenced(context.WithoutCancel(ctx), ids)
	if len(gone) > 0 {
		w.Cancel(gone)
	}
	return w.Upload(ctx, up)
}

// dropLogged forgets the logged writes of a file that is gone: they go
// nowhere, as writes to an unlinked file do.
func (f *FS) dropLogged(n *node) {
	n.mu.Lock()
	var hi uint64
	var bytes int64
	for _, l := range []*layer{n.merging, n.active} {
		if l != nil {
			hi, bytes = max(hi, l.hi), bytes+l.bytes
		}
	}
	n.merging, n.active = nil, newLayer()
	n.ver++
	n.mu.Unlock()
	f.nodes.total.Add(-bytes)
	f.markMerged(n.ino, hi)
}

// markMerged tells the log a file's records up to hi are merged, and waits
// until that is durable: a later commit of the file must not be undone by
// replaying them. Called with the file's lock held. If the log fails, it is
// broken, and takes no more.
func (f *FS) markMerged(ino int64, hi uint64) {
	if hi == 0 {
		return
	}
	if seq, err := f.wlog.Mark(ino, hi); err == nil {
		f.wlog.Wait(seq)
	}
}

// settleBlocks splits what a commit stored and replaced: blocks to publish,
// blocks stored and replaced within it -- never published -- and blocks of
// the old version to release.
func settleBlocks(added, removed []blockstore.BlockID) (publish, superseded, release []blockstore.BlockID) {
	gone := make(map[blockstore.BlockID]bool, len(removed))
	for _, id := range removed {
		gone[id] = true
	}
	stored := make(map[blockstore.BlockID]bool, len(added))
	for _, id := range added {
		stored[id] = true
		if gone[id] {
			superseded = append(superseded, id)
		} else {
			publish = append(publish, id)
		}
	}
	for _, id := range removed {
		if !stored[id] {
			release = append(release, id)
		}
	}
	return publish, superseded, release
}

// referenced splits blocks into those something still refers to -- a file,
// a snapshot -- and those nothing does. A block whose count cannot be read
// counts as referenced.
func (f *FS) referenced(ctx context.Context, ids []blockstore.BlockID) (kept, gone []blockstore.BlockID) {
	for _, id := range ids {
		if n, err := f.meta.Refs(ctx, id); err == nil && n == 0 {
			gone = append(gone, id)
		} else {
			kept = append(kept, id)
		}
	}
	return kept, gone
}

// ---- Opening and closing -----------------------------------------------------

// openLog opens the write log and takes back what it holds not merged:
// every handle reads it at once, and it is merged soon.
func (f *FS) openLog(ctx context.Context) error {
	o := f.opts.WriteLog.withDefaults()
	l, recs, err := writelog.Open(o.Dir, writelog.Options{SegmentSize: o.SegmentSize})
	if err != nil {
		return err
	}
	f.wlog, f.logOpts = l, o
	f.mergeKick, f.mergeStop, f.mergeDone = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	files := map[int64]*crypto.File{}
	vols := map[int64]int64{}
	gone := map[int64]uint64{} // the last record of each file that cannot take them
	took := map[int64]*node{}
	now := f.opts.Now()
	fail := func(err error) error {
		f.wlog.Close()
		f.wlog = nil
		return err
	}
	for _, r := range recs {
		cf, seen := files[r.Ino]
		if !seen {
			in, err := f.meta.Get(ctx, r.Ino)
			switch {
			case errors.Is(err, fs.ErrNotExist) || err == nil && in.Content == nil:
				// Deleted since: the records go nowhere, as writes to an
				// unlinked file do.
			case err != nil:
				return fail(fmt.Errorf("write log: file %d: %w", r.Ino, err))
			default:
				var cur crypto.FileMeta
				if err := cur.UnmarshalBinary(in.Content); err != nil {
					return fail(fmt.Errorf("write log: file %d: %w", r.Ino, err))
				}
				// A file whose key no longer opens takes nothing back.
				cf, _ = f.engine.Open(ctx, cur)
			}
			files[r.Ino], vols[r.Ino] = cf, in.Volume
		}
		if cf == nil {
			gone[r.Ino] = max(gone[r.Ino], r.Seq)
			f.logCount.lost++
			continue
		}
		n := f.nodes.ensure(r.Ino, vols[r.Ino], false)
		took[r.Ino] = n
		n.active.hi = max(n.active.hi, r.Seq)
		plain, err := cf.OpenRecord(r.Data, recordAAD(r.Ino, r.Off))
		if err != nil {
			f.logCount.lost++
			continue
		}
		block := cf.Meta().BlockPlainSize()
		before := n.active.bytes
		n.active.put(r.Off/block, r.Off%block, plain)
		f.nodes.total.Add(n.active.bytes - before)
		f.logCount.recovered += int64(len(plain))
		if t := time.Unix(0, r.Time); t.After(n.mtime) {
			n.mtime = t
		}
		n.active.first, n.active.last = now, now
	}
	for ino, hi := range gone {
		f.markMerged(ino, hi)
	}
	for _, n := range took {
		if n.active.empty() { // every record of the file failed to open
			f.markMerged(n.ino, n.active.hi)
			f.nodes.drop(n)
		}
	}
	go f.mergeLoop()
	return nil
}

// closeLog stops merging when due, merges what is logged, and closes the
// log. What fails to merge stays in the log for the next start.
func (f *FS) closeLog() {
	if f.wlog == nil {
		return
	}
	close(f.mergeStop)
	<-f.mergeDone
	f.settle(context.Background(), 0)
	f.wlog.Close()
}
