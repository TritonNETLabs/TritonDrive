// Package backend defines Layer 1a: the generic storage-provider interface
// and the registry that provider drivers plug into.
//
// Drivers are deliberately dumb. A driver moves opaque bytes to and from one
// provider account and knows nothing about encryption, redundancy, placement
// or the namespace. All of that lives above it, in the redundancy layer, which
// talks to every provider through Backend alone.
//
// Adding a provider means writing one package that implements Backend and
// registers a Factory under its provider name -- see registry.go. Nothing
// above this package changes.
package backend

import (
	"context"
	"errors"
	"time"
)

// ObjectID names one opaque object inside a single provider account.
//
// This is not a BlockID. One block may become several objects (shards), and
// the mapping between them is owned by the redundancy layer.
type ObjectID string

// ObjectInfo describes one stored object.
type ObjectInfo struct {
	ID      ObjectID
	Size    int64
	ModTime time.Time
}

// Backend is one storage provider account: a Google Drive login, an S3 bucket,
// a Backblaze bucket. Implementations must be safe for concurrent use.
//
// Contract, enforced by the backendtest suite:
//
//   - Put creates or replaces the object. It does not retain data.
//   - Get returns bytes [offset, offset+length) of the object; length -1 means
//     to the end. A range outside the object is ErrInvalidRange. The returned
//     slice belongs to the caller.
//   - Delete is idempotent: deleting a missing object succeeds.
//   - Get and Stat report a missing object with ErrNotFound.
//   - List calls fn once per stored object whose id starts with prefix ("" for
//     all), in no particular order, and stops at the first error fn returns,
//     returning that error.
//   - Every call fails with the context's error if the context is done.
//   - A failure that may succeed on retry wraps ErrUnavailable or
//     ErrThrottled, so callers can tell it from a permanent one.
type Backend interface {
	// Name is the operator-assigned identifier from configuration, used in
	// logs, metrics and placement records.
	Name() string

	// Domain reports the failure domain this backend belongs to, as a
	// slash-separated path from coarse to fine, for example
	// "google/account-a" or "cloudflare". Placement never puts two shards of
	// the same stripe into one domain.
	//
	// This is the single most important field for durability, and the easiest
	// to get wrong: six Google Drive accounts owned by one person are ONE
	// failure domain, not six, because a single suspension takes them all.
	Domain() string

	Put(ctx context.Context, id ObjectID, data []byte) error
	Get(ctx context.Context, id ObjectID, offset, length int64) ([]byte, error)
	Delete(ctx context.Context, id ObjectID) error
	Stat(ctx context.Context, id ObjectID) (ObjectInfo, error)
	List(ctx context.Context, prefix string, fn func(ObjectInfo) error) error
}

// Usage is an account's storage usage as the provider reports it. Used
// includes everything in the account, not only TritonDrive's objects.
type Usage struct {
	// Total is the account's capacity in bytes; 0 means unknown or unlimited.
	Total int64
	// Used is the bytes in use in the account.
	Used int64
	// Bin is the part of Used in the provider's recycle bin: deleted
	// objects that take room until the provider empties it (ADR-0053).
	Bin int64
}

// UsageReporter is implemented by drivers that can report account usage, such
// as Google Drive's storage quota. It is optional: without it Layer 1 treats
// the account as unlimited unless the operator sets a quota.
type UsageReporter interface {
	Usage(ctx context.Context) (Usage, error)
}

// RetryAfterError is implemented by errors that carry a provider's hint for
// how long to wait before retrying, such as an HTTP Retry-After header.
type RetryAfterError interface {
	error
	RetryAfter() time.Duration
}

// Errors drivers return, wrapped with provider detail. Compare with errors.Is.
var (
	// ErrNotFound means the object does not exist.
	ErrNotFound = errors.New("backend: object not found")

	// ErrInvalidRange means a Get range falls outside the object.
	ErrInvalidRange = errors.New("backend: invalid range")

	// ErrUnavailable means the provider could not be reached or failed in a
	// way that may succeed on retry: network errors, 5xx responses.
	ErrUnavailable = errors.New("backend: provider unavailable")

	// ErrThrottled means the provider rejected the request for exceeding a
	// rate or request quota. Retry later, slower.
	ErrThrottled = errors.New("backend: request throttled")

	// ErrCapacity means the account is out of storage space.
	ErrCapacity = errors.New("backend: out of capacity")

	// ErrCredentials means the provider refused the account's credentials:
	// revoked, expired or wrong. Retrying does not help: the account must
	// be signed in again, or its key fixed (ADR-0041).
	ErrCredentials = errors.New("backend: credentials refused")

	// ErrNotSupported means the driver does not implement an optional
	// capability, such as usage reporting.
	ErrNotSupported = errors.New("backend: not supported")
)

// UsageOf asks b for its usage. ok is false when the driver cannot report it.
func UsageOf(ctx context.Context, b Backend) (u Usage, ok bool, err error) {
	r, implements := b.(UsageReporter)
	if !implements {
		return Usage{}, false, nil
	}
	u, err = r.Usage(ctx)
	if errors.Is(err, ErrNotSupported) {
		return Usage{}, false, nil
	}
	return u, err == nil, err
}

// IsTransient reports whether err may succeed if retried later.
func IsTransient(err error) bool {
	return errors.Is(err, ErrUnavailable) || errors.Is(err, ErrThrottled)
}
