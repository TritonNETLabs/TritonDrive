// Package keylock provides one mutex per key, created on demand and freed
// when no goroutine holds or waits for it.
//
// Layer 1 uses it to serialise operations on the same block id -- a Put racing
// a Delete, two cache misses for one block -- and Layer 3 to serialise commits
// to the same file, without serialising unrelated keys behind one lock.
package keylock

import "sync"

// Map is a set of per-key mutexes. The zero value is ready to use.
type Map[K comparable] struct {
	mu    sync.Mutex
	locks map[K]*entry
}

type entry struct {
	mu   sync.Mutex
	refs int
}

// Lock acquires the mutex for key and returns the function that releases it.
func (m *Map[K]) Lock(key K) (unlock func()) {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = make(map[K]*entry)
	}
	e, ok := m.locks[key]
	if !ok {
		e = &entry{}
		m.locks[key] = e
	}
	e.refs++
	m.mu.Unlock()

	e.mu.Lock()
	return m.release(key, e)
}

// TryLock acquires the mutex for key only if no goroutine holds or waits
// for it, without waiting. ok is false when it is busy. It lets work that
// is optional -- the cache keeping a block it was handed -- step around
// work already under way, and never wait in an order that could deadlock.
func (m *Map[K]) TryLock(key K) (unlock func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.locks[key]; busy {
		return nil, false
	}
	if m.locks == nil {
		m.locks = make(map[K]*entry)
	}
	e := &entry{refs: 1}
	e.mu.Lock()
	m.locks[key] = e
	return m.release(key, e), true
}

func (m *Map[K]) release(key K, e *entry) func() {
	return func() {
		e.mu.Unlock()
		m.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(m.locks, key)
		}
		m.mu.Unlock()
	}
}

// Len reports how many keys currently have a holder or waiter. Tests use it to
// check that locks are released.
func (m *Map[K]) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.locks)
}
