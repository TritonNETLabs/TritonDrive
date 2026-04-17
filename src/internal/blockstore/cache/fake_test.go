package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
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
	profiles  []string

	failPuts    int  // fail the next n Puts
	failAllPuts bool // fail every Put
	putGate     chan struct{}
	putStarted  chan blockstore.BlockID
	getDelay    time.Duration
	lie         bool // return the wrong bytes from Get
}

var errInjected = errors.New("fake: injected failure")

func newFakeBelow() *fakeBelow {
	return &fakeBelow{blocks: map[blockstore.BlockID][]byte{}}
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
	delay, lie := f.getDelay, f.lie
	data, ok := f.blocks[id]
	f.mu.Unlock()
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
