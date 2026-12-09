package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// fakeBelow stands in for the redundancy layer so cache behaviour can be
// tested in isolation: it counts calls, records what it was asked for, and
// can fail, stall or lie on demand.
type fakeBelow struct {
	mu        sync.Mutex
	blocks    map[blockstore.BlockID][]byte
	puts      int
	gets      int
	deletes   int
	getRanges [][2]int64
	getsByID  map[blockstore.BlockID]int
	profiles  []string

	failPuts    int  // fail the next n Puts and PutPackeds
	failAllPuts bool // fail every Put
	putGate     chan struct{}
	putStarted  chan blockstore.BlockID
	getDelay    time.Duration
	getGate     chan struct{}           // Gets wait for it, or their context
	getStarted  chan blockstore.BlockID // told of each Get, if set
	lie         bool                    // return the wrong bytes from Get

	packs []packCall // PutPacked calls, failed ones included
}

type packCall struct {
	profile string
	ids     []blockstore.BlockID
	bytes   int
}

// PutPacked makes fakeBelow a blockstore.Packer: it records the call and
// stores each block.
func (f *fakeBelow) PutPacked(ctx context.Context, blocks []blockstore.Block) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	call := packCall{}
	for _, b := range blocks {
		if err := blockstore.Verify(b.ID, b.Data); err != nil {
			return err
		}
		call.ids = append(call.ids, b.ID)
		call.bytes += len(b.Data)
	}
	f.mu.Lock()
	call.profile, _ = blockstore.ProfileFrom(ctx)
	f.packs = append(f.packs, call)
	gate := f.putGate
	fail := f.failAllPuts || f.failPuts > 0
	if f.failPuts > 0 {
		f.failPuts--
	}
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail {
		return fmt.Errorf("put packed: %w", errInjected)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range blocks {
		f.blocks[b.ID] = bytes.Clone(b.Data)
	}
	return nil
}

func (f *fakeBelow) packCalls() []packCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]packCall(nil), f.packs...)
}

var errInjected = errors.New("fake: injected failure")

func newFakeBelow() *fakeBelow {
	return &fakeBelow{blocks: map[blockstore.BlockID][]byte{}, getsByID: map[blockstore.BlockID]int{}}
}

// gatePuts makes Puts block until the returned function is called.
func (f *fakeBelow) gatePuts() (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := make(chan struct{})
	f.putGate = g
	var once sync.Once
	return func() { once.Do(func() { close(g) }) }
}

func (f *fakeBelow) Put(ctx context.Context, id blockstore.BlockID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := blockstore.Verify(id, data); err != nil {
		return err
	}
	f.mu.Lock()
	f.puts++
	name, _ := blockstore.ProfileFrom(ctx)
	f.profiles = append(f.profiles, name)
	gate, started := f.putGate, f.putStarted
	fail := f.failAllPuts || f.failPuts > 0
	if f.failPuts > 0 {
		f.failPuts--
	}
	f.mu.Unlock()

	if started != nil {
		started <- id
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail {
		return fmt.Errorf("put %s: %w", id, errInjected)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocks[id] = bytes.Clone(data)
	return nil
}

func (f *fakeBelow) Get(ctx context.Context, id blockstore.BlockID, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.gets++
	f.getRanges = append(f.getRanges, [2]int64{offset, length})
	f.getsByID[id]++
	delay, lie := f.getDelay, f.lie
	gate, started := f.getGate, f.getStarted
	data, ok := f.blocks[id]
	f.mu.Unlock()
	if started != nil {
		started <- id
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if !ok {
		return nil, fmt.Errorf("fake get %s: %w", id, blockstore.ErrNotFound)
	}
	out, err := blockstore.Slice(data, offset, length)
	if lie && len(out) > 0 {
		out[0] ^= 1
	}
	return out, err
}

// gateGets makes Gets wait until the returned function is called, and
// returns a channel that is told of each Get as it starts.
func (f *fakeBelow) gateGets() (started <-chan blockstore.BlockID, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, s := make(chan struct{}), make(chan blockstore.BlockID, 64)
	f.getGate, f.getStarted = g, s
	var once sync.Once
	return s, func() { once.Do(func() { close(g) }) }
}

// getsOf counts the Gets of id.
func (f *fakeBelow) getsOf(id blockstore.BlockID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getsByID[id]
}

func (f *fakeBelow) Delete(ctx context.Context, id blockstore.BlockID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	delete(f.blocks, id)
	return nil
}

func (f *fakeBelow) Stat(ctx context.Context, id blockstore.BlockID) (blockstore.Info, error) {
	if err := ctx.Err(); err != nil {
		return blockstore.Info{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.blocks[id]
	if !ok {
		return blockstore.Info{}, fmt.Errorf("fake stat %s: %w", id, blockstore.ErrNotFound)
	}
	return blockstore.Info{ID: id, Size: int64(len(data))}, nil
}

func (f *fakeBelow) has(id blockstore.BlockID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.blocks[id]
	return ok
}

func (f *fakeBelow) counts() (puts, gets, deletes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts, f.gets, f.deletes
}

func (f *fakeBelow) set(fn func(f *fakeBelow)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// store puts a block directly below, bypassing the cache.
func (f *fakeBelow) store(id blockstore.BlockID, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocks[id] = bytes.Clone(data)
}
