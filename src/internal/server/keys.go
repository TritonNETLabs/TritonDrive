package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// Key slots (ADR-0044). The master keys that seal everything are kept in a
// slot table in the data directory, each slot a copy sealed for one
// unlocker: this node's key file, opened at start, or a recovery key or a
// passphrase, kept by people. The table, less this node's slot, is kept with
// the pool in the clouds too, so a new machine imports the pool with a
// recovery key or a passphrase.

// keysSaved is the setting recording which generation of the slot table the
// pool's copy has: "<pool id> <generation>".
const keysSaved = "keys_saved"

// KeyStatus is what Settings shows of the node's keys.
type KeyStatus struct {
	// Current is the master key new keys are wrapped with; Older are
	// masters still kept for what they wrapped.
	Current string   `json:"current"`
	Older   []string `json:"older"`
	// Legacy is true while a master is a node's key file from before key
	// slots: a recovery key downloaded then opens everything.
	Legacy bool            `json:"legacy"`
	Slots  []keys.SlotInfo `json:"slots"`
	// Saved is false while the pool's copy in the clouds lacks a change;
	// it is retried with every metadata snapshot.
	Saved bool `json:"saved"`
	// Rotation is the last master key rotation since the node started.
	Rotation *KeyRotation `json:"rotation,omitempty"`
}

// NewRecoveryKey is a recovery key just made: Key is shown once, and never
// stored.
type NewRecoveryKey struct {
	Key   string        `json:"key"`
	Slot  keys.SlotInfo `json:"slot"`
	Saved bool          `json:"saved"`
}

func (s *Server) keeper() (*keys.Keeper, error) {
	if s.cfg.Keeper == nil {
		return nil, fmt.Errorf("%w: this node's keys are kept outside TritonDrive", ErrNotFound)
	}
	return s.cfg.Keeper, nil
}

// Keys says what the node's slots hold.
func (s *Server) Keys(ctx context.Context) (KeyStatus, error) {
	k, err := s.keeper()
	if err != nil {
		return KeyStatus{}, err
	}
	st := k.Status()
	out := KeyStatus{Current: st.Current, Older: []string{}, Legacy: len(st.Legacy) > 0, Slots: st.Slots, Rotation: s.Rotation()}
	for _, id := range st.Masters {
		if id != st.Current {
			out.Older = append(out.Older, id)
		}
	}
	out.Saved, err = s.keysSavedWith(ctx, st.Generation)
	return out, err
}

// keysSavedWith says whether the pool's copy of the slot table has
// generation gen; true without a pool.
func (s *Server) keysSavedWith(ctx context.Context, gen uint64) (bool, error) {
	st := s.store.current()
	if st == nil {
		return true, nil
	}
	v, ok, err := s.setting(ctx, keysSaved)
	if err != nil || !ok {
		return false, err
	}
	id, g, _ := strings.Cut(string(v), " ")
	n, _ := strconv.ParseUint(g, 10, 64)
	return id == st.PoolID && n >= gen, nil
}

// saveKeys keeps the slot table, less this node's slot, with the pool.
// Without a pool there is nothing to do.
func (s *Server) saveKeys(ctx context.Context) error {
	k := s.cfg.Keeper
	st := s.store.current()
	if k == nil || st == nil {
		return nil
	}
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	raw, gen := k.Offline()
	if ok, err := s.keysSavedWith(ctx, gen); err != nil || ok {
		return err
	}
	if err := st.WriteKeys(ctx, gen, raw); err != nil {
		return fmt.Errorf("%w: keeping the key slots with the pool: %v", ErrUnavailable, err)
	}
	return s.setSetting(ctx, keysSaved, fmt.Appendf(nil, "%s %d", st.PoolID, gen))
}

// saveKeysLater is saveKeys where a failure is only logged: the next
// metadata snapshot tries again.
func (s *Server) saveKeysLater(ctx context.Context) bool {
	if err := s.saveKeys(ctx); err != nil {
		s.log.Warn("the key slots are not yet kept with the pool; trying again with the next snapshot", "err", err)
		return false
	}
	return true
}

// confirm checks it is an administrator asking, and asks for proof again:
// their password or, with an identity provider, a sign-in there in the last
// few minutes (ErrReauth otherwise). what says what for, in errors.
func (s *Server) confirm(ctx context.Context, token, password, what string) error {
	u, _, authed, err := s.session(ctx, token)
	if err != nil {
		return err
	}
	if !u.Admin {
		return fmt.Errorf("%w: only administrators may %s", ErrDenied, what)
	}
	if s.oidc != nil {
		if authed.IsZero() || s.now().Sub(authed) > freshAuth {
			return fmt.Errorf("%w: sign in with %s again to %s", ErrReauth, s.cfg.OIDC.Name, what)
		}
		return nil
	}
	return s.VerifyPassword(ctx, u.Name, password)
}

func slotLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if len([]rune(label)) > 64 {
		return "", fmt.Errorf("%w: a label of up to 64 characters", ErrInvalid)
	}
	return label, nil
}

// AddRecoveryKey adds a slot for a new recovery key and returns the key,
// to be shown once and kept offline.
func (s *Server) AddRecoveryKey(ctx context.Context, token, password, label string) (NewRecoveryKey, error) {
	k, err := s.keeper()
	if err != nil {
		return NewRecoveryKey{}, err
	}
	if err := s.confirm(ctx, token, password, "add a recovery key"); err != nil {
		return NewRecoveryKey{}, err
	}
	if label, err = slotLabel(label); err != nil {
		return NewRecoveryKey{}, err
	}
	text, slot, err := k.AddRecovery(label)
	if err != nil {
		return NewRecoveryKey{}, err
	}
	s.log.Info("recovery key added", "slot", slot.ID)
	s.privateChanged(ctx) // it opens private volumes too (ADR-0045)
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "key.recovery.add", Text: "Added a recovery key" + labelText(label) + "."})
	return NewRecoveryKey{Key: text, Slot: slot, Saved: s.saveKeysLater(ctx)}, nil
}

// labelText says a key slot's label, if it has one.
func labelText(label string) string {
	if label == "" {
		return ""
	}
	return ", " + label
}

// AddPassphrase adds a slot for a passphrase.
func (s *Server) AddPassphrase(ctx context.Context, token, password, label, passphrase string) (keys.SlotInfo, error) {
	k, err := s.keeper()
	if err != nil {
		return keys.SlotInfo{}, err
	}
	if err := s.confirm(ctx, token, password, "add a passphrase"); err != nil {
		return keys.SlotInfo{}, err
	}
	if label, err = slotLabel(label); err != nil {
		return keys.SlotInfo{}, err
	}
	if len([]rune(passphrase)) < keys.MinPassphrase {
		return keys.SlotInfo{}, fmt.Errorf("%w: a passphrase needs %d characters or more", ErrInvalid, keys.MinPassphrase)
	}
	slot, err := k.AddPassphrase(label, passphrase)
	if err != nil {
		return keys.SlotInfo{}, err
	}
	s.log.Info("passphrase added", "slot", slot.ID)
	s.privateChanged(ctx) // it opens private volumes too (ADR-0045)
	s.saveKeysLater(ctx)
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "key.passphrase.add", Text: "Added a passphrase" + labelText(label) + "."})
	return slot, nil
}

// RemoveKeySlot removes a recovery key or a passphrase. This node's slot,
// and the last recovery key or passphrase, stay.
func (s *Server) RemoveKeySlot(ctx context.Context, token, password, id string) error {
	k, err := s.keeper()
	if err != nil {
		return err
	}
	if err := s.confirm(ctx, token, password, "remove a recovery key or passphrase"); err != nil {
		return err
	}
	what := "key slot " + id
	for _, h := range k.Holders() {
		if h.Slot.ID == id {
			what = "a " + h.Slot.Kind + labelText(h.Slot.Label)
		}
	}
	switch err := k.Remove(id); {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: no key slot %s", ErrNotFound, id)
	case errors.Is(err, keys.ErrSlotRule):
		return fmt.Errorf("%w: %v", ErrConflict, err)
	case err != nil:
		return err
	}
	s.log.Info("key slot removed", "slot", id)
	s.privateChanged(ctx)
	s.saveKeysLater(ctx)
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "key.remove", Text: "Removed " + what + "."})
	return nil
}

// poolKeys says what importing the pool behind v needs, for ScanPools:
// "held" when this node holds its master keys, "slots" when a recovery key
// or passphrase is needed, with the kinds there are, "legacy" for a pool
// from before key slots, and "" when its slots could not be read.
func (s *Server) poolKeys(ctx context.Context, v *pool.Vault) (string, []string) {
	_, raw, err := v.ReadKeys(ctx)
	switch {
	case errors.Is(err, pool.ErrNoKeys):
		return "legacy", nil
	case err != nil:
		return "", nil
	}
	if k := s.cfg.Keeper; k != nil {
		if _, ok, err := k.Held(raw); ok && err == nil {
			return "held", nil
		}
	}
	t, err := keys.ParseTable(raw)
	if err != nil {
		return "", nil
	}
	var kinds []string
	for _, slot := range t.Slots {
		if slot.Kind != keys.SlotNode && !slices.Contains(kinds, slot.Kind) {
			kinds = append(kinds, slot.Kind)
		}
	}
	return "slots", kinds
}

// unlockPool opens the master keys of the pool behind v for an import, and
// holds them in the ring: with secret -- a recovery key, a passphrase, or
// for a pool from before key slots the key file of then -- or, when this
// node holds them already, without. Nil without a keeper, and for a pool
// from before key slots imported without a secret: this node may have
// been started with its key.
func (s *Server) unlockPool(ctx context.Context, v *pool.Vault, secret string) (*keys.Unlocked, error) {
	k := s.cfg.Keeper
	if k == nil {
		return nil, nil
	}
	secret = strings.TrimSpace(secret)
	_, raw, err := v.ReadKeys(ctx)
	switch {
	case errors.Is(err, pool.ErrNoKeys):
		raw = nil
		if secret == "" {
			return nil, nil
		}
	case err != nil:
		return nil, fmt.Errorf("%w: the pool's key slots: %v", ErrUnavailable, err)
	}
	if raw != nil {
		u, ok, err := k.Held(raw)
		if errors.Is(err, keys.ErrTampered) {
			return nil, fmt.Errorf("%w: %v", ErrDenied, err)
		}
		if ok {
			return u, nil
		}
		if secret == "" {
			return nil, fmt.Errorf("%w: give the pool's recovery key or one of its passphrases", ErrDenied)
		}
	}
	u, err := keys.Unlock(raw, secret)
	switch {
	case errors.Is(err, keys.ErrRecoveryKey):
		return nil, fmt.Errorf("%w: that is not a recovery key, or it is mistyped", ErrDenied)
	case errors.Is(err, keys.ErrTampered):
		return nil, fmt.Errorf("%w: %v", ErrDenied, err)
	case err != nil:
		return nil, fmt.Errorf("%w: that recovery key or passphrase opens none of the pool's key slots", ErrDenied)
	}
	if err := k.Hold(u); err != nil {
		return nil, err
	}
	return u, nil
}
