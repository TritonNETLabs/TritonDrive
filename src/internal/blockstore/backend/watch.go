package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNoAnswer means a request moved nothing, either way, for its idle time:
// the provider stopped answering (ADR-0041). It is a kind of ErrUnavailable,
// so health counts the account unreachable, but WithRetry does not retry
// it: Layer 1 puts the shard on another account, or reads others, instead
// of waiting on the same provider again.
var ErrNoAnswer error = noAnswer{}

type noAnswer struct{}

func (noAnswer) Error() string        { return "backend: no answer" }
func (noAnswer) Is(target error) bool { return target == ErrUnavailable }

// NoAnswerAfter is how long a request of an HTTP driver may move nothing
// before it fails with ErrNoAnswer. A slow upload or download that keeps
// moving bytes never fails for it, however long it takes.
var NoAnswerAfter = 20 * time.Second

// Watch wraps an HTTP transport so that a request fails with ErrNoAnswer
// once nothing has moved for idle: none of its body taken to send, no
// answer, none of the answer's body read. A hung provider that stops
// reading what it is sent fills the connection's buffers, and the body
// stops being taken; one that took the body and does not answer sends
// nothing back. The caller's own cancellation stays its own.
func Watch(base http.RoundTripper, idle time.Duration) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &watching{base: base, idle: idle}
}

type watching struct {
	base http.RoundTripper
	idle time.Duration
}

func (w *watching) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	d := newDog(w.idle, cancel)
	r := req.Clone(ctx)
	if req.Body != nil && req.Body != http.NoBody {
		r.Body = &watched{rc: req.Body, d: d}
	}
	if req.GetBody != nil {
		r.GetBody = func() (io.ReadCloser, error) {
			b, err := req.GetBody()
			if err != nil || b == nil || b == http.NoBody {
				return b, err
			}
			return &watched{rc: b, d: d}, nil
		}
	}
	resp, err := w.base.RoundTrip(r)
	if err != nil {
		d.stop()
		cancel(nil)
		return nil, d.why(err)
	}
	d.kick()
	resp.Body = &watched{rc: resp.Body, d: d, end: func() { d.stop(); cancel(nil) }}
	return resp, nil
}

// dog cancels a request once nothing has moved for idle.
type dog struct {
	idle   time.Duration
	cancel context.CancelCauseFunc
	last   atomic.Int64 // UnixNano of the latest progress
	bitten atomic.Bool

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

func newDog(idle time.Duration, cancel context.CancelCauseFunc) *dog {
	d := &dog{idle: idle, cancel: cancel}
	d.kick()
	d.mu.Lock()
	d.timer = time.AfterFunc(idle, d.check)
	d.mu.Unlock()
	return d
}

// kick records progress.
func (d *dog) kick() { d.last.Store(time.Now().UnixNano()) }

// check runs when idle may have passed: it cancels the request, or waits
// for what is left of idle since the latest progress.
func (d *dog) check() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	left := d.idle - time.Since(time.Unix(0, d.last.Load()))
	if left > 0 {
		d.timer.Reset(left)
		return
	}
	d.bitten.Store(true)
	d.stopped = true
	d.cancel(fmt.Errorf("%w for %s", ErrNoAnswer, d.idle))
}

func (d *dog) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = true
	d.timer.Stop()
}

// why says a request failed for no answer, if the dog cancelled it.
func (d *dog) why(err error) error {
	if err == nil || !d.bitten.Load() || errors.Is(err, ErrNoAnswer) {
		return err
	}
	return fmt.Errorf("%w for %s: %v", ErrNoAnswer, d.idle, err)
}

// watched is a request or answer body whose reads count as progress. An
// answer's body ends the watch when it is read to its end or closed.
type watched struct {
	rc   io.ReadCloser
	d    *dog
	end  func()
	once sync.Once
}

func (b *watched) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.d.kick()
	}
	if err == io.EOF && b.end != nil {
		b.once.Do(b.end)
	} else if err != nil {
		err = b.d.why(err)
	}
	return n, err
}

func (b *watched) Close() error {
	if b.end != nil {
		b.once.Do(b.end)
	}
	return b.rc.Close()
}
