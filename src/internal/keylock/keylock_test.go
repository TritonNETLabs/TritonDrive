package keylock

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLockSerialisesSameKey(t *testing.T) {
	var m Map[string]
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := m.Lock("a")
			n := inside.Add(1)
			for {
				cur := maxInside.Load()
				if n <= cur || maxInside.CompareAndSwap(cur, n) {
					break
				}
			}
			time.Sleep(100 * time.Microsecond)
			inside.Add(-1)
			unlock()
		}()
	}
	wg.Wait()
	if got := maxInside.Load(); got != 1 {
		t.Fatalf("max goroutines inside one key's lock = %d, want 1", got)
	}
	if m.Len() != 0 {
		t.Fatalf("locks left after all released: %d", m.Len())
	}
}

func TestDifferentKeysDoNotBlock(t *testing.T) {
	var m Map[int]
	unlockA := m.Lock(1)
	defer unlockA()

	done := make(chan struct{})
	go func() {
		unlockB := m.Lock(2)
		unlockB()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("lock on key 2 blocked behind key 1")
	}
}

func TestLenTracksHolders(t *testing.T) {
	var m Map[int]
	u1 := m.Lock(1)
	u2 := m.Lock(2)
	if m.Len() != 2 {
		t.Fatalf("Len = %d, want 2", m.Len())
	}
	u1()
	u2()
	if m.Len() != 0 {
		t.Fatalf("Len = %d after unlock, want 0", m.Len())
	}
}

func TestTryLock(t *testing.T) {
	var m Map[int]
	u1, ok := m.TryLock(1)
	if !ok {
		t.Fatal("TryLock on a free key failed")
	}
	if _, ok := m.TryLock(1); ok {
		t.Fatal("TryLock took a held key")
	}
	waiting := make(chan struct{})
	got := make(chan struct{})
	go func() {
		close(waiting)
		u := m.Lock(1) // waits for TryLock's holder
		close(got)
		u()
	}()
	<-waiting
	u1()
	<-got
	if m.Len() != 0 {
		t.Fatalf("Len = %d after every unlock", m.Len())
	}
	u2, ok := m.TryLock(1)
	if !ok {
		t.Fatal("TryLock after release failed")
	}
	u2()
}
