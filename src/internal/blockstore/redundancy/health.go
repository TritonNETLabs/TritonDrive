package redundancy

import (
	"sync"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
)

// health remembers which backends failed recently with a transient error, so
// placement and reads try healthy ones first instead of waiting on a provider
// that is down or throttling. It only reorders; it never excludes, because a
// backend marked unhealthy may be the only copy left.
type health struct {
	mu       sync.Mutex
	failedAt map[string]time.Time
	cooldown time.Duration
	now      func() time.Time
}

func newHealth(cooldown time.Duration, now func() time.Time) *health {
	return &health{failedAt: map[string]time.Time{}, cooldown: cooldown, now: now}
}

// observe records the outcome of one request to a backend.
func (h *health) observe(name string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case err == nil:
		delete(h.failedAt, name)
	case backend.IsTransient(err):
		h.failedAt[name] = h.now()
	}
}

func (h *health) healthy(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.failedAt[name]
	return !ok || h.now().Sub(t) >= h.cooldown
}
