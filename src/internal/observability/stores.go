package observability

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Namespace times the namespace store's hot operations. Other methods pass
// through untimed.
func (m *Metrics) Namespace(s meta.Store) meta.Store { return &timedMeta{Store: s, m: m} }

type timedMeta struct {
	meta.Store
	m *Metrics
}

func (t *timedMeta) Get(ctx context.Context, id int64) (meta.Inode, error) {
	defer t.m.ObserveStore("namespace", "get", time.Now())
	return t.Store.Get(ctx, id)
}

func (t *timedMeta) Lookup(ctx context.Context, parent int64, name string) (meta.Inode, error) {
	defer t.m.ObserveStore("namespace", "lookup", time.Now())
	return t.Store.Lookup(ctx, parent, name)
}

func (t *timedMeta) Children(ctx context.Context, parent int64) ([]meta.Inode, error) {
	defer t.m.ObserveStore("namespace", "children", time.Now())
	return t.Store.Children(ctx, parent)
}

func (t *timedMeta) Create(ctx context.Context, volume, parent int64, name string, kind meta.Kind, mode uint32) (meta.Inode, error) {
	defer t.m.ObserveStore("namespace", "create", time.Now())
	return t.Store.Create(ctx, volume, parent, name, kind, mode)
}

func (t *timedMeta) Apply(ctx context.Context, c meta.Change) error {
	defer t.m.ObserveStore("namespace", "apply", time.Now())
	return t.Store.Apply(ctx, c)
}

// SetXattr is hot over SMB: Samba stores DOS attributes on every new file.
func (t *timedMeta) SetXattr(ctx context.Context, id int64, name string, value []byte, how meta.XattrHow) error {
	defer t.m.ObserveStore("namespace", "set_xattr", time.Now())
	return t.Store.SetXattr(ctx, id, name, value, how)
}

func (t *timedMeta) Pin(ctx context.Context, id blockstore.BlockID, expires time.Time) error {
	defer t.m.ObserveStore("namespace", "pin", time.Now())
	return t.Store.Pin(ctx, id, expires)
}

// Placements times the placement store's reads and writes.
func (m *Metrics) Placements(s redundancy.DurablePlacementStore) redundancy.DurablePlacementStore {
	return &timedPlacements{DurablePlacementStore: s, m: m}
}

type timedPlacements struct {
	redundancy.DurablePlacementStore
	m *Metrics
}

func (t *timedPlacements) Get(ctx context.Context, id blockstore.BlockID) (redundancy.Placement, error) {
	defer t.m.ObserveStore("placements", "get", time.Now())
	return t.DurablePlacementStore.Get(ctx, id)
}

func (t *timedPlacements) Put(ctx context.Context, p redundancy.Placement) error {
	defer t.m.ObserveStore("placements", "put", time.Now())
	return t.DurablePlacementStore.Put(ctx, p)
}

func (t *timedPlacements) Delete(ctx context.Context, id blockstore.BlockID) error {
	defer t.m.ObserveStore("placements", "delete", time.Now())
	return t.DurablePlacementStore.Delete(ctx, id)
}

// System times the system store's units of work.
func (m *Metrics) System(s systemstore.Store) systemstore.Store { return &timedSystem{Store: s, m: m} }

type timedSystem struct {
	systemstore.Store
	m *Metrics
}

func (t *timedSystem) View(ctx context.Context, fn func(systemstore.Tx) error) error {
	defer t.m.ObserveStore("system", "view", time.Now())
	return t.Store.View(ctx, fn)
}

func (t *timedSystem) Update(ctx context.Context, fn func(systemstore.Tx) error) error {
	defer t.m.ObserveStore("system", "update", time.Now())
	return t.Store.Update(ctx, fn)
}

// Shares is the observer the share adapters report to.
func (m *Metrics) Shares() adapter.Observer { return shareObserver{m} }

type shareObserver struct{ m *Metrics }

func (o shareObserver) ShareRequest(share, protocol, op, outcome string) {
	o.m.shareRequests.WithLabelValues(share, protocol, op, outcome).Inc()
}

func (o shareObserver) ShareBytes(share, protocol, direction string, n int64) {
	o.m.shareBytes.WithLabelValues(share, protocol, direction).Add(float64(n))
}

// API times the web application's API requests by route: the pattern the
// API's router matched, so the label set stays small.
func (m *Metrics) API(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(sw, r)
		route := r.Pattern
		if route == "" || route == "/api/" {
			route = "unmatched"
		}
		m.httpSeconds.WithLabelValues(route, r.Method, strconv.Itoa(sw.code)).Observe(time.Since(start).Seconds())
	})
}

type statusWriter struct {
	http.ResponseWriter
	code    int
	written bool
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.written {
		s.code, s.written = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	s.written = true
	return s.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the original writer.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (t *timedMeta) LookupFold(ctx context.Context, parent int64, name string) (meta.Inode, error) {
	defer t.m.ObserveStore("namespace", "lookup_fold", time.Now())
	return t.Store.LookupFold(ctx, parent, name)
}
