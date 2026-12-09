package redundancy

import (
	"errors"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// health remembers which backends are failing, so placement and reads try
// healthy ones first instead of waiting on a provider that is down,
// throttling or refusing the account (ADR-0041).
//
//   - A transient failure -- unavailable, throttled, or no answer
//     (backend.ErrNoAnswer: a request that moved nothing for a while) --
//     marks a backend unhealthy for a cool-down that doubles with each
//     failure in a row, up to 16 times the first. It only
//     reorders; it never excludes, because a backend marked unhealthy may
//     hold the only copy left.
//   - Refused credentials mark it unhealthy until a request to it succeeds,
//     such as the usage refresh once the account is signed in again. New
//     shards are not placed on it meanwhile (candidateGroups).
//
// Any success clears both.
type health struct {
	mu       sync.Mutex
	failed   map[string]failure
	refusals map[string]failure
	cooldown time.Duration
	now      func() time.Time
}

// failure is a run of failures of one kind: since the first, the last,
// how many, and the last one's message.
type failure struct {
	first, last time.Time
	n           int
	msg         string
}

func newHealth(cooldown time.Duration, now func() time.Time) *health {
	return &health{failed: map[string]failure{}, refusals: map[string]failure{}, cooldown: cooldown, now: now}
}

// observe records the outcome of one request to a backend.
func (h *health) observe(name string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case err == nil:
		delete(h.failed, name)
		delete(h.refusals, name)
	case errors.Is(err, backend.ErrCredentials):
		h.refusals[name] = h.again(h.refusals[name], err)
	case backend.IsTransient(err):
		h.failed[name] = h.again(h.failed[name], err)
	}
}

func (h *health) again(f failure, err error) failure {
	now := h.now()
	if f.n == 0 {
		f.first = now
	}
	f.last, f.msg = now, err.Error()
	f.n++
	return f
}

// cooling is how long a backend that failed n times in a row is unhealthy.
func (h *health) cooling(n int) time.Duration {
	return h.cooldown << min(max(n-1, 0), 4)
}

func (h *health) healthy(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.refusals[name]; ok {
		return false
	}
	f, ok := h.failed[name]
	return !ok || h.now().Sub(f.last) >= h.cooling(f.n)
}

// refused reports whether the provider refused the backend's credentials,
// with no success since.
func (h *health) refused(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.refusals[name]
	return ok
}

// problem is what is wrong with a backend now, for the pool page: refused
// credentials, or failures within their cool-down; nil when nothing is.
func (h *health) problem(name string) *Problem {
	h.mu.Lock()
	defer h.mu.Unlock()
	if f, ok := h.refusals[name]; ok {
		return &Problem{Kind: ProblemRefused, Since: f.first, Last: f.last, Message: f.msg}
	}
	if f, ok := h.failed[name]; ok && h.now().Sub(f.last) < h.cooling(f.n) {
		return &Problem{Kind: ProblemUnreachable, Since: f.first, Last: f.last, Message: f.msg}
	}
	return nil
}

// Problem is what is wrong with a backend (ADR-0041).
type Problem struct {
	// Kind is ProblemRefused or ProblemUnreachable.
	Kind string
	// Since is the first failure of the run, Last the latest, Message what
	// the latest said.
	Since, Last time.Time
	Message     string
}

// Problems a backend can have.
const (
	ProblemRefused     = "refused"     // the provider refused its credentials
	ProblemUnreachable = "unreachable" // it failed, or did not answer in time
)
