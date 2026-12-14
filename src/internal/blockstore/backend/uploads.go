package backend

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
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
//
// Uploads a second (ADR-0070). Uploads at once are not enough for an
// account that takes only so many a second: one at a time, uploads taking
// 200 ms are five a second, and Drive takes about two. So once an account
// refuses one for rate, its uploads are paced too: they start no faster
// than half what it took in the second before, at least minPace a second.
// The pace grows by a quarter after about a second's worth taken in a row,
// and past maxPace it is dropped. A refused upload's retry waits for its
// turn in the pace, ahead of the others, so it is not refused again at
// once and does not run out of tries. A provider's own wait (Retry-After)
// holds all the account's uploads until it has passed.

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

	minPace = 1.0 // uploads a second
	maxPace = 32.0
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
	l := limiterOf(b)
	if l == nil {
		return 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit, true
}

// UploadPace reports how many uploads a second b's are held to, if they
// are: once it has refused some for rate (ADR-0070).
func UploadPace(b Backend) (float64, bool) {
	l := limiterOf(b)
	if l == nil {
		return 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pace, l.pace > 0
}

func limiterOf(b Backend) *limited {
	for b != nil {
		if l, ok := b.(*limited); ok {
			return l
		}
		u, ok := b.(interface{ Unwrap() Backend })
		if !ok {
			return nil
		}
		b = u.Unwrap()
	}
	return nil
}

type limited struct {
	Backend
	max int

	mu       sync.Mutex
	limit    int
	running  int
	taken    int               // uploads taken in a row since the limit last changed
	era      uint64            // halvings so far
	freed    chan struct{}     // closed, and replaced, when a place may be free
	refused  map[ObjectID]bool // refused for rate: their retries go first
	retrying int               // retries waiting for a place

	pace  float64     // uploads a second; 0 while not paced
	paced int         // uploads taken in a row since the pace last changed
	next  time.Time   // the soonest the next upload starts
	took  []time.Time // when the uploads taken in the last second ended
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

// begin waits for a free place and its turn in the pace, and takes them: a
// retry before any upload not yet tried.
func (l *limited) begin(ctx context.Context, id ObjectID) (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	retry := l.refused[id]
	if retry {
		delete(l.refused, id)
		l.retrying++
		defer func() {
			if l.retrying--; l.retrying == 0 {
				l.wake() // the uploads not yet tried, waiting for the retries
			}
		}()
	}
	for {
		var turn *time.Timer
		var due <-chan time.Time
		if l.running < l.limit && (retry || l.retrying == 0) {
			d := time.Until(l.next)
			if d <= 0 {
				break
			}
			turn = time.NewTimer(d)
			due = turn.C
		}
		freed := l.freed
		l.mu.Unlock()
		var err error
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-freed:
		case <-due:
		}
		if turn != nil {
			turn.Stop()
		}
		l.mu.Lock()
		if err != nil {
			return 0, err
		}
	}
	l.running++
	if l.pace > 0 {
		now := time.Now()
		l.next = later(l.next, now).Add(time.Duration(float64(time.Second) / l.pace))
	}
	return l.era, nil
}

// end gives the place back, and adjusts the limit and the pace to how the
// upload went.
func (l *limited) end(id ObjectID, era uint64, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running--
	now := time.Now()
	switch {
	case errors.Is(err, ErrThrottled):
		if len(l.refused) >= maxRefused {
			clear(l.refused)
		}
		l.refused[id] = true
		if era == l.era {
			l.limit, l.taken = max(l.limit/2, 1), 0
			took := float64(len(l.lastSecond(now)))
			if l.pace > 0 {
				took = min(took, l.pace)
			}
			l.pace, l.paced = max(took/2, minPace), 0
			if l.pace > maxPace { // a rush on an account that takes plenty
				l.pace = 0
			}
			l.era++
		}
		var hint RetryAfterError
		if errors.As(err, &hint) {
			l.next = later(l.next, now.Add(hint.RetryAfter()))
		}
	case err == nil:
		l.took = append(l.lastSecond(now), now)
		if l.taken++; l.taken >= l.limit && l.limit < l.max {
			l.limit, l.taken = l.limit+1, 0
		}
		if l.pace > 0 {
			if l.paced++; float64(l.paced) >= math.Ceil(l.pace) {
				l.pace, l.paced = l.pace*1.25, 0
				if l.pace > maxPace {
					l.pace = 0
				}
			}
		}
	}
	l.wake()
}

// lastSecond drops the uploads taken before the last second, and returns
// the rest.
func (l *limited) lastSecond(now time.Time) []time.Time {
	i := 0
	for i < len(l.took) && now.Sub(l.took[i]) > time.Second {
		i++
	}
	if i > 0 || len(l.took) >= maxTook {
		i = max(i, len(l.took)-maxTook+1)
		l.took = append(l.took[:0], l.took[i:]...)
	}
	return l.took
}

// maxTook bounds the uploads remembered as taken in the last second: far
// more than any pace.
const maxTook = 1024

// wake has the uploads waiting look again.
func (l *limited) wake() {
	close(l.freed)
	l.freed = make(chan struct{})
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
