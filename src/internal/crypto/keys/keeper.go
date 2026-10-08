package keys

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The files a node keeps its keys in, in its data directory.
const (
	// TableFile is the node's key slot table.
	TableFile = "keyslots.json"
	// NodeKeyFile is this node's key file when TD_KEK names none: the
	// private key of its node slot. Before key slots it was the KEK itself.
	NodeKeyFile = "kek.key"
)

// MinPassphrase is the shortest passphrase a slot takes.
const MinPassphrase = 12

// ErrSlotRule means a slot change would leave the node unable to start or
// the pool unable to be recovered: removing this node's slot, or the last
// recovery key or passphrase.
var ErrSlotRule = errors.New("keys: that would leave no way in")

// KeeperOptions configure OpenKeeper.
type KeeperOptions struct {
	// Dir is the data directory: the slot table, and this node's key file
	// when KeyURI is empty.
	Dir string
	// KeyURI names this node's key, local:///path or env://VARIABLE, as
	// TD_KEK does; empty means NodeKeyFile in Dir, made on first start.
	KeyURI string
	Now    func() time.Time
	Logger *slog.Logger
}

// Keeper keeps a node's key slots (ADR-0044): the slot table in its data
// directory, and the master keys opened from it, held in a Ring for Layer
// 2. At the Automatic security level this node's key file opens them at
// start; at the others the node starts locked, and a sign-in, a Tang
// server or a recovery key unlocks it (ADR-0049). Safe for concurrent use.
type Keeper struct {
	mu      sync.Mutex
	path    string
	keyPath string
	// own is true when the keeper makes this node's key file, keyPath;
	// false when TD_KEK names the key, which then stays.
	own     bool
	table   *Table
	masters Masters // nil while locked
	ring    *Ring
	now     func() time.Time
	log     *slog.Logger
}

// SlotInfo describes a slot, without its keys.
type SlotInfo struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"`
	Label   string    `json:"label,omitempty"`
	Created time.Time `json:"created"`
}

// KeeperStatus is what the node's slots hold.
type KeeperStatus struct {
	Generation uint64     `json:"generation"`
	Current    string     `json:"current"`
	Masters    []string   `json:"masters"`
	Legacy     []string   `json:"legacy,omitempty"`
	Slots      []SlotInfo `json:"slots"`
	// Level is the security level, "" before one was chosen; Also, who
	// else may unlock the node. Locked is true until it is unlocked.
	Level  string   `json:"level"`
	Also   []string `json:"also,omitempty"`
	Locked bool     `json:"locked"`
}

// OpenKeeper opens a node's key slots. This node's key -- its key file,
// or the key TD_KEK names -- opens them at once; at a security level above
// Automatic there is none, and the keeper starts locked (ADR-0049). On the
// first start with key slots it makes them: the key file the node had
// becomes the master key, unchanged, so everything already sealed still
// opens; with no key file, a fresh master key is made. Either way the node
// slot gets a new key file of its own -- unless TD_KEK names the key,
// which then stays.
func OpenKeeper(o KeeperOptions) (*Keeper, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	k := &Keeper{path: filepath.Join(o.Dir, TableFile), keyPath: filepath.Join(o.Dir, NodeKeyFile), own: o.KeyURI == "",
		now: o.Now, log: o.Logger}
	var key []byte
	var id string
	var err error
	if k.own {
		key, err = readKeyFile(k.keyPath)
	} else {
		key, id, err = ReadKey(o.KeyURI)
	}
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(k.path)
	switch {
	case err == nil:
		if err := k.open(raw, key); err != nil {
			return nil, err
		}
	case errors.Is(err, fs.ErrNotExist):
		if err := k.create(key, id); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	if k.masters == nil {
		if k.ring, err = NewRing(lockedKEK{}); err != nil {
			return nil, err
		}
		return k, nil
	}
	if k.ring, err = k.masters.Ring(k.table.Current); err != nil {
		return nil, err
	}
	return k, nil
}

func (k *Keeper) open(raw, key []byte) error {
	t, err := ParseTable(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", k.path, err)
	}
	k.table = t
	node := slices.ContainsFunc(t.Slots, func(s Slot) bool { return s.Kind == SlotNode })
	var m Masters
	err = ErrNoSlot
	if key != nil && node {
		m, _, err = t.Open(key)
	}
	if err != nil && k.own && node {
		// A first start stopped between writing the table and putting the
		// new key file in place.
		if next, nerr := readKeyFile(k.keyPath + ".new"); nerr == nil && next != nil {
			if m2, _, oerr := t.Open(next); oerr == nil {
				if err := os.Rename(k.keyPath+".new", k.keyPath); err != nil {
					return err
				}
				m, err = m2, nil
			}
		}
	}
	switch {
	case err == nil:
		if err := t.VerifyLocal(m); err != nil {
			return fmt.Errorf("%s: %w", k.path, err)
		}
		k.masters = m
	case !node:
		// Locked by its level: the server says what unlocks it.
	case key == nil:
		k.log.Warn("TritonDrive is locked: this node's key file is missing. A recovery key or passphrase unlocks it, or restore the file",
			"file", k.keyPath)
	default:
		return fmt.Errorf("keys: this node's key opens no slot in %s: %w", k.path, err)
	}
	return nil
}

func (k *Keeper) create(key []byte, id string) error {
	var m Masters
	if key != nil {
		// The KEK until now stays the master key.
		if id == "" {
			id = Fingerprint(key)
		}
		m = Masters{id: key}
	} else {
		master := GenerateKey()
		id = Fingerprint(master)
		m = Masters{id: master}
	}
	t, err := NewTable(m, id)
	if err != nil {
		return err
	}
	node := key
	if k.own {
		node = GenerateKey()
	}
	if key != nil {
		t.Legacy = []string{id}
	}
	pub, err := PublicKey(node)
	if err != nil {
		return err
	}
	if _, err := t.AddSlot(SlotNode, "", pub, nil, m, k.now()); err != nil {
		return err
	}
	t.Generation = 1
	if err := t.Sign(m); err != nil {
		return err
	}
	// The new key file is written first and moved in place last, so a
	// start stopped between leaves one that open finds.
	if k.own {
		if err := writeFileSync(k.keyPath+".new", []byte(hex.EncodeToString(node)+"\n")); err != nil {
			return err
		}
	}
	if err := writeFileSync(k.path, t.Marshal()); err != nil {
		return err
	}
	if k.own {
		if err := os.Rename(k.keyPath+".new", k.keyPath); err != nil {
			return err
		}
		syncDir(filepath.Dir(k.keyPath))
	}
	switch {
	case key != nil && k.own:
		k.log.Info("key slots made: the key file became the master key, kept in key slots; the node has a new key file", "slots", k.path)
	case key != nil:
		k.log.Info("key slots made: the key TD_KEK names became the master key, and opens this node's slot", "slots", k.path)
	default:
		k.log.Warn("created a new master key; add a recovery key in Settings and keep it safe", "slots", k.path)
	}
	k.table, k.masters = t, m
	return nil
}

// Ring returns the ring of master keys, for Layer 2. Imports and rotations
// change it in place.
func (k *Keeper) Ring() *Ring { return k.ring }

// Status says what the slots hold.
func (k *Keeper) Status() KeeperStatus {
	k.mu.Lock()
	defer k.mu.Unlock()
	st := KeeperStatus{Generation: k.table.Generation, Current: k.table.Current, Masters: slices.Clone(k.table.Masters),
		Legacy: slices.Clone(k.table.Legacy), Slots: []SlotInfo{}, Level: k.table.Level, Also: slices.Clone(k.table.Also),
		Locked: k.masters == nil}
	for _, s := range k.table.Slots {
		st.Slots = append(st.Slots, info(s))
	}
	return st
}

func info(s Slot) SlotInfo {
	return SlotInfo{ID: s.ID, Kind: s.Kind, Label: s.Label, Created: s.Created}
}

// Offline returns the table to keep with the pool in the clouds -- without
// this node's slot -- and its generation.
func (k *Keeper) Offline() (raw []byte, gen uint64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.table.Offline().Marshal(), k.table.Generation
}

// AddRecovery adds a slot for a fresh recovery key and returns its text,
// which is never stored.
func (k *Keeper) AddRecovery(label string) (string, SlotInfo, error) {
	key, text := NewRecoveryKey()
	defer clear(key)
	pub, err := PublicKey(key)
	if err != nil {
		return "", SlotInfo{}, err
	}
	s, err := k.add(SlotRecovery, label, pub, nil)
	return text, s, err
}

// AddPassphrase adds a slot for a passphrase.
func (k *Keeper) AddPassphrase(label, pass string) (SlotInfo, error) {
	if len([]rune(pass)) < MinPassphrase {
		return SlotInfo{}, fmt.Errorf("keys: a passphrase needs %d characters or more", MinPassphrase)
	}
	kdf := NewPassphraseKDF()
	pub, err := PublicKey(PassphraseKey(pass, *kdf))
	if err != nil {
		return SlotInfo{}, err
	}
	return k.add(SlotPassphrase, label, pub, kdf)
}

func (k *Keeper) add(kind, label string, pub []byte, kdf *KDF) (SlotInfo, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters == nil {
		return SlotInfo{}, ErrLocked
	}
	t := k.table.Clone()
	s, err := t.AddSlot(kind, label, pub, kdf, k.masters, k.now())
	if err != nil {
		return SlotInfo{}, err
	}
	if err := k.save(t, k.masters); err != nil {
		return SlotInfo{}, err
	}
	return info(s), nil
}

// Remove removes a recovery key or passphrase slot. The local slots follow
// the security level instead (SetWays), and the last recovery key or
// passphrase stays -- the last two at LevelRecovery.
func (k *Keeper) Remove(id string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters == nil {
		return ErrLocked
	}
	s, ok := k.table.Slot(id)
	if !ok {
		return fmt.Errorf("keys: no slot %s: %w", id, fs.ErrNotExist)
	}
	if s.Kind == SlotNode {
		return fmt.Errorf("%w: this node's slot opens its keys at start", ErrSlotRule)
	}
	if LocalKind(s.Kind) {
		return RuleError{"it follows the security level: change the level, or the account, instead"}
	}
	t := k.table.Clone()
	t.Slots = slices.DeleteFunc(t.Slots, func(s Slot) bool { return s.ID == id })
	if !slices.ContainsFunc(t.Slots, func(s Slot) bool { return !LocalKind(s.Kind) }) {
		return fmt.Errorf("%w: add another recovery key or passphrase before removing the last", ErrSlotRule)
	}
	if err := checkWays(t); err != nil {
		return err
	}
	return k.save(t, k.masters)
}

// save writes t, a changed copy of the table holding m, as the next
// generation after both, signed, and makes it the table.
func (k *Keeper) save(t *Table, m Masters) error {
	t.Generation = max(t.Generation, k.table.Generation) + 1
	if err := t.Sign(m); err != nil {
		return err
	}
	if err := writeFileSync(k.path, t.Marshal()); err != nil {
		return err
	}
	k.table = t
	return nil
}

// Unlocked is a pool's master keys, opened from its slot table in the
// clouds -- or given whole, for a pool from before key slots -- for a node
// to import the pool with.
type Unlocked struct {
	Masters    Masters
	Current    string
	Legacy     []string
	Slots      []Slot // the pool's recovery key and passphrase slots
	Generation uint64
}

// Unlock opens a pool's slot table, raw (nil for a pool from before key
// slots), with secret: a recovery key, a passphrase, or a key file from
// before key slots.
func Unlock(raw []byte, secret string) (*Unlocked, error) {
	if raw == nil {
		key, err := decodeKey([]byte(secret))
		if err != nil {
			return nil, fmt.Errorf("%w: this pool is from before key slots: give the recovery key downloaded then", ErrNoSlot)
		}
		id := Fingerprint(key)
		return &Unlocked{Masters: Masters{id: key}, Current: id, Legacy: []string{id}}, nil
	}
	t, err := ParseTable(raw)
	if err != nil {
		return nil, err
	}
	var m Masters
	switch key, rerr := ParseRecoveryKey(secret); {
	case rerr == nil:
		m, _, err = t.Open(key)
	case strings.HasPrefix(strings.ToUpper(strings.TrimSpace(secret)), recoveryPrefix):
		return nil, rerr
	case decodeKeyOK(secret):
		// A key file from before key slots: the master itself, if it is
		// the only one.
		key, _ := decodeKey([]byte(secret))
		id := Fingerprint(key)
		if len(t.Masters) != 1 || t.Masters[0] != id {
			return nil, fmt.Errorf("%w: that key is not this pool's master key", ErrNoSlot)
		}
		m, err = Masters{id: key}, nil
	default:
		m, _, err = t.OpenPassphrase(secret)
	}
	if err != nil {
		return nil, err
	}
	return unlocked(t, m)
}

// unlocked is t's masters, m, and its recovery key and passphrase slots,
// once t's MAC shows they are the ones its master key vouched for. Local
// slots are never taken from a pool's copy: its MAC does not cover them.
func unlocked(t *Table, m Masters) (*Unlocked, error) {
	if err := t.Verify(m); err != nil {
		return nil, err
	}
	u := &Unlocked{Masters: m, Current: t.Current, Legacy: t.Legacy, Generation: t.Generation}
	for _, s := range t.Slots {
		if !LocalKind(s.Kind) {
			u.Slots = append(u.Slots, s)
		}
	}
	return u, nil
}

// Held opens a pool's slot table, raw, with the masters this node already
// holds -- if it holds every one the table names -- so the pool's recovery
// keys and passphrases can be adopted without one. ok is false when the
// node lacks a master.
func (k *Keeper) Held(raw []byte) (u *Unlocked, ok bool, err error) {
	t, err := ParseTable(raw)
	if err != nil {
		return nil, false, err
	}
	k.mu.Lock()
	m := Masters{}
	for _, id := range t.Masters {
		key, held := k.masters[id]
		if !held {
			k.mu.Unlock()
			return nil, false, nil
		}
		m[id] = key
	}
	k.mu.Unlock()
	u, err = unlocked(t, m)
	return u, err == nil, err
}

func decodeKeyOK(s string) bool {
	_, err := decodeKey([]byte(s))
	return err == nil
}

// Hold puts u's masters in the ring to unwrap with, before the import that
// needs them; nothing is saved.
func (k *Keeper) Hold(u *Unlocked) error {
	for _, id := range u.Masters.IDs() {
		w, err := NewLocal(id, u.Masters[id])
		if err != nil {
			return err
		}
		if err := k.ring.Add(w); err != nil {
			return err
		}
	}
	return nil
}

// Adopt makes an imported pool's master keys this node's: they join the
// node's own, the pool's current master wraps from now on, and the pool's
// recovery keys and passphrases become slots here too.
func (k *Keeper) Adopt(u *Unlocked) error {
	if k.Locked() {
		return ErrLocked
	}
	if err := k.Hold(u); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	m := Masters{}
	for id, key := range k.masters {
		m[id] = key
	}
	for id, key := range u.Masters {
		m[id] = key
	}
	t := k.table.Clone()
	for _, s := range u.Slots {
		if !slices.ContainsFunc(t.Slots, func(o Slot) bool { return string(o.Public) == string(s.Public) }) {
			t.Slots = append(t.Slots, s)
		}
	}
	for _, id := range u.Legacy {
		if !slices.Contains(t.Legacy, id) {
			t.Legacy = append(t.Legacy, id)
		}
	}
	slices.Sort(t.Legacy)
	if err := t.Reseal(m, u.Current); err != nil {
		return err
	}
	t.Generation = u.Generation
	if err := k.save(t, m); err != nil {
		return err
	}
	k.masters = m
	return k.ring.SetCurrent(u.Current)
}

// Rotation (ADR-0044): AddMaster puts a fresh master key in every slot,
// SetCurrent makes it the one that wraps, and, once everything the others
// wrapped is wrapped by it, Retire takes the others out of the slots.

// AddMaster makes a fresh master key and seals it into every slot beside
// the others, and returns its id. The current one stays current.
func (k *Keeper) AddMaster() (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters == nil {
		return "", ErrLocked
	}
	key := GenerateKey()
	id := Fingerprint(key)
	m := k.mastersWith(id, key)
	t := k.table.Clone()
	if err := t.Reseal(m, t.Current); err != nil {
		return "", err
	}
	w, err := NewLocal(id, key)
	if err != nil {
		return "", err
	}
	if err := k.save(t, m); err != nil {
		return "", err
	}
	k.masters = m
	return id, k.ring.Add(w)
}

func (k *Keeper) mastersWith(id string, key []byte) Masters {
	m := Masters{id: key}
	for i, key := range k.masters {
		m[i] = key
	}
	return m
}

// SetCurrent makes master key id the one new keys are wrapped by, in the
// slots and in the ring.
func (k *Keeper) SetCurrent(id string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters == nil {
		return ErrLocked
	}
	if _, ok := k.masters[id]; !ok {
		return fmt.Errorf("%w: %s", ErrUnknownKEK, id)
	}
	if k.table.Current != id {
		t := k.table.Clone()
		if err := t.Reseal(k.masters, id); err != nil {
			return err
		}
		if err := k.save(t, k.masters); err != nil {
			return err
		}
	}
	return k.ring.SetCurrent(id)
}

// Retire takes every master key but the current one out of the slots, and
// returns their ids. Everything they wrapped must be wrapped by the current
// one first. The ring keeps them until the node restarts, for files open
// meanwhile.
func (k *Keeper) Retire() ([]string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters == nil {
		return nil, ErrLocked
	}
	cur := k.table.Current
	var gone []string
	for _, id := range k.table.Masters {
		if id != cur {
			gone = append(gone, id)
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	m := Masters{cur: k.masters[cur]}
	t := k.table.Clone()
	if err := t.Reseal(m, cur); err != nil {
		return nil, err
	}
	if err := k.save(t, m); err != nil {
		return nil, err
	}
	k.masters = m
	return gone, nil
}

// readKeyFile reads a key file; a missing one is nil, without error.
func readKeyFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := decodeKey(raw)
	if err != nil {
		return nil, fmt.Errorf("keys: %s: %w", path, err)
	}
	return key, nil
}

// writeFileSync replaces path with data, readable by the owner only, and
// durable before it returns.
func writeFileSync(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir makes a rename in dir durable; best effort.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// Holder is a recovery key or passphrase slot's public key: a private
// volume's key is sealed for it too, so the recovery key or passphrase
// opens the volume (ADR-0045).
type Holder struct {
	Slot   SlotInfo
	Public []byte
}

// Holders lists the recovery key and passphrase slots with their public
// keys.
func (k *Keeper) Holders() []Holder {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []Holder
	for _, s := range k.table.Slots {
		if !LocalKind(s.Kind) {
			out = append(out, Holder{Slot: info(s), Public: slices.Clone(s.Public)})
		}
	}
	return out
}

// SlotKey returns the slot a recovery key's text or a passphrase opens,
// with the private key it makes: what a private volume's key is sealed for
// that slot opens with (ADR-0045). ErrNoSlot if it opens none. Each
// passphrase slot tried costs its Argon2id.
func (k *Keeper) SlotKey(secret string) (SlotInfo, []byte, error) {
	k.mu.Lock()
	slots := slices.Clone(k.table.Slots)
	k.mu.Unlock()
	if key, err := ParseRecoveryKey(secret); err == nil {
		pub, err := PublicKey(key)
		if err != nil {
			return SlotInfo{}, nil, err
		}
		for _, s := range slots {
			if s.Kind == SlotRecovery && bytes.Equal(s.Public, pub) {
				return info(s), key, nil
			}
		}
		return SlotInfo{}, nil, ErrNoSlot
	}
	for _, s := range slots {
		if s.Kind != SlotPassphrase {
			continue
		}
		priv := PassphraseKey(secret, *s.KDF)
		if pub, err := PublicKey(priv); err == nil && bytes.Equal(pub, s.Public) {
			return info(s), priv, nil
		}
		clear(priv)
	}
	return SlotInfo{}, nil, ErrNoSlot
}

// ---- Security levels (ADR-0049) ------------------------------------------------

// ErrLocked means the node's master keys are not open: it waits for a
// sign-in, a Tang server or a recovery key to unlock it (ADR-0049).
var ErrLocked = errors.New("keys: TritonDrive is locked")

// lockedID names the stand-in for the master keys in a locked node's ring.
const lockedID = "locked"

// lockedKEK stands in the ring for the master keys while the node is
// locked: what is asked of it fails with ErrLocked.
type lockedKEK struct{}

func (lockedKEK) ID() string                                             { return lockedID }
func (lockedKEK) Wrap(context.Context, []byte, []byte) ([]byte, error)   { return nil, ErrLocked }
func (lockedKEK) Unwrap(context.Context, []byte, []byte) ([]byte, error) { return nil, ErrLocked }

// Locked says whether the master keys are still to be unlocked.
func (k *Keeper) Locked() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.masters == nil
}

// Unlock opens the master keys with the private key of one of the node's
// slots -- an administrator's, a user's or a service account's key pair, a
// Tang server's holder key, a recovery key -- and returns the slot. The
// table must be the one its master key vouched for. ErrNoSlot if the key
// opens none. Unlocking an unlocked node does nothing.
func (k *Keeper) Unlock(priv []byte) (SlotInfo, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters != nil {
		return SlotInfo{}, nil
	}
	m, s, err := k.table.Open(priv)
	if err != nil {
		return SlotInfo{}, err
	}
	return info(s), k.unlocked(m)
}

// Opens says whether a slot is sealed for the public key pub: whether its
// private key would unlock the node. Cheap, so a sign-in makes the key
// from a password only when it would.
func (k *Keeper) Opens(pub []byte) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.ContainsFunc(k.table.Slots, func(s Slot) bool { return bytes.Equal(s.Public, pub) })
}

// UnlockSecret unlocks the node with a recovery key's text or a
// passphrase. Each passphrase slot tried costs its Argon2id.
func (k *Keeper) UnlockSecret(secret string) (SlotInfo, error) {
	si, priv, err := k.SlotKey(secret)
	if err != nil {
		return SlotInfo{}, err
	}
	defer clear(priv)
	pk, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return SlotInfo{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters != nil {
		return si, nil
	}
	s, ok := k.table.Slot(si.ID)
	if !ok {
		return SlotInfo{}, ErrNoSlot
	}
	m, err := k.table.open(s, pk)
	if err != nil {
		return SlotInfo{}, err
	}
	return si, k.unlocked(m)
}

// unlocked puts m in the ring in the stand-in's place, once the table shows
// it is the one m vouched for. Called with mu held.
func (k *Keeper) unlocked(m Masters) error {
	if err := k.table.VerifyLocal(m); err != nil {
		return fmt.Errorf("%s: %w", k.path, err)
	}
	for _, id := range m.IDs() {
		w, err := NewLocal(id, m[id])
		if err != nil {
			return err
		}
		if err := k.ring.Add(w); err != nil {
			return err
		}
	}
	if err := k.ring.SetCurrent(k.table.Current); err != nil {
		return err
	}
	if err := k.ring.Remove(lockedID); err != nil {
		return err
	}
	k.masters = m
	return nil
}

// Level returns the security level the slots are kept for -- "" for a
// table from before levels, which unlocks as LevelAutomatic -- and who else
// may unlock the node.
func (k *Keeper) Level() (string, []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.table.Level, slices.Clone(k.table.Also)
}

// Way is a local slot a security level wants: an account's or a Tang
// server's, by kind, label and public key.
type Way struct {
	Kind, Label string
	Public      []byte
}

// SetWays makes the node's local slots the ones level wants -- this node's
// key file at LevelAutomatic, else ways -- and keeps level and also with
// them. Slots are added and removed in one write of the table; a key file
// that leaves is deleted after it. removed says whether a slot went:
// whoever held it may have kept a copy of the table, so the master key
// should be rotated. A RuleError if the level would leave too few ways in.
func (k *Keeper) SetWays(level string, also []string, ways []Way) (removed bool, err error) {
	if !ValidLevel(level) || !ValidAlso(also) {
		return false, fmt.Errorf("keys: no security level %q with %v", level, also)
	}
	if level == LevelAutomatic || level == LevelRecovery || len(also) == 0 {
		also = nil
	}
	if level == LevelAutomatic || level == LevelRecovery {
		ways = nil
	}
	for _, w := range ways {
		if !LocalKind(w.Kind) || w.Kind == SlotNode || len(w.Public) != 32 {
			return false, fmt.Errorf("keys: no way in of kind %q", w.Kind)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.masters == nil {
		return false, ErrLocked
	}
	if !k.own && level != LevelAutomatic {
		return false, RuleError{"TD_KEK in the Docker settings unlocks it by itself; remove TD_KEK first"}
	}
	// The node's slot is kept at Automatic while its key file is there: a
	// node that started locked without it gets a new one (ADR-0049).
	keyThere := !k.own
	if _, err := os.Stat(k.keyPath); err == nil {
		keyThere = true
	}
	name := func(kind string, pub []byte) string { return kind + "/" + hex.EncodeToString(pub) }
	want := map[string]bool{}
	for _, w := range ways {
		want[name(w.Kind, w.Public)] = true
	}
	t := k.table.Clone()
	have := map[string]bool{}
	hadNode, keptNode := false, false
	t.Slots = slices.DeleteFunc(t.Slots, func(s Slot) bool {
		n := name(s.Kind, s.Public)
		switch {
		case !LocalKind(s.Kind):
			return false
		case s.Kind == SlotNode:
			hadNode = true
			if level == LevelAutomatic && keyThere {
				keptNode = true
				return false
			}
		case want[n] && !have[n]:
			have[n] = true
			return false
		}
		removed = true
		return true
	})
	changed := removed || t.Level != level || !slices.Equal(t.Also, also)
	for _, w := range ways {
		if n := name(w.Kind, w.Public); !have[n] {
			have[n] = true
			if _, err := t.AddSlot(w.Kind, w.Label, w.Public, nil, k.masters, k.now()); err != nil {
				return false, err
			}
			changed = true
		}
	}
	var node []byte
	if level == LevelAutomatic && !keptNode {
		if !k.own {
			return false, fmt.Errorf("keys: the slot of the key TD_KEK names is missing from %s", k.path)
		}
		node = GenerateKey()
		defer clear(node)
		pub, err := PublicKey(node)
		if err != nil {
			return false, err
		}
		if _, err := t.AddSlot(SlotNode, "", pub, nil, k.masters, k.now()); err != nil {
			return false, err
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	t.Level, t.Also = level, also
	if err := checkWays(t); err != nil {
		return false, err
	}
	if node != nil {
		if err := writeFileSync(k.keyPath+".new", []byte(hex.EncodeToString(node)+"\n")); err != nil {
			return false, err
		}
	}
	if err := k.save(t, k.masters); err != nil {
		return false, err
	}
	switch {
	case node != nil:
		if err := os.Rename(k.keyPath+".new", k.keyPath); err != nil {
			return removed, err
		}
		syncDir(filepath.Dir(k.keyPath))
	case hadNode && level != LevelAutomatic:
		// No slot opens with the key file any more: it goes too.
		for _, p := range []string{k.keyPath, k.keyPath + ".new"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return removed, err
			}
		}
		syncDir(filepath.Dir(k.keyPath))
	}
	return removed, nil
}

// checkWays refuses a table with too few ways in for its level: a Tang
// server's slot at LevelNetwork and an administrator's at LevelAdmin, and
// above Automatic a recovery key or passphrase -- two at LevelRecovery,
// where they are the only way in.
func checkWays(t *Table) error {
	n := map[string]int{}
	for _, s := range t.Slots {
		n[s.Kind]++
	}
	saved := n[SlotRecovery] + n[SlotPassphrase]
	switch t.Level {
	case LevelNetwork:
		if n[SlotTang] == 0 {
			return RuleError{"add a Tang server first"}
		}
	case LevelAdmin:
		if n[SlotAdmin] == 0 {
			return RuleError{"no administrator has a password yet"}
		}
	case LevelRecovery:
		if saved < 2 {
			return RuleError{"save two recovery keys first"}
		}
	}
	if t.Level != "" && t.Level != LevelAutomatic && saved == 0 {
		return RuleError{"save a recovery key first"}
	}
	return nil
}

// RuleError is a slot change ErrSlotRule refuses, Why saying why in plain
// words.
type RuleError struct{ Why string }

func (e RuleError) Error() string { return e.Why }
func (e RuleError) Unwrap() error { return ErrSlotRule }
