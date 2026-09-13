package redundancy

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
)

// MemoryPlacements is a PlacementStore held in memory. It is for tests: a
// restart forgets every placement. Use OpenSQLitePlacements in the daemon.
type MemoryPlacements struct {
	mu      sync.Mutex
	m       map[blockstore.BlockID]Placement
	meta    map[string]string
	pieces  map[blockstore.BlockID]Piece
	live    map[blockstore.BlockID]PackUsage // per pack
	retired map[blockstore.BlockID]time.Time
	lost    map[blockstore.BlockID]time.Time
}

// NewMemoryPlacements returns an empty in-memory placement store.
func NewMemoryPlacements() *MemoryPlacements {
	return &MemoryPlacements{m: map[blockstore.BlockID]Placement{}, meta: map[string]string{},
		pieces: map[blockstore.BlockID]Piece{}, live: map[blockstore.BlockID]PackUsage{}, retired: map[blockstore.BlockID]time.Time{},
		lost: map[blockstore.BlockID]time.Time{}}
}

// MarkLost implements PlacementStore.
func (s *MemoryPlacements) MarkLost(ctx context.Context, id blockstore.BlockID, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[id]; !ok {
		return nil
	}
	if _, ok := s.lost[id]; !ok {
		s.lost[id] = at
	}
	return nil
}

// MarkFound implements PlacementStore.
func (s *MemoryPlacements) MarkFound(ctx context.Context, id blockstore.BlockID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lost, id)
	return nil
}

// ListLost implements PlacementStore.
func (s *MemoryPlacements) ListLost(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var ids []blockstore.BlockID
	for id := range s.lost {
		if bytes.Compare(id[:], after[:]) > 0 {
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

// Locate implements PlacementStore.
func (s *MemoryPlacements) Locate(ctx context.Context, id blockstore.BlockID) (Placement, *Piece, error) {
	if err := ctx.Err(); err != nil {
		return Placement{}, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.m[id]; ok {
		return p.Clone(), nil, nil
	}
	pc, ok := s.pieces[id]
	if !ok {
		return Placement{}, nil, fmt.Errorf("placement %s: %w", id, blockstore.ErrNotFound)
	}
	p, ok := s.m[pc.Pack]
	if !ok {
		return Placement{}, nil, fmt.Errorf("piece %s: its pack: placement %s: %w", id, pc.Pack, blockstore.ErrNotFound)
	}
	return p.Clone(), &pc, nil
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
	s.putLocked(p)
	return nil
}

func (s *MemoryPlacements) putLocked(p Placement) {
	s.m[p.ID] = p.Clone()
	if p.Pack {
		u := s.live[p.ID]
		u.ID, u.Size, u.Profile = p.ID, p.Size, p.Profile
		s.live[p.ID] = u
	}
}

// Delete implements PlacementStore.
func (s *MemoryPlacements) Delete(ctx context.Context, id blockstore.BlockID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
	delete(s.live, id)
	delete(s.retired, id)
	delete(s.lost, id)
	return nil
}

// ---- Packs ---------------------------------------------------------------------

func (s *MemoryPlacements) count(pack blockstore.BlockID, pieces, bytes int64) {
	u := s.live[pack]
	u.LivePieces += pieces
	u.LiveBytes += bytes
	s.live[pack] = u
	if pieces > 0 {
		delete(s.retired, pack)
	}
}

func (s *MemoryPlacements) retireEmpty(packs []blockstore.BlockID, now time.Time) {
	for _, id := range packs {
		p, ok := s.m[id]
		if !ok || !p.Pack || s.live[id].LivePieces > 0 {
			continue
		}
		if _, done := s.retired[id]; !done {
			s.retired[id] = now
		}
	}
}

// PutPack implements PlacementStore.
func (s *MemoryPlacements) PutPack(ctx context.Context, pack Placement, pieces []Piece) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pack.Pack = true
	if err := validatePack(pack, pieces); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[pack.ID]; !ok {
		s.putLocked(pack)
	}
	for _, pc := range pieces {
		if _, ok := s.pieces[pc.ID]; ok {
			continue
		}
		s.pieces[pc.ID] = pc
		s.count(pc.Pack, 1, pc.Size)
	}
	s.retireEmpty([]blockstore.BlockID{pack.ID}, pack.CreatedAt)
	return nil
}

// DeletePiece implements PlacementStore.
func (s *MemoryPlacements) DeletePiece(ctx context.Context, id blockstore.BlockID, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pc, ok := s.pieces[id]
	if !ok {
		return nil
	}
	delete(s.pieces, id)
	s.count(pc.Pack, -1, -pc.Size)
	s.retireEmpty([]blockstore.BlockID{pc.Pack}, now)
	return nil
}

// Pieces implements PlacementStore.
func (s *MemoryPlacements) Pieces(ctx context.Context, pack blockstore.BlockID) ([]Piece, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var out []Piece
	for _, pc := range s.pieces {
		if pc.Pack == pack {
			out = append(out, pc)
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Offset < out[j].Offset })
	return out, nil
}

// MovePieces implements PlacementStore.
func (s *MemoryPlacements) MovePieces(ctx context.Context, pack Placement, moves []Move, now time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	pack.Pack = true
	pieces := make([]Piece, len(moves))
	for i, m := range moves {
		pieces[i] = m.Piece
	}
	if err := validatePack(pack, pieces); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(pack)
	touched := []blockstore.BlockID{pack.ID}
	moved := 0
	for _, m := range moves {
		cur, ok := s.pieces[m.ID]
		if !ok || cur.Pack != m.From {
			continue
		}
		s.pieces[m.ID] = m.Piece
		s.count(m.From, -1, -m.Size)
		s.count(pack.ID, 1, m.Size)
		touched = append(touched, m.From)
		moved++
	}
	s.retireEmpty(touched, now)
	return moved, nil
}

// SparsePacks implements PlacementStore.
func (s *MemoryPlacements) SparsePacks(ctx context.Context, fraction float64, limit int) ([]PackUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var out []PackUsage
	created := map[blockstore.BlockID]time.Time{}
	for id, u := range s.live {
		if _, gone := s.retired[id]; gone {
			continue
		}
		if float64(u.LiveBytes) < float64(u.Size)*fraction {
			out = append(out, u)
			created[id] = s.m[id].CreatedAt
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return created[out[i].ID].Before(created[out[j].ID]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Retired implements PlacementStore.
func (s *MemoryPlacements) Retired(ctx context.Context, cutoff time.Time, limit int) ([]blockstore.BlockID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var out []blockstore.BlockID
	for id, at := range s.retired {
		if at.Before(cutoff) {
			out = append(out, id)
		}
	}
	at := s.retired
	sort.Slice(out, func(i, j int) bool { return at[out[i]].Before(at[out[j]]) })
	s.mu.Unlock()
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListVisible implements PlacementStore.
func (s *MemoryPlacements) ListVisible(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var ids []blockstore.BlockID
	for id, p := range s.m {
		if !p.Pack && bytes.Compare(id[:], after[:]) > 0 {
			ids = append(ids, id)
		}
	}
	for id := range s.pieces {
		if bytes.Compare(id[:], after[:]) > 0 {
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

// ---- Listings ----------------------------------------------------------------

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
	sum := Summary{Backends: map[string]BackendUsage{}, Profiles: map[string]ProfileUsage{}, LostBlocks: int64(len(s.lost))}
	for _, p := range s.m {
		sum.Blocks++
		sum.LogicalBytes += p.Size
		if p.Pack {
			sum.Packs++
			sum.PackBytes += p.Size
			if _, ok := s.retired[p.ID]; ok {
				sum.RetiredPacks++
			}
		}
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
	for _, pc := range s.pieces {
		sum.Pieces++
		sum.PieceBytes += pc.Size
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
