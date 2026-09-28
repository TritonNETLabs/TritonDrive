package keys

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Errors returned by wrappers, wrapped with detail. Compare with errors.Is.
var (
	// ErrUnknownKEK means a wrapped key names a KEK the ring does not hold.
	ErrUnknownKEK = errors.New("keys: unknown key-encryption key")

	// ErrUnavailable means the key service could not be reached or failed in
	// a way that may succeed on retry.
	ErrUnavailable = errors.New("keys: key service unavailable")

	// ErrUnwrap means a wrapped key could not be opened: it was tampered
	// with, or wrapped by a different KEK or for a different file key.
	ErrUnwrap = errors.New("keys: cannot unwrap data key")
)

// Wrapper is one key-encryption key. Implementations must be safe for
// concurrent use.
//
// Wrap seals plaintext (a data key) so only this KEK can open it, bound to
// aad: Unwrap with different aad fails with ErrUnwrap.
type Wrapper interface {
	// ID names the KEK. It is recorded beside every key it wraps, so it must
	// be stable for the life of the key.
	ID() string
	Wrap(ctx context.Context, plaintext, aad []byte) ([]byte, error)
	Unwrap(ctx context.Context, wrapped, aad []byte) ([]byte, error)
}

// Ring is the set of KEKs a deployment holds: one current KEK used for every
// new wrap, and older ones kept only to unwrap keys not yet rotated. A node
// adds keys and changes the current one while running: importing a pool,
// rotating its master key (ADR-0044). Safe for concurrent use.
type Ring struct {
	mu      sync.RWMutex
	current Wrapper
	byID    map[string]Wrapper
}

// NewRing builds a ring. IDs must be unique and non-empty.
func NewRing(current Wrapper, older ...Wrapper) (*Ring, error) {
	if current == nil {
		return nil, fmt.Errorf("keys: ring needs a current KEK")
	}
	r := &Ring{current: current, byID: map[string]Wrapper{}}
	for _, w := range append([]Wrapper{current}, older...) {
		if w == nil || w.ID() == "" {
			return nil, fmt.Errorf("keys: KEK with no id")
		}
		if _, dup := r.byID[w.ID()]; dup {
			return nil, fmt.Errorf("keys: KEK id %q appears twice", w.ID())
		}
		r.byID[w.ID()] = w
	}
	return r, nil
}

// Current returns the id of the KEK new keys are wrapped with.
func (r *Ring) Current() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.current.ID()
}

// Has says whether the ring holds the KEK named id.
func (r *Ring) Has(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byID[id]
	return ok
}

// Add puts w in the ring to unwrap with. A KEK already held under its id is
// kept; w must then be the same key, which Add cannot check.
func (r *Ring) Add(w Wrapper) error {
	if w == nil || w.ID() == "" {
		return fmt.Errorf("keys: KEK with no id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byID[w.ID()]; !ok {
		r.byID[w.ID()] = w
	}
	return nil
}

// SetCurrent makes the KEK named id, which the ring must hold, the one new
// keys are wrapped with.
func (r *Ring) SetCurrent(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.byID[id]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownKEK, id)
	}
	r.current = w
	return nil
}

// IDs lists every KEK in the ring, sorted.
func (r *Ring) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]string, 0, len(r.byID))
	for id := range r.byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Remove drops the KEK named id, a private volume's key when the volume is
// locked (ADR-0045). The current KEK cannot be removed; one not held is
// fine.
func (r *Ring) Remove(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current.ID() == id {
		return fmt.Errorf("keys: %q is the current KEK", id)
	}
	delete(r.byID, id)
	return nil
}

// WrapWith seals plaintext with the KEK named id, which the ring must hold
// but need not be current: a private volume's key (ADR-0045).
func (r *Ring) WrapWith(ctx context.Context, id string, plaintext, aad []byte) ([]byte, error) {
	r.mu.RLock()
	w, ok := r.byID[id]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKEK, id)
	}
	wrapped, err := w.Wrap(ctx, plaintext, aad)
	if err != nil {
		return nil, fmt.Errorf("keys: wrap with %s: %w", id, err)
	}
	return wrapped, nil
}

// Wrap seals plaintext with the current KEK and returns that KEK's id with
// the result.
func (r *Ring) Wrap(ctx context.Context, plaintext, aad []byte) (kekID string, wrapped []byte, err error) {
	r.mu.RLock()
	cur := r.current
	r.mu.RUnlock()
	wrapped, err = cur.Wrap(ctx, plaintext, aad)
	if err != nil {
		return "", nil, fmt.Errorf("keys: wrap with %s: %w", cur.ID(), err)
	}
	return cur.ID(), wrapped, nil
}

// Unwrap opens wrapped with the KEK named kekID.
func (r *Ring) Unwrap(ctx context.Context, kekID string, wrapped, aad []byte) ([]byte, error) {
	r.mu.RLock()
	w, ok := r.byID[kekID]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q (ring holds %v)", ErrUnknownKEK, kekID, r.IDs())
	}
	pt, err := w.Unwrap(ctx, wrapped, aad)
	if err != nil {
		return nil, fmt.Errorf("keys: unwrap with %s: %w", kekID, err)
	}
	return pt, nil
}
