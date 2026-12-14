package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// The journal (ADR-0066): the changes to the pool's records made since a
// snapshot, as they are made, in numbered batches:
//
//	j/<epoch>/<seq>    one batch, sealed, whole on several accounts
//
// An epoch begins each time a node starts keeping a journal. A snapshot
// taken in it names the epoch and the first batch made after its copies
// (JournalRef), in a part of its own: older builds, which know nothing of
// the journal, restore the snapshot alone. Applied in order from there, up
// to the first one missing,
// the batches bring the snapshot's records up to the last change they
// hold. Batches older than the newest snapshot's, and every other epoch's,
// are deleted once that snapshot is in the pool.

// JournalRef is where a snapshot's changes since continue: the batches of
// Epoch from From on.
type JournalRef struct {
	Epoch string `json:"epoch"`
	From  uint64 `json:"from"`
}

// NewEpoch returns a fresh epoch name.
func NewEpoch() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func validEpoch(e string) bool {
	if len(e) != 16 {
		return false
	}
	_, err := hex.DecodeString(e)
	return err == nil
}

func journalPrefix(poolID string) string { return redundancy.PoolPrefix(poolID) + "j/" }

// JournalObject names batch seq of epoch in pool poolID.
func JournalObject(poolID, epoch string, seq uint64) backend.ObjectID {
	return backend.ObjectID(fmt.Sprintf("%s%s/%016x", journalPrefix(poolID), epoch, seq))
}

// parseJournal reads an object name under the pool's journal prefix.
func parseJournal(poolID string, id backend.ObjectID) (epoch string, seq uint64, ok bool) {
	rest, found := strings.CutPrefix(string(id), journalPrefix(poolID))
	if !found {
		return "", 0, false
	}
	epoch, num, found := strings.Cut(rest, "/")
	if !found || !validEpoch(epoch) || len(num) != 16 {
		return "", 0, false
	}
	seq, err := strconv.ParseUint(num, 16, 64)
	if err != nil {
		return "", 0, false
	}
	return epoch, seq, true
}

// JournalCopies are the batches of one epoch the backends hold: each
// batch's number, with the backends holding it.
type JournalCopies map[uint64][]backend.Backend

// ListJournal finds the batches of epoch on every backend. A backend that
// cannot be listed is skipped; only if none can is it an error.
func (v *Vault) ListJournal(ctx context.Context, epoch string) (JournalCopies, error) {
	out := JournalCopies{}
	var errs []error
	listed := 0
	for _, b := range v.backends {
		err := b.List(ctx, journalPrefix(v.poolID)+epoch+"/", func(info backend.ObjectInfo) error {
			if e, seq, ok := parseJournal(v.poolID, info.ID); ok && e == epoch {
				out[seq] = append(out[seq], b)
			}
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			continue
		}
		listed++
	}
	if listed == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("pool: list journal: %w", errors.Join(errs...))
	}
	return out, nil
}

// ReadJournal fetches batch seq of epoch from the backends holding it,
// one after another, until accept takes a copy: accept opens and checks
// it. It fails if none is accepted.
func (v *Vault) ReadJournal(ctx context.Context, epoch string, seq uint64, holders []backend.Backend, accept func([]byte) error) error {
	id := JournalObject(v.poolID, epoch, seq)
	var errs []error
	for _, b := range holders {
		data, err := b.Get(ctx, id, 0, -1)
		if err == nil {
			if err = accept(data); err == nil {
				return nil
			}
		}
		errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
		if ctx.Err() != nil {
			break
		}
	}
	if len(errs) == 0 {
		errs = append(errs, errors.New("no copy found"))
	}
	return fmt.Errorf("pool: journal batch %d: %w", seq, errors.Join(errs...))
}

// PruneJournal deletes from every backend the batches keep does not want,
// best effort: it returns how many it deleted and the first errors.
func (v *Vault) PruneJournal(ctx context.Context, keep func(epoch string, seq uint64) bool) (int, error) {
	deleted := 0
	var errs []error
	for _, b := range v.backends {
		var drop []backend.ObjectID
		err := b.List(ctx, journalPrefix(v.poolID), func(info backend.ObjectInfo) error {
			epoch, seq, ok := parseJournal(v.poolID, info.ID)
			if !ok || !keep(epoch, seq) {
				drop = append(drop, info.ID)
			}
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			continue
		}
		sort.Slice(drop, func(i, j int) bool { return drop[i] < drop[j] })
		for _, id := range drop {
			if err := b.Delete(ctx, id); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
				break
			}
			deleted++
		}
	}
	return deleted, errors.Join(errs...)
}
