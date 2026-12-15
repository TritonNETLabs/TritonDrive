package server

import (
	"errors"
	"net/netip"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// accessCache keeps what share requests ask of the control plane: who a
// Unix user id acts for, a user's grants, a share's grant for Samba's own
// lookups, an NFS client's grants. Shares ask on every request, so that a
// revoked share, a removed password or a read-only grant takes effect at
// once (ADR-0020), and Samba asks three times for each file of a listing.
// The answers come from the system database and the pool's volumes, which
// change far less often than they are read.
//
// Any change empties it: every write to the system database (update, and
// the merge of an imported pool's), the pool's filesystem opening or
// closing, and a volume made, changed or deleted. A lookup made while a
// change was being made is not kept, so a request made after a change
// returns is never given what was true before it. It lives in the node's
// memory: nodes sharing a server database would have to tell each other of
// their changes.
type accessCache struct {
	mu     sync.RWMutex
	gen    uint64 // changes so far
	users  map[int64]answer[string]
	grants map[string]answer[[]adapter.Grant]
	shares map[string]answer[adapter.Grant]
	hosts  map[netip.Addr]answer[[]adapter.Grant]
	cors   map[string]answer[[]byte] // buckets' CORS rules, by share name (ADR-0072)
	// policies are buckets' policies, by share name (ADR-0076).
	policies map[string]answer[policyAnswer]
}

type answer[T any] struct {
	v   T
	err error
}

// changed forgets every answer. Call it after a change is made.
func (c *accessCache) changed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	clear(c.users)
	clear(c.grants)
	clear(c.shares)
	clear(c.hosts)
	clear(c.cors)
	clear(c.policies)
}

// remember returns the kept answer for key in *m, or reads it and keeps it
// until the next change: an answer, or a refusal (adapter.ErrDenied), but
// not a failure to read. One read while a change was made is not kept.
func remember[K comparable, T any](c *accessCache, m *map[K]answer[T], key K, read func() (T, error)) (T, error) {
	c.mu.RLock()
	a, ok := (*m)[key]
	gen := c.gen
	c.mu.RUnlock()
	if ok {
		return a.v, a.err
	}
	v, err := read()
	if err != nil && !errors.Is(err, adapter.ErrDenied) {
		return v, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen == gen {
		if *m == nil {
			*m = map[K]answer[T]{}
		}
		(*m)[key] = answer[T]{v: v, err: err}
	}
	return v, err
}
