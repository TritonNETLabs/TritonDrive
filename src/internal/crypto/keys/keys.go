package keys

import (
	"context"
	"errors"
	"fmt"
	"sort"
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
// new wrap, and older ones kept only to unwrap keys not yet rotated.
type Ring struct {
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
func (r *Ring) Current() string { return r.current.ID() }

// IDs lists every KEK in the ring, sorted.
func (r *Ring) IDs() []string {
	ids := make([]string, 0, len(r.byID))
	for id := range r.byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Wrap seals plaintext with the current KEK and returns that KEK's id with
// the result.
func (r *Ring) Wrap(ctx context.Context, plaintext, aad []byte) (kekID string, wrapped []byte, err error) {
	wrapped, err = r.current.Wrap(ctx, plaintext, aad)
	if err != nil {
		return "", nil, fmt.Errorf("keys: wrap with %s: %w", r.current.ID(), err)
	}
	return r.current.ID(), wrapped, nil
}

// Unwrap opens wrapped with the KEK named kekID.
func (r *Ring) Unwrap(ctx context.Context, kekID string, wrapped, aad []byte) ([]byte, error) {
	w, ok := r.byID[kekID]
	if !ok {
		return nil, fmt.Errorf("%w: %q (ring holds %v)", ErrUnknownKEK, kekID, r.IDs())
	}
	pt, err := w.Unwrap(ctx, wrapped, aad)
	if err != nil {
		return nil, fmt.Errorf("keys: unwrap with %s: %w", kekID, err)
	}
	return pt, nil
}
