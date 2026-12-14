package crypto

import (
	"context"
	"slices"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// defaultParallelPuts is Options.ParallelPuts' default: as many small
// blocks as a file handle buffers before it commits
// (vfs.Options.MaxDirtyBlocks); of 16 MiB blocks it buffers fewer.
const defaultParallelPuts = 8

// storer stores one write's blocks, up to Engine.parallel at once
// (ADR-0069). Blocks are made and salted one after another, in order, by
// the caller; each is sealed and stored on a goroutine of its own. A
// distant account takes a round trip a block: one after another, a file
// went up a block a round trip.
type storer struct {
	e   *Engine
	g   geometry
	fk  FileKey
	dek []byte
	sem chan struct{}
	wg  sync.WaitGroup

	mu     sync.Mutex
	err    error              // the first failure
	stored map[int64]BlockRef // by block index, once stored
}

func (e *Engine) newStorer(g geometry, fk FileKey, dek []byte) *storer {
	return &storer{e: e, g: g, fk: fk, dek: dek, sem: make(chan struct{}, e.parallel), stored: map[int64]BlockRef{}}
}

// store stores block i, plain, under ctx, setting *ref once it is stored:
// at once for a hole, else on a goroutine once fewer than Engine.parallel
// are storing. It waits for one to finish when that many are. After a
// failure it stores nothing more.
func (st *storer) store(ctx context.Context, i int64, plain []byte, ref *BlockRef) {
	salted, hole, err := st.e.salted(ctx, plain)
	if err != nil {
		st.fail(err)
		return
	}
	if hole {
		*ref = BlockRef{}
		return
	}
	st.sem <- struct{}{}
	if st.failed() {
		<-st.sem
		return
	}
	st.wg.Add(1)
	go func() {
		defer st.wg.Done()
		defer func() { <-st.sem }()
		r, err := st.e.sealAndPut(ctx, st.g, st.fk, st.dek, i, plain, salted)
		if err != nil {
			st.fail(err)
			return
		}
		st.mu.Lock()
		*ref = r
		st.stored[i] = r
		st.mu.Unlock()
	}()
}

// fail records the first failure.
func (st *storer) fail(err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.err == nil {
		st.err = err
	}
}

// failed reports whether a block failed.
func (st *storer) failed() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.err != nil
}

// wait returns once every store has finished, with the blocks stored, in
// block order, and the first failure.
func (st *storer) wait() ([]blockstore.BlockID, error) {
	st.wg.Wait()
	st.mu.Lock()
	defer st.mu.Unlock()
	idx := make([]int64, 0, len(st.stored))
	for i := range st.stored {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	added := make([]blockstore.BlockID, 0, len(idx))
	for _, i := range idx {
		added = append(added, st.stored[i].ID)
	}
	return added, st.err
}
