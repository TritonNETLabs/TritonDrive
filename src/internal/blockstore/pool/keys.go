package pool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// ErrNoKeys means no backend holds the pool's key slots: a pool from before
// them (ADR-0044).
var ErrNoKeys = errors.New("pool: no key slots found")

// keysObject holds the pool's key slot table, which the control plane keeps
// with the pool so a new machine can open it with a recovery key or a
// passphrase (ADR-0044). Opaque here: sealed slots and public keys only.
func keysObject(poolID string) backend.ObjectID {
	return backend.ObjectID(redundancy.PoolPrefix(poolID) + "keys")
}

type keysCopy struct {
	Format     int    `json:"format"`
	PoolID     string `json:"pool_id"`
	Generation uint64 `json:"generation"`
	Keys       []byte `json:"keys"`
	Checksum   string `json:"checksum"`
}

func (k keysCopy) sum() string {
	k.Checksum = ""
	raw, _ := json.Marshal(k)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

// WriteKeys writes the key slot table, generation gen, to every backend. It
// fails unless a majority accepted it.
func (v *Vault) WriteKeys(ctx context.Context, gen uint64, raw []byte) error {
	k := keysCopy{Format: FormatVersion, PoolID: v.poolID, Generation: gen, Keys: raw}
	k.Checksum = k.sum()
	data, _ := json.MarshalIndent(k, "", "  ")
	ok, err := v.putAll(ctx, keysObject(v.poolID), data)
	if ok < v.quorum() {
		return fmt.Errorf("pool: key slots generation %d reached %d of %d backends, need %d: %w",
			gen, ok, len(v.backends), v.quorum(), err)
	}
	return nil
}

// ReadKeys returns the newest valid key slot table on any backend, with its
// generation. Copies missing, unreadable or failing their checksum are
// skipped; with none found the error wraps ErrNoKeys -- unless a backend
// could not be read, which might have held one.
func (v *Vault) ReadKeys(ctx context.Context) (gen uint64, raw []byte, err error) {
	var best keysCopy
	found := false
	var errs []error
	for _, b := range v.backends {
		data, err := b.Get(ctx, keysObject(v.poolID), 0, -1)
		if err != nil {
			if !errors.Is(err, backend.ErrNotFound) {
				errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			}
			continue
		}
		var k keysCopy
		switch err := json.Unmarshal(data, &k); {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: key slots: %w", b.Name(), err))
			continue
		case k.Checksum != k.sum():
			errs = append(errs, fmt.Errorf("%s: key slots: checksum mismatch", b.Name()))
			continue
		case k.PoolID != v.poolID || k.Format < 1 || k.Format > FormatVersion:
			errs = append(errs, fmt.Errorf("%s: key slots of pool %q, format %d", b.Name(), k.PoolID, k.Format))
			continue
		}
		if !found || k.Generation > best.Generation {
			best, found = k, true
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if !found {
		if len(errs) > 0 {
			return 0, nil, fmt.Errorf("pool %s: key slots: %w", v.poolID, errors.Join(errs...))
		}
		return 0, nil, fmt.Errorf("%w: pool %s", ErrNoKeys, v.poolID)
	}
	return best.Generation, best.Keys, nil
}
