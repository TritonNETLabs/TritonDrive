package redundancy

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
)

// MemoryPlacements is a PlacementStore held in memory. It is for tests: a
// restart forgets every placement. Use OpenSQLitePlacements in the daemon.
type MemoryPlacements struct {
	mu   sync.Mutex
	m    map[blockstore.BlockID]Placement
	meta map[string]string
}

// NewMemoryPlacements returns an empty in-memory placement store.
func NewMemoryPlacements() *MemoryPlacements {
	return &MemoryPlacements{m: map[blockstore.BlockID]Placement{}, meta: map[string]string{}}
}

// Get implements PlacementStore.
func (s *MemoryPlacements) Get(ctx context.Context, id blockstore.BlockID) (Placement, error) {
	if err := ctx.Err(); err != nil {
		return Placement{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.m[id]
	if !ok {
		return Placement{}, fmt.Errorf("placement %s: %w", id, blockstore.ErrNotFound)
	}
	return p.Clone(), nil
}

// Put implements PlacementStore.
func (s *MemoryPlacements) Put(ctx context.Context, p Placement) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validatePlacement(p); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[p.ID] = p.Clone()
	return nil
}

// Delete implements PlacementStore.
func (s *MemoryPlacements) Delete(ctx context.Context, id blockstore.BlockID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
	return nil
}

func (s *MemoryPlacements) list(ctx context.Context, after blockstore.BlockID, limit int, keep func(Placement) bool) ([]blockstore.BlockID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	ids := make([]blockstore.BlockID, 0, len(s.m))
	for id, p := range s.m {
		if bytes.Compare(id[:], after[:]) > 0 && keep(p) {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	sort.Slice(ids, func(i, j int) bool { return bytes.Compare(ids[i][:], ids[j][:]) < 0 })
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

// List implements PlacementStore.
func (s *MemoryPlacements) List(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.list(ctx, after, limit, func(Placement) bool { return true })
}

// ListByBackend implements PlacementStore.
func (s *MemoryPlacements) ListByBackend(ctx context.Context, name string, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.list(ctx, after, limit, func(p Placement) bool { return p.shardOn(name) >= 0 })
}

// ListDegraded implements PlacementStore.
func (s *MemoryPlacements) ListDegraded(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	return s.list(ctx, after, limit, func(p Placement) bool { return p.MissingShards() > 0 })
}

// Summary implements PlacementStore.
func (s *MemoryPlacements) Summary(ctx context.Context) (Summary, error) {
	if err := ctx.Err(); err != nil {
		return Summary{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := Summary{Backends: map[string]BackendUsage{}, Profiles: map[string]ProfileUsage{}}
	for _, p := range s.m {
		sum.Blocks++
		sum.LogicalBytes += p.Size
		if p.MissingShards() > 0 {
			sum.DegradedBlocks++
		}
		pu := sum.Profiles[p.Profile]
		pu.Blocks++
		pu.Bytes += p.Size
		sum.Profiles[p.Profile] = pu
		for _, l := range p.Shards {
			if !l.Missing {
				bu := sum.Backends[l.BackendName]
				bu.Shards++
				bu.Bytes += p.ShardSize
				sum.Backends[l.BackendName] = bu
			}
		}
	}
	return sum, nil
}

// GetMeta implements PlacementStore.
func (s *MemoryPlacements) GetMeta(ctx context.Context, key string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.meta[key]
	return v, ok, nil
}

// SetMeta implements PlacementStore.
func (s *MemoryPlacements) SetMeta(ctx context.Context, key, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if value == "" {
		delete(s.meta, key)
	} else {
		s.meta[key] = value
	}
	return nil
}

// Close implements PlacementStore.
func (s *MemoryPlacements) Close() error { return nil }
