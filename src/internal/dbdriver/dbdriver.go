// Package dbdriver is how TritonDrive's databases are chosen by name
// (ADR-0016). Each store -- the control plane's system store, Layer 3's
// namespace, Layer 1's placements -- is an interface with its own registry
// of drivers. SQLite is built in and the default; a server database such as
// PostgreSQL would be another driver, registered the same way, and every
// driver must pass its store's conformance suite.
//
// A location says where a store's data lives, in the driver's own terms:
// a file path for SQLite, a connection URL for a server database.
//
// Snapshots, which the pool keeps in the cloud for recovery, are always
// SQLite database files whatever the live driver, so a pool snapshotted on
// one database can be imported on another.
package dbdriver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Default is the driver used when none is named.
const Default = "sqlite"

// Lifecycle manages where a store's data lives, apart from opening it.
type Lifecycle interface {
	// Exists reports whether location holds a store.
	Exists(ctx context.Context, location string) (bool, error)
	// Install fills an empty location from a snapshot file.
	Install(ctx context.Context, location, snapshot string) error
	// Retire moves the store at location aside under tag, keeping it for
	// inspection, and leaves the location empty. An empty location is fine.
	Retire(ctx context.Context, location, tag string) error
	// Remove deletes the store at location. An empty location is fine.
	Remove(ctx context.Context, location string) error
}

// Registry holds the drivers of one kind of store.
type Registry[D any] struct {
	kind    string
	mu      sync.RWMutex
	drivers map[string]D
}

// NewRegistry makes an empty registry; kind names the store in errors.
func NewRegistry[D any](kind string) *Registry[D] {
	return &Registry[D]{kind: kind, drivers: map[string]D{}}
}

// Register adds a driver. Registering a name twice panics: it is a build
// mistake.
func (r *Registry[D]) Register(name string, d D) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.drivers[name]; dup {
		panic(fmt.Sprintf("dbdriver: %s driver %q registered twice", r.kind, name))
	}
	r.drivers[name] = d
}

// Get returns the named driver; the empty name is Default.
func (r *Registry[D]) Get(name string) (D, error) {
	if name == "" {
		name = Default
	}
	r.mu.RLock()
	d, ok := r.drivers[name]
	r.mu.RUnlock()
	if !ok {
		var zero D
		return zero, fmt.Errorf("no %s database driver %q (available: %s)", r.kind, name, strings.Join(r.Names(), ", "))
	}
	return d, nil
}

// Names lists the registered drivers.
func (r *Registry[D]) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.drivers))
	for n := range r.drivers {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}
