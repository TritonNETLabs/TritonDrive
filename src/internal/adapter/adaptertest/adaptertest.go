// Package adaptertest provides a fixed adapter.Directory for adapter tests.
package adaptertest

import (
	"context"
	"errors"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// Directory is an in-memory adapter.Directory.
type Directory struct {
	mu        sync.Mutex
	passwords map[string]string
	grants    map[string][]adapter.Grant
	// GrantsErr, if set, fails every Grants call.
	GrantsErr error
}

// New returns an empty directory.
func New() *Directory {
	return &Directory{passwords: map[string]string{}, grants: map[string][]adapter.Grant{}}
}

// AddUser adds a user with a password.
func (d *Directory) AddUser(user, password string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.passwords[user] = password
}

// Grant gives a user access to a share.
func (d *Directory) Grant(user string, g adapter.Grant) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.grants[user] = append(d.grants[user], g)
}

// Revoke removes all of a user's grants.
func (d *Directory) Revoke(user string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.grants, user)
}

// Authenticate implements adapter.Directory.
func (d *Directory) Authenticate(ctx context.Context, user, password string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, ok := d.passwords[user]; !ok || p != password {
		return adapter.ErrDenied
	}
	return nil
}

// Grants implements adapter.Directory.
func (d *Directory) Grants(ctx context.Context, user string) ([]adapter.Grant, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.GrantsErr != nil {
		return nil, d.GrantsErr
	}
	return append([]adapter.Grant(nil), d.grants[user]...), nil
}

// ErrInjected is a convenient error for GrantsErr.
var ErrInjected = errors.New("adaptertest: injected failure")

// Recorder is an adapter.Observer that keeps what it is told.
type Recorder struct {
	mu       sync.Mutex
	requests []string
	bytes    map[string]int64
}

// ShareRequest implements adapter.Observer.
func (r *Recorder) ShareRequest(share, protocol, op, outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, share+" "+protocol+" "+op+" "+outcome)
}

// ShareBytes implements adapter.Observer.
func (r *Recorder) ShareBytes(share, protocol, direction string, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bytes == nil {
		r.bytes = map[string]int64{}
	}
	r.bytes[share+" "+protocol+" "+direction] += n
}

// Requests returns the requests reported, as "share protocol op outcome",
// and forgets them.
func (r *Recorder) Requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.requests
	r.requests = nil
	return out
}

// Bytes returns the bytes reported for "share protocol direction".
func (r *Recorder) Bytes(key string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytes[key]
}
