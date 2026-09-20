package vfs

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
)

// ---- Guards ---------------------------------------------------------------------

// GuardFunc is called before a change (FS.Guard) with the inodes it touches
// -- nil for every inode of the filesystem -- and returns done, called once
// the change is made or has failed. It returns an error only if ctx ends
// first; the change then fails with it.
type GuardFunc func(ctx context.Context, ids []int64) (done func(), err error)

// guards are those called before changes.
type guards struct {
	mu   sync.Mutex
	next int
	fns  map[int]GuardFunc
	list atomic.Pointer[[]GuardFunc]
}

// Guard calls fn before every change to a volume of the filesystem, on the
// goroutine making it, which waits for it: for caches outside the package
// that must hear of a change before it is made, NFSv4's delegations
// (ADR-0043). It sees what Watch tells of afterwards, writes buffered in a
// handle included; a volume deleted is guarded with nil ids. A commit waits
// for fn whatever its context. fn must not change the filesystem. The
// returned function stops the calls.
func (f *FS) Guard(fn GuardFunc) (stop func()) {
	g := &f.guards
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fns == nil {
		g.fns = map[int]GuardFunc{}
	}
	id := g.next
	g.next++
	g.fns[id] = fn
	g.publish()
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.fns, id)
		g.publish()
	}
}

// publish makes the guards' list current. Called with mu held.
func (g *guards) publish() {
	list := make([]GuardFunc, 0, len(g.fns))
	for i := range g.next {
		if fn, ok := g.fns[i]; ok {
			list = append(list, fn)
		}
	}
	g.list.Store(&list)
}

func unguarded() {}

// guarded makes the change fn after the guards, for ids.
func (f *FS) guarded(ctx context.Context, fn func() error, ids ...int64) error {
	done, err := f.guard(ctx, ids...)
	if err != nil {
		return err
	}
	defer done()
	return fn()
}

// guard runs the guards before a change to ids: without any, one atomic
// load. The caller calls done once the change is made or has failed.
func (f *FS) guard(ctx context.Context, ids ...int64) (done func(), err error) {
	l := f.guards.list.Load()
	if l == nil || len(*l) == 0 || len(ids) == 0 {
		return unguarded, nil
	}
	// The guards may keep them; ids itself stays the caller's.
	return runGuards(ctx, *l, slices.Clone(ids))
}

// guardAll runs the guards before a change to every inode.
func (f *FS) guardAll(ctx context.Context) (done func(), err error) {
	l := f.guards.list.Load()
	if l == nil || len(*l) == 0 {
		return unguarded, nil
	}
	return runGuards(ctx, *l, nil)
}

func runGuards(ctx context.Context, l []GuardFunc, ids []int64) (func(), error) {
	if len(l) == 1 {
		return l[0](ctx, ids)
	}
	dones := make([]func(), 0, len(l))
	all := func() {
		for _, d := range dones {
			d()
		}
	}
	for _, fn := range l {
		done, err := fn(ctx, ids)
		if err != nil {
			all()
			return nil, err
		}
		dones = append(dones, done)
	}
	return all, nil
}
