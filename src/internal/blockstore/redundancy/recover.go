package redundancy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// RecoverReport summarises RecoverPlacements.
type RecoverReport struct {
	Objects       int // shard objects listed
	Blocks        int // distinct blocks found
	Known         int // already had a placement record; left alone
	Rebuilt       int // placement records rebuilt from the providers
	DamagedShards int // shards found missing or wrong, queued for repair
	Unrecoverable []blockstore.BlockID

	// Unlisted names backends that could not be listed. Their shards were
	// not seen: blocks rebuilt without them record those shards as missing
	// (repair replaces them, the sweeper later removes the originals), and
	// a block whose surviving shards are all there shows as unrecoverable
	// until a later run can see them.
	Unlisted []string
}

type foundShard struct {
	name    shardName
	backend backend.Backend
	obj     backend.ObjectID
}

// maxCombinations bounds the search for k intact shards among candidates
// whose checksums are unknown.
const maxCombinations = 5000

// RecoverPlacements rebuilds placement records from the providers alone. It
// lists every backend's shard prefix and, for each block with no placement
// record, reconstructs the block from the self-describing shard names,
// verifies it against its id, and re-encodes it to learn exactly which stored
// shards are intact. Damaged or missing shards are recorded as missing and
// queued for repair.
//
// Run after restoring a metadata snapshot, it picks up blocks written since
// the snapshot; run on an empty placement database, it recovers the whole
// pool at the cost of downloading it. Blocks that already have a record are
// never changed.
func (s *Store) RecoverPlacements(ctx context.Context) (RecoverReport, error) {
	var rep RecoverReport
	found := map[blockstore.BlockID][]foundShard{}
	for _, b := range s.backends {
		err := b.List(ctx, ShardPrefix(s.poolID), func(info backend.ObjectInfo) error {
			n, ok := parseShardName(s.poolID, info.ID)
			if !ok {
				return nil
			}
			rep.Objects++
			found[n.Block] = append(found[n.Block], foundShard{name: n, backend: b, obj: info.ID})
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			rep.Unlisted = append(rep.Unlisted, b.Name())
		}
	}
	if len(rep.Unlisted) == len(s.backends) {
		return rep, fmt.Errorf("redundancy: recover: no backend could be listed (%v)", rep.Unlisted)
	}
	ids := make([]blockstore.BlockID, 0, len(found))
	for id := range found {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return bytes.Compare(ids[i][:], ids[j][:]) < 0 })
	rep.Blocks = len(ids)

	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		known, damaged, err := s.recoverBlock(ctx, id, found[id])
		switch {
		case err != nil:
			rep.Unrecoverable = append(rep.Unrecoverable, id)
		case known:
			rep.Known++
		default:
			rep.Rebuilt++
			rep.DamagedShards += damaged
		}
	}
	return rep, nil
}

func (s *Store) recoverBlock(ctx context.Context, id blockstore.BlockID, shards []foundShard) (known bool, damaged int, err error) {
	unlock := s.locks.Lock(id)
	defer unlock()
	if _, err := s.placements.Get(ctx, id); err == nil {
		return true, 0, nil
	} else if !errors.Is(err, blockstore.ErrNotFound) {
		return false, 0, err
	}

	// Choose the encoding generation with the most distinct shards; ties go
	// to the newest. Any complete generation decodes to the same block.
	byGen := map[int]map[int][]foundShard{}
	for _, f := range shards {
		if byGen[f.name.Gen] == nil {
			byGen[f.name.Gen] = map[int][]foundShard{}
		}
		byGen[f.name.Gen][f.name.Index] = append(byGen[f.name.Gen][f.name.Index], f)
	}
	gen := -1
	for g, idx := range byGen {
		if gen < 0 || len(idx) > len(byGen[gen]) || (len(idx) == len(byGen[gen]) && g > gen) {
			gen = g
		}
	}
	byIndex := byGen[gen]
	var tmpl shardName
	for _, fs := range byIndex {
		tmpl = fs[0].name
		break
	}
	n := tmpl.K + tmpl.M
	cd, err := codecFor(tmpl.Scheme, tmpl.K, tmpl.M)
	if err != nil {
		return false, 0, err
	}

	// Download one copy of each index found.
	data := make([][]byte, n)
	from := make([]foundShard, n)
	for idx, fs := range byIndex {
		if fs[0].name.K != tmpl.K || fs[0].name.M != tmpl.M || fs[0].name.Size != tmpl.Size || fs[0].name.Scheme != tmpl.Scheme {
			continue // inconsistent names: not trustworthy
		}
		for _, f := range fs {
			b, err := f.backend.Get(ctx, f.obj, 0, -1)
			if err == nil {
				data[idx], from[idx] = b, f
				break
			}
		}
	}
	var avail []int
	for i := range data {
		if data[i] != nil {
			avail = append(avail, i)
		}
	}
	if len(avail) < tmpl.K {
		return false, 0, fmt.Errorf("%w: %d of %d needed shards found", blockstore.ErrCorrupt, len(avail), tmpl.K)
	}

	block, err := findBlock(cd, id, data, avail, tmpl.K, tmpl.Size)
	if err != nil {
		return false, 0, err
	}
	expected, err := cd.encode(block)
	if err != nil {
		return false, 0, err
	}

	profName := fmt.Sprintf("recovered-%s-%d-%d", tmpl.Scheme, tmpl.K, tmpl.M)
	for _, p := range s.profiles {
		if p.Scheme == tmpl.Scheme && p.RequiredShards() == tmpl.K && p.TotalShards() == n {
			profName = p.Name
			break
		}
	}
	p := Placement{
		ID: id, Size: tmpl.Size, Profile: profName, Scheme: tmpl.Scheme,
		DataShards: tmpl.K, ParityShards: tmpl.M, ShardSize: int64(len(expected[0])),
		Generation: gen, CreatedAt: s.now().UTC(),
	}
	for i := 0; i < n; i++ {
		loc := ShardLocation{Index: i, ObjectID: s.objectName(nameOf(p, i)), Checksum: sha256.Sum256(expected[i])}
		if data[i] != nil && bytes.Equal(data[i], expected[i]) {
			loc.BackendName = from[i].backend.Name()
		} else {
			loc.Missing = true
			damaged++
		}
		p.Shards = append(p.Shards, loc)
	}
	if err := s.placements.Put(ctx, p); err != nil {
		return false, 0, err
	}
	for _, l := range p.Shards {
		if !l.Missing {
			s.addUsed(l.BackendName, p.ShardSize)
		}
	}
	if damaged > 0 {
		s.enqueueRepair(id)
	}
	return false, damaged, nil
}

// findBlock reconstructs the block from some k of the available shards and
// returns it once it hashes to id. Without recorded checksums a corrupt shard
// can only be found by trying combinations; data shards are tried first.
func findBlock(cd codec, id blockstore.BlockID, data [][]byte, avail []int, k int, size int64) ([]byte, error) {
	tries := 0
	var try func(start int, chosen []int) []byte
	try = func(start int, chosen []int) []byte {
		if len(chosen) == k {
			tries++
			work := make([][]byte, len(data))
			for _, i := range chosen {
				if int64(len(data[i])) != int64(len(data[chosen[0]])) {
					return nil
				}
				work[i] = data[i]
			}
			if cd.reconstruct(work) != nil {
				return nil
			}
			block, err := cd.join(work, size)
			if err != nil || blockstore.Sum(block) != id {
				return nil
			}
			return block
		}
		for i := start; i < len(avail) && tries < maxCombinations; i++ {
			if b := try(i+1, append(chosen, avail[i])); b != nil {
				return b
			}
		}
		return nil
	}
	if b := try(0, nil); b != nil {
		return b, nil
	}
	return nil, fmt.Errorf("%w: no combination of the shards found rebuilds the block", blockstore.ErrCorrupt)
}
