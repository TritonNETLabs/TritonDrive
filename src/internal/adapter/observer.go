package adapter

import (
	"errors"
	"io"
	"io/fs"
	"sync/atomic"
)

// Observer is told about share traffic, for metrics. Adapters report only
// after a share has been found, so share labels stay a bounded set.
type Observer interface {
	// ShareRequest records one request (WebDAV) or operation (SFTP) on a
	// share, with its outcome: ok, denied, not_found or error.
	ShareRequest(share, protocol, op, outcome string)
	// ShareBytes records bytes read from (out) or written to (in) a share.
	ShareBytes(share, protocol, direction string, n int64)
}

// NopObserver ignores share traffic.
type NopObserver struct{}

// ShareRequest implements Observer.
func (NopObserver) ShareRequest(share, protocol, op, outcome string) {}

// ShareBytes implements Observer.
func (NopObserver) ShareBytes(share, protocol, direction string, n int64) {}

// Outcomes of a share operation.
const (
	OutcomeOK       = "ok"
	OutcomeDenied   = "denied"
	OutcomeNotFound = "not_found"
	OutcomeError    = "error"
)

// OutcomeOf classifies an operation's error.
func OutcomeOf(err error) string {
	switch {
	case err == nil, errors.Is(err, io.EOF):
		return OutcomeOK
	case errors.Is(err, fs.ErrPermission), errors.Is(err, ErrDenied):
		return OutcomeDenied
	case errors.Is(err, fs.ErrNotExist):
		return OutcomeNotFound
	}
	return OutcomeError
}

// ByteCounter counts bytes and reports them in batches when flushed, so a
// file read in many small pieces makes one report.
type ByteCounter struct {
	n atomic.Int64
}

// Add counts n bytes.
func (c *ByteCounter) Add(n int) {
	if n > 0 {
		c.n.Add(int64(n))
	}
}

// Take returns the bytes counted since the last Take.
func (c *ByteCounter) Take() int64 { return c.n.Swap(0) }
