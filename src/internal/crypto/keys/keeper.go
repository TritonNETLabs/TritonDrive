package keys

import (
	"bytes"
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
// directory, and the master keys this node's key opened from it, held in a
// Ring for Layer 2. Safe for concurrent use.
type Keeper struct {
	mu      sync.Mutex
	path    string
	table   *Table
	masters Masters
	ring    *Ring
	now     func() time.Time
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
}

// OpenKeeper opens a node's key slots with its key. On the first start with
// key slots it makes them: the key file the node had becomes the master
// key, unchanged, so everything already sealed still opens; with no key
// file, a fresh master key is made. Either way the node slot gets a new
// key file of its own -- unless TD_KEK names the key, which then stays.
func OpenKeeper(o KeeperOptions) (*Keeper, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	k := &Keeper{path: filepath.Join(o.Dir, TableFile), now: o.Now}
	keyPath := filepath.Join(o.Dir, NodeKeyFile)
	var key []byte
	var id string
	var err error
	if o.KeyURI == "" {
		key, err = readKeyFile(keyPath)
	} else {
		key, id, err = ReadKey(o.KeyURI)
	}
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(k.path)
	switch {
	case err == nil:
		if err := k.open(raw, key, o.KeyURI == "", keyPath); err != nil {
			return nil, err
		}
	case errors.Is(err, fs.ErrNotExist):
		if err := k.create(key, id, o.KeyURI == "", keyPath, o.Logger); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	ring, err := k.masters.Ring(k.table.Current)
	if err != nil {
		return nil, err
	}
	k.ring = ring
	return k, nil
}

func (k *Keeper) open(raw, key []byte, own bool, keyPath string) error {
	t, err := ParseTable(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", k.path, err)
	}
	var m Masters
	err = ErrNoSlot
	if key != nil {
		m, _, err = t.Open(key)
	}
	if err != nil && own {
		// A first start stopped between writing the table and putting the
		// new key file in place.
		if next, nerr := readKeyFile(keyPath + ".new"); nerr == nil && next != nil {
			if m2, _, oerr := t.Open(next); oerr == nil {
				if err := os.Rename(keyPath+".new", keyPath); err != nil {
					return err
				}
				m, err = m2, nil
			}
		}
	}
	switch {
	case err == nil:
		if err := t.Verify(m); err != nil {
			return fmt.Errorf("%s: %w", k.path, err)
		}
	case key == nil:
		return fmt.Errorf("keys: %s is missing: it is this node's key, which opens %s. Restore it, or start a new node and import the pool with its recovery key", keyPath, k.path)
	default:
		return fmt.Errorf("keys: this node's key opens no slot in %s: %w", k.path, err)
	}
	k.table, k.masters = t, m
	return nil
}

func (k *Keeper) create(key []byte, id string, own bool, keyPath string, log *slog.Logger) error {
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
	if own {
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
	if own {
		if err := writeFileSync(keyPath+".new", []byte(hex.EncodeToString(node)+"\n")); err != nil {
			return err
		}
	}
	if err := writeFileSync(k.path, t.Marshal()); err != nil {
		return err
	}
	if own {
		if err := os.Rename(keyPath+".new", keyPath); err != nil {
			return err
		}
		syncDir(filepath.Dir(keyPath))
	}
	switch {
	case key != nil && own:
		log.Info("key slots made: the key file became the master key, kept in key slots; the node has a new key file", "slots", k.path)
	case key != nil:
		log.Info("key slots made: the key TD_KEK names became the master key, and opens this node's slot", "slots", k.path)
	default:
		log.Warn("created a new master key; add a recovery key in Settings and keep it safe", "slots", k.path)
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
		Legacy: slices.Clone(k.table.Legacy), Slots: []SlotInfo{}}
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

// Remove removes a recovery key or passphrase slot. This node's slot stays,
// and so does the last recovery key or passphrase.
func (k *Keeper) Remove(id string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, ok := k.table.Slot(id)
	if !ok {
		return fmt.Errorf("keys: no slot %s: %w", id, fs.ErrNotExist)
	}
	if s.Kind == SlotNode {
		return fmt.Errorf("%w: this node's slot opens its keys at start", ErrSlotRule)
	}
	t := k.table.Clone()
	t.Slots = slices.DeleteFunc(t.Slots, func(s Slot) bool { return s.ID == id })
	if !slices.ContainsFunc(t.Slots, func(s Slot) bool { return s.Kind != SlotNode }) {
		return fmt.Errorf("%w: add another recovery key or passphrase before removing the last", ErrSlotRule)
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
// once t's MAC shows they are the ones its master key vouched for.
func unlocked(t *Table, m Masters) (*Unlocked, error) {
	if err := t.Verify(m); err != nil {
		return nil, err
	}
	u := &Unlocked{Masters: m, Current: t.Current, Legacy: t.Legacy, Generation: t.Generation}
	for _, s := range t.Slots {
		if s.Kind != SlotNode {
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
		if s.Kind != SlotNode {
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
