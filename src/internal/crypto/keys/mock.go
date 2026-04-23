package keys

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Op names a KEK operation, for fault injection and call counting.
type Op string

const (
	OpWrap   Op = "wrap"
	OpUnwrap Op = "unwrap"
)

// Mock is a Local KEK with fault injection, standing in for a cloud KMS in
// tests: it can be unreachable, fail the next calls, be slow, and it counts
// every call so tests can check how often the KMS was asked.
type Mock struct {
	*Local
	mu       sync.Mutex
	offline  bool
	latency  time.Duration
	failures map[Op][]error
	calls    map[Op]int
}

// NewMock returns a mock KMS key with a fresh random KEK.
func NewMock(id string) *Mock {
	l, err := NewLocal(id, GenerateKey())
	if err != nil {
		panic(err)
	}
	return &Mock{Local: l, failures: map[Op][]error{}, calls: map[Op]int{}}
}

func (m *Mock) begin(ctx context.Context, op Op) error {
	m.mu.Lock()
	m.calls[op]++
	latency, offline := m.latency, m.offline
	var injected error
	if q := m.failures[op]; len(q) > 0 {
		injected, m.failures[op] = q[0], q[1:]
	}
	m.mu.Unlock()
	if latency > 0 {
		t := time.NewTimer(latency)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if offline {
		return fmt.Errorf("%s %s: %w (offline)", m.ID(), op, ErrUnavailable)
	}
	if injected != nil {
		return fmt.Errorf("%s %s: injected: %w", m.ID(), op, injected)
	}
	return nil
}

// Wrap implements Wrapper.
func (m *Mock) Wrap(ctx context.Context, plaintext, aad []byte) ([]byte, error) {
	if err := m.begin(ctx, OpWrap); err != nil {
		return nil, err
	}
	return m.Local.Wrap(ctx, plaintext, aad)
}

// Unwrap implements Wrapper.
func (m *Mock) Unwrap(ctx context.Context, wrapped, aad []byte) ([]byte, error) {
	if err := m.begin(ctx, OpUnwrap); err != nil {
		return nil, err
	}
	return m.Local.Unwrap(ctx, wrapped, aad)
}

// SetOffline makes every call fail with ErrUnavailable until cleared.
func (m *Mock) SetOffline(offline bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offline = offline
}

// SetLatency delays every call.
func (m *Mock) SetLatency(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latency = d
}

// FailNext makes the next n calls of op fail with err (ErrUnavailable if nil).
func (m *Mock) FailNext(op Op, n int, err error) {
	if err == nil {
		err = ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 0; i < n; i++ {
		m.failures[op] = append(m.failures[op], err)
	}
}

// Calls reports how many calls of op were made, including failed ones.
func (m *Mock) Calls(op Op) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[op]
}

var _ Wrapper = (*Mock)(nil)
