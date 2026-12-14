package redundancy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Records (ADR-0066). The pool's journal keeps small objects with the pool
// -- batches of record changes -- that are worth as much as the blocks
// they describe. Each goes whole to several failure domains: one more than
// the most any profile's blocks survive losing, so a record outlasts every
// loss its blocks do. The domains are picked as a block's shards' are --
// accounts that rest, refuse their credentials or are full take none -- by
// a ranking of the record's own.

// recordState is which profiles the records must outlast: those the
// pool's volumes use, as the journal last said.
type recordState struct {
	mu    sync.Mutex
	kept  bool // a journal keeps records
	names []string
}

// SetRecordProfiles says the journal keeps records, and which profiles'
// blocks they describe: those the pool's volumes use. Writes then need as
// many accounts taking uploads as records go to. Nil names, with kept
// false, say no journal runs: writes need only their own accounts.
func (s *Store) SetRecordProfiles(kept bool, names []string) {
	s.records.mu.Lock()
	defer s.records.mu.Unlock()
	s.records.kept, s.records.names = kept, slices.Clone(names)
}

// recordNeed is how many accounts records go to while a journal keeps
// them, else 0.
func (s *Store) recordNeed() int {
	s.records.mu.Lock()
	kept := s.records.kept
	s.records.mu.Unlock()
	if !kept {
		return 0
	}
	n, _ := s.RecordCopies()
	return n
}

// RecordCopies is how many failure domains each record goes to, and the
// profile whose spread they follow: the one, of those SetRecordProfiles
// named, whose blocks survive losing the most pieces. With none named, one
// copy, spread by account.
func (s *Store) RecordCopies() (int, Profile) {
	s.records.mu.Lock()
	names := slices.Clone(s.records.names)
	s.records.mu.Unlock()
	slices.Sort(names) // ties go to the first by name, the same each time
	best, losses := Profile{SpreadBy: SpreadAccount}, 0
	for _, name := range names {
		p, ok := s.profiles[name]
		if !ok {
			continue
		}
		if l := p.TotalShards() - p.RequiredShards(); l > losses {
			best, losses = p, l
		}
	}
	return losses + 1, best
}

// PutRecord stores data as object id -- a name under the pool's prefix,
// outside its shards' -- whole, in RecordCopies failure domains, an
// account of each. It returns the accounts that took it, and fails unless
// every copy is stored: copies stored stay, and storing the same id again
// replaces them. With too few domains taking uploads it uploads nothing,
// like a block's write (ADR-0065).
func (s *Store) PutRecord(ctx context.Context, id backend.ObjectID, data []byte) ([]string, error) {
	need, prof := s.RecordCopies()
	groups, noSpace, rests := s.candidateGroups(prof, blockstore.Sum([]byte(id)), int64(len(data)), nil)
	if len(groups) < need {
		kind := blockstore.ErrUnavailable
		if noSpace && need-len(groups) > rests {
			kind = blockstore.ErrNoSpace
		}
		return nil, fmt.Errorf("%w: records go to %d accounts, %d can take them%s", kind, need, len(groups), s.restNote())
	}
	assigned, spares := groups[:need], groups[need:]
	var mu sync.Mutex
	nextSpare := func() (domainGroup, bool) {
		mu.Lock()
		defer mu.Unlock()
		if len(spares) == 0 {
			return domainGroup{}, false
		}
		g := spares[0]
		spares = spares[1:]
		return g, true
	}
	stored := make([]string, need)
	errs := make([]error, need)
	var wg sync.WaitGroup
	for i, g := range assigned {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				for _, b := range g.backends {
					err := b.Put(ctx, id, data)
					s.uploaded(b.Name(), err)
					if err == nil {
						stored[i], errs[i] = b.Name(), nil
						return
					}
					if errors.Is(err, backend.ErrCapacity) {
						s.markFull(b.Name())
					}
					errs[i] = fmt.Errorf("%s: %w", b.Name(), err)
					if ctx.Err() != nil {
						return
					}
				}
				var ok bool
				if g, ok = nextSpare(); !ok {
					return
				}
			}
		}()
	}
	wg.Wait()
	var took []string
	for _, name := range stored {
		if name != "" {
			took = append(took, name)
		}
	}
	if len(took) < need {
		return took, fmt.Errorf("record %s: stored %d of %d copies: %w", id, len(took), need, errors.Join(errs...))
	}
	return took, nil
}
