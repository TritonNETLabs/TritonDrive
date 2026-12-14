package backend

import (
	"context"
	"errors"
	"sync"
)

// Uploads at once (ADR-0069). A file's blocks go up together, and so do
// files, packs and the journal's batches; an account takes only so many at
// once. Providers say so by refusing uploads for rate: Google Drive takes
// about two new files a second, each piece being one. An account that
// refuses for long enough rests (ADR-0041), and saves fail when too few
// accounts take uploads -- so each account's uploads are paced by what it
// takes, before it gets there.
//
// The limit adjusts itself, as a network connection's window does: one more
// after as many uploads in a row as the limit, taken; half, at least one,
// when one is refused for rate. Refused uploads that began before the last
// halving don't halve it again: they were all answered for the same rush.
//
// A refused upload's retry goes ahead of uploads not yet tried: while it
// waited out its retry delay, the others took the places, and could keep
// taking them until it ran out of tries -- and the account rests.

// UploadLimits tunes LimitUploads.
type UploadLimits struct {
	// Start is the limit at first. Default 4.
	Start int
	// Max is the most it grows to. Default 16.
	Max int
}

const (
	defaultUploadsStart = 4
	defaultUploadsMax   = 16
)

// LimitUploads limits how many uploads (Put) to b run at once, to a limit
// that adjusts itself to b's refusals. Placed inside WithRetry, it sees each
// attempt: a refusal slows the retries too.
func LimitUploads(b Backend, o UploadLimits) Backend {
	if o.Start <= 0 {
		o.Start = defaultUploadsStart
	}
	if o.Max <= 0 {
		o.Max = defaultUploadsMax
	}
	o.Start = min(o.Start, o.Max)
	return &limited{Backend: b, max: o.Max, limit: o.Start, freed: make(chan struct{}), refused: map[ObjectID]bool{}}
}

// UploadsAtOnce reports the limit on b's uploads at once, if b, or a
// backend it wraps, has one.
func UploadsAtOnce(b Backend) (int, bool) {
	for b != nil {
		if l, ok := b.(*limited); ok {
			l.mu.Lock()
			defer l.mu.Unlock()
			return l.limit, true
		}
		u, ok := b.(interface{ Unwrap() Backend })
		if !ok {
			return 0, false
		}
		b = u.Unwrap()
	}
	return 0, false
}

type limited struct {
	Backend
	max int

	mu       sync.Mutex
	limit    int
	running  int
	taken    int               // uploads taken in a row since the limit last changed
	era      uint64            // halvings so far
	freed    chan struct{}     // closed, and replaced, when an upload ends
	refused  map[ObjectID]bool // refused for rate: their retries go first
	retrying int               // retries waiting for a place
}

// maxRefused bounds the uploads remembered as refused; beyond it, the
// oldest are forgotten all at once. Uploads that ran out of tries are
// never tried again under the same name, but stay.
const maxRefused = 1024

// Unwrap returns the wrapped backend.
func (l *limited) Unwrap() Backend { return l.Backend }

// Usage passes the account's usage report through, when it has one.
func (l *limited) Usage(ctx context.Context) (Usage, error) {
	r, ok := l.Backend.(UsageReporter)
	if !ok {
		return Usage{}, ErrNotSupported
	}
	return r.Usage(ctx)
}

func (l *limited) Put(ctx context.Context, id ObjectID, data []byte) error {
	era, err := l.begin(ctx, id)
	if err != nil {
		return err
	}
	err = l.Backend.Put(ctx, id, data)
	l.end(id, era, err)
	return err
}

// begin waits for a free place, and takes it: a retry before any upload not
// yet tried.
func (l *limited) begin(ctx context.Context, id ObjectID) (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	retry := l.refused[id]
	if retry {
		delete(l.refused, id)
		l.retrying++
		defer func() { l.retrying-- }()
	}
	for l.running >= l.limit || !retry && l.retrying > 0 {
		freed := l.freed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			l.mu.Lock()
			return 0, ctx.Err()
		case <-freed:
		}
		l.mu.Lock()
	}
	l.running++
	return l.era, nil
}

// end gives the place back, and adjusts the limit to how the upload went.
func (l *limited) end(id ObjectID, era uint64, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running--
	switch {
	case errors.Is(err, ErrThrottled):
		if len(l.refused) >= maxRefused {
			clear(l.refused)
		}
		l.refused[id] = true
		if era == l.era {
			l.limit, l.taken = max(l.limit/2, 1), 0
			l.era++
		}
	case err == nil:
		if l.taken++; l.taken >= l.limit && l.limit < l.max {
			l.limit, l.taken = l.limit+1, 0
		}
	}
	close(l.freed)
	l.freed = make(chan struct{})
}
