package keys

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// Key slots (ADR-0044). A node's master keys -- the KEKs that wrap every
// file key and seal every secret -- are never stored in the clear. Each slot
// holds a copy of all of them, sealed for one unlocker: this node's key
// file, a recovery key kept offline, or a passphrase. An unlocker is an
// X25519 key pair whose public half the slot keeps, so the node can seal
// new master keys into every slot without the private halves: a recovery
// key stays offline and a passphrase unknown, and rotating the master key
// needs neither.

// Slot kinds.
const (
	// SlotNode is this node's key file, opened unattended at start: the
	// Automatic security level (ADR-0049). It is kept on the node only,
	// never with the pool in the clouds.
	SlotNode = "node"
	// SlotRecovery is a recovery key, kept offline.
	SlotRecovery = "recovery"
	// SlotPassphrase is a passphrase, made into a key by Argon2id.
	SlotPassphrase = "passphrase"
	// SlotAdmin, SlotService and SlotUser are an administrator's, a service
	// account's and a user's key pair (users.key: ADR-0045, ADR-0046), so
	// their sign-in unlocks the node; SlotTang is a Tang server's holder
	// key (ADR-0048), so the server does (ADR-0049). Their labels name the
	// account or the server. Like the node's slot, they stay on the node.
	SlotAdmin   = "admin"
	SlotService = "service"
	SlotUser    = "user"
	SlotTang    = "tang"
)

// LocalKind says whether slots of kind stay on this node: every kind but
// recovery keys and passphrases, which the pool's copy in the clouds keeps
// too.
func LocalKind(kind string) bool { return kind != SlotRecovery && kind != SlotPassphrase }

func validKind(kind string) bool {
	switch kind {
	case SlotNode, SlotRecovery, SlotPassphrase, SlotAdmin, SlotService, SlotUser, SlotTang:
		return true
	}
	return false
}

// Security levels (ADR-0049): how the node unlocks after a restart.
const (
	// LevelAutomatic: by itself, with this node's key file.
	LevelAutomatic = "automatic"
	// LevelNetwork: by itself while a Tang server answers; otherwise as
	// LevelAdmin.
	LevelNetwork = "network"
	// LevelAdmin: when an administrator signs in.
	LevelAdmin = "admin"
	// LevelRecovery: only with a recovery key or passphrase.
	LevelRecovery = "recovery"
)

// Who else may unlock the node, at LevelNetwork and LevelAdmin.
const (
	AlsoServices = "services"
	AlsoUsers    = "users"
)

// ValidLevel says whether level is a security level.
func ValidLevel(level string) bool {
	switch level {
	case LevelAutomatic, LevelNetwork, LevelAdmin, LevelRecovery:
		return true
	}
	return false
}

// ValidAlso says whether also lists only AlsoServices and AlsoUsers, each
// once, in that order.
func ValidAlso(also []string) bool {
	return slices.IsSorted(also) && len(slices.Compact(slices.Clone(also))) == len(also) &&
		!slices.ContainsFunc(also, func(a string) bool { return a != AlsoServices && a != AlsoUsers })
}

// tableFormat versions the slot table.
const tableFormat = 1

var (
	// ErrNoSlot means no slot opens with the key or passphrase given.
	ErrNoSlot = errors.New("keys: no key slot opens with this key")

	// ErrSlotTable means a slot table is malformed.
	ErrSlotTable = errors.New("keys: invalid key slot table")

	// ErrRecoveryKey means text is not a recovery key, or is mistyped.
	ErrRecoveryKey = errors.New("keys: not a recovery key, or mistyped")

	// ErrServiceToken means text is not a service account's token, or is
	// mistyped.
	ErrServiceToken = errors.New("keys: not a service account token, or mistyped")

	// ErrTampered means a slot table's recovery keys and passphrases are
	// not the ones its master key vouched for: someone able to write where
	// it is kept added or changed one.
	ErrTampered = errors.New("keys: the key slot table was changed by someone without its master key")
)

// Table is a node's key slots and what they hold. It is not secret: every
// slot is sealed, and master key ids are fingerprints.
type Table struct {
	Format     int    `json:"format"`
	Generation uint64 `json:"generation"`
	// Current names the master key new keys are wrapped with; Masters names
	// every master key the slots hold, sorted.
	Current string   `json:"current"`
	Masters []string `json:"masters"`
	// Legacy names masters that were a node's key file before key slots: a
	// recovery file downloaded then is that key itself, and opens
	// everything while the key stays a master.
	Legacy []string `json:"legacy,omitempty"`
	// Level is the security level the slots are kept for (ADR-0049); ""
	// for a table from before levels, which unlocks as LevelAutomatic.
	// Also lists who else may unlock the node, at LevelNetwork and
	// LevelAdmin.
	Level string   `json:"level,omitempty"`
	Also  []string `json:"also,omitempty"`
	Slots []Slot   `json:"slots"`
	// MAC vouches, under the current master, for what the table holds, its
	// level, and its recovery key and passphrase slots: a node adopting a
	// pool's slots from the clouds checks it, so nobody who can only write
	// there can slip in a slot of their own to be given the master keys.
	MAC []byte `json:"mac"`
	// LocalMAC vouches for every slot, local ones too: someone who can
	// write to the data directory cannot add a slot of their own for the
	// master keys to be sealed into at the next change (ADR-0049). The
	// pool's copy has none.
	LocalMAC []byte `json:"local_mac,omitempty"`
}

// Slot is the master keys sealed for one unlocker.
type Slot struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"`
	Label   string    `json:"label,omitempty"`
	Created time.Time `json:"created"`
	// Public is the unlocker's X25519 public key.
	Public []byte `json:"public"`
	// KDF turns a passphrase into the unlocker's private key.
	KDF *KDF `json:"kdf,omitempty"`
	// Ephemeral is the public key this sealing agreed a key with Public by;
	// Sealed is the nonce, then the master keys under AES-256-GCM.
	Ephemeral []byte `json:"ephemeral"`
	Sealed    []byte `json:"sealed"`
}

// KDF is Argon2id's parameters for one passphrase.
type KDF struct {
	Salt    []byte `json:"salt"`
	Time    uint32 `json:"time"`
	Memory  uint32 `json:"memory"` // KiB
	Threads uint8  `json:"threads"`
}

// PassphraseKDF is the cost of new passphrase slots: 64 MiB and a fraction
// of a second. Tests lower it.
var PassphraseKDF = KDF{Time: 3, Memory: 64 << 10, Threads: 4}

// Masters are master keys by id, in the clear.
type Masters map[string][]byte

// IDs lists the masters' ids, sorted.
func (m Masters) IDs() []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Ring returns a ring holding every master, current the one wrapping.
func (m Masters) Ring(current string) (*Ring, error) {
	key, ok := m[current]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKEK, current)
	}
	cur, err := NewLocal(current, key)
	if err != nil {
		return nil, err
	}
	var older []Wrapper
	for _, id := range m.IDs() {
		if id == current {
			continue
		}
		w, err := NewLocal(id, m[id])
		if err != nil {
			return nil, err
		}
		older = append(older, w)
	}
	return NewRing(cur, older...)
}

// NewTable returns a table of no slots for masters, current the one
// wrapping.
func NewTable(m Masters, current string) (*Table, error) {
	if _, ok := m[current]; !ok {
		return nil, fmt.Errorf("%w: current master %q not among them", ErrSlotTable, current)
	}
	for id, key := range m {
		if id == "" || len(key) != KeySize {
			return nil, fmt.Errorf("%w: master %q", ErrSlotTable, id)
		}
	}
	return &Table{Format: tableFormat, Current: current, Masters: m.IDs()}, nil
}

// ParseTable reads a table and checks its shape. Its slots are checked as
// they are opened.
func ParseTable(raw []byte) (*Table, error) {
	var t Table
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSlotTable, err)
	}
	if t.Format != tableFormat {
		return nil, fmt.Errorf("%w: format %d; this build reads %d", ErrSlotTable, t.Format, tableFormat)
	}
	if !slices.IsSorted(t.Masters) || !slices.Contains(t.Masters, t.Current) || len(slices.Compact(slices.Clone(t.Masters))) != len(t.Masters) {
		return nil, fmt.Errorf("%w: masters %v, current %q", ErrSlotTable, t.Masters, t.Current)
	}
	seen := map[string]bool{}
	for _, s := range t.Slots {
		switch {
		case s.ID == "" || seen[s.ID]:
			return nil, fmt.Errorf("%w: slot id %q", ErrSlotTable, s.ID)
		case !validKind(s.Kind):
			return nil, fmt.Errorf("%w: slot %s: kind %q", ErrSlotTable, s.ID, s.Kind)
		case len(s.Public) != 32 || len(s.Ephemeral) != 32:
			return nil, fmt.Errorf("%w: slot %s: keys", ErrSlotTable, s.ID)
		case (s.Kind == SlotPassphrase) != (s.KDF != nil):
			return nil, fmt.Errorf("%w: slot %s: kdf", ErrSlotTable, s.ID)
		}
		seen[s.ID] = true
	}
	if (t.Level != "" && !ValidLevel(t.Level)) || !ValidAlso(t.Also) {
		return nil, fmt.Errorf("%w: level %q, also %v", ErrSlotTable, t.Level, t.Also)
	}
	return &t, nil
}

// Marshal encodes the table.
func (t *Table) Marshal() []byte {
	raw, _ := json.MarshalIndent(t, "", "  ")
	return append(raw, '\n')
}

// Clone returns a deep enough copy to change.
func (t *Table) Clone() *Table {
	c := *t
	c.Masters = slices.Clone(t.Masters)
	c.Legacy = slices.Clone(t.Legacy)
	c.Also = slices.Clone(t.Also)
	c.Slots = slices.Clone(t.Slots)
	c.MAC = slices.Clone(t.MAC)
	c.LocalMAC = slices.Clone(t.LocalMAC)
	return &c
}

// Offline returns the table without its local slots: the copy kept with
// the pool in the clouds, which only a recovery key or a passphrase opens.
func (t *Table) Offline() *Table {
	c := t.Clone()
	c.Slots = slices.DeleteFunc(c.Slots, func(s Slot) bool { return LocalKind(s.Kind) })
	c.LocalMAC = nil
	return c
}

// Slot returns the slot named id.
func (t *Table) Slot(id string) (Slot, bool) {
	i := slices.IndexFunc(t.Slots, func(s Slot) bool { return s.ID == id })
	if i < 0 {
		return Slot{}, false
	}
	return t.Slots[i], true
}

// AddSlot seals m, which must be the table's masters, for the unlocker
// whose public key is public, and adds the slot.
func (t *Table) AddSlot(kind, label string, public []byte, kdf *KDF, m Masters, now time.Time) (Slot, error) {
	var id [4]byte
	rand.Read(id[:])
	s := Slot{ID: hex.EncodeToString(id[:]), Kind: kind, Label: label, Created: now.UTC(), Public: slices.Clone(public), KDF: kdf}
	if _, dup := t.Slot(s.ID); dup {
		return Slot{}, fmt.Errorf("keys: slot id %s taken; try again", s.ID)
	}
	if err := t.seal(&s, m); err != nil {
		return Slot{}, err
	}
	t.Slots = append(t.Slots, s)
	return s, nil
}

// Reseal makes m, current the one wrapping, what every slot holds.
func (t *Table) Reseal(m Masters, current string) error {
	if _, ok := m[current]; !ok {
		return fmt.Errorf("%w: current master %q not among them", ErrSlotTable, current)
	}
	t.Current, t.Masters = current, m.IDs()
	t.Legacy = slices.DeleteFunc(t.Legacy, func(id string) bool { _, ok := m[id]; return !ok })
	for i := range t.Slots {
		if err := t.seal(&t.Slots[i], m); err != nil {
			return err
		}
	}
	return nil
}

// Open returns the masters from the slot whose unlocker's private key is
// key: this node's key file, or a recovery key.
func (t *Table) Open(key []byte) (Masters, Slot, error) {
	priv, err := ecdh.X25519().NewPrivateKey(key)
	if err != nil {
		return nil, Slot{}, fmt.Errorf("%w: %v", ErrNoSlot, err)
	}
	pub := priv.PublicKey().Bytes()
	for _, s := range t.Slots {
		if s.Kind != SlotPassphrase && bytes.Equal(s.Public, pub) {
			m, err := t.open(s, priv)
			return m, s, err
		}
	}
	return nil, Slot{}, ErrNoSlot
}

// OpenPassphrase returns the masters from the passphrase slot pass opens.
// Each passphrase slot costs its Argon2id.
func (t *Table) OpenPassphrase(pass string) (Masters, Slot, error) {
	for _, s := range t.Slots {
		if s.Kind != SlotPassphrase {
			continue
		}
		priv, err := ecdh.X25519().NewPrivateKey(PassphraseKey(pass, *s.KDF))
		if err != nil {
			return nil, Slot{}, err
		}
		if bytes.Equal(s.Public, priv.PublicKey().Bytes()) {
			m, err := t.open(s, priv)
			return m, s, err
		}
	}
	return nil, Slot{}, ErrNoSlot
}

// slotFact is what a MAC says of a slot.
type slotFact struct {
	ID, Kind, Label, Created string
	Public                   []byte
	KDF                      *KDF
}

func factOf(s Slot) slotFact {
	return slotFact{s.ID, s.Kind, s.Label, s.Created.UTC().Format(time.RFC3339Nano), s.Public, s.KDF}
}

// mac is the table's MAC under the current master, current. Local slots
// are left out: they stay on the node, and LocalMAC covers them.
func (t *Table) mac(current []byte) []byte {
	var facts []slotFact
	for _, s := range t.Slots {
		if !LocalKind(s.Kind) {
			facts = append(facts, factOf(s))
		}
	}
	var legacy []string
	if len(t.Legacy) > 0 {
		legacy = t.Legacy
	}
	parts := []any{"TD-KEYSLOT-TABLE-v1", t.Format, t.Current, t.Masters, legacy, facts}
	if t.Level != "" || len(t.Also) > 0 {
		// Since security levels: the level, so nobody lowers it unseen.
		parts = append(parts, t.Level, append([]string{}, t.Also...))
	}
	return tableMAC(current, "TD-KEYSLOT-TABLE-v1", parts)
}

// localMAC is the MAC of everything the table holds, every slot included,
// under the current master, current.
func (t *Table) localMAC(current []byte) []byte {
	facts := []slotFact{}
	for _, s := range t.Slots {
		facts = append(facts, factOf(s))
	}
	return tableMAC(current, "TD-KEYSLOT-LOCAL-v1", []any{"TD-KEYSLOT-LOCAL-v1", t.Format, t.Current, t.Masters,
		append([]string{}, t.Legacy...), t.Level, append([]string{}, t.Also...), facts})
}

func tableMAC(current []byte, info string, parts []any) []byte {
	raw, _ := json.Marshal(parts)
	key, _ := hkdf.Key(sha256.New, current, nil, info, 32)
	defer clear(key)
	h := hmac.New(sha256.New, key)
	h.Write(raw)
	return h.Sum(nil)
}

// Sign vouches for the table with its current master, from m.
func (t *Table) Sign(m Masters) error {
	key, ok := m[t.Current]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownKEK, t.Current)
	}
	t.MAC = t.mac(key)
	t.LocalMAC = t.localMAC(key)
	return nil
}

// Verify checks the table's MAC with its current master, from m.
func (t *Table) Verify(m Masters) error {
	key, ok := m[t.Current]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownKEK, t.Current)
	}
	if !hmac.Equal(t.MAC, t.mac(key)) {
		return ErrTampered
	}
	return nil
}

// VerifyLocal checks both of the node's own table's MACs. A table from
// before security levels has no LocalMAC: it is taken as it is only at the
// Automatic level, where the node's key file lies beside it anyway.
func (t *Table) VerifyLocal(m Masters) error {
	if err := t.Verify(m); err != nil {
		return err
	}
	if len(t.LocalMAC) == 0 {
		if t.Level == "" || t.Level == LevelAutomatic {
			return nil
		}
		return ErrTampered
	}
	if !hmac.Equal(t.LocalMAC, t.localMAC(m[t.Current])) {
		return ErrTampered
	}
	return nil
}

// aad binds a slot's sealing to the slot and to what the table says it
// holds, so neither can be changed without the slot failing to open.
func (t *Table) aad(s *Slot) []byte {
	raw, _ := json.Marshal([]any{"TD-KEYSLOT-v1", s.ID, s.Kind, s.Public, t.Current, t.Masters})
	return raw
}

type slotPayload struct {
	Keys Masters `json:"keys"`
}

func (t *Table) seal(s *Slot, m Masters) error {
	if !slices.Equal(m.IDs(), t.Masters) {
		return fmt.Errorf("%w: sealing masters %v into a table of %v", ErrSlotTable, m.IDs(), t.Masters)
	}
	pub, err := ecdh.X25519().NewPublicKey(s.Public)
	if err != nil {
		return fmt.Errorf("%w: slot %s: %v", ErrSlotTable, s.ID, err)
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	shared, err := eph.ECDH(pub)
	if err != nil {
		return fmt.Errorf("%w: slot %s: %v", ErrSlotTable, s.ID, err)
	}
	s.Ephemeral = eph.PublicKey().Bytes()
	aead, err := slotAEAD(shared, s)
	if err != nil {
		return err
	}
	pt, _ := json.Marshal(slotPayload{Keys: m})
	defer clear(pt)
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	s.Sealed = aead.Seal(nonce, nonce, pt, t.aad(s))
	return nil
}

func (t *Table) open(s Slot, priv *ecdh.PrivateKey) (Masters, error) {
	eph, err := ecdh.X25519().NewPublicKey(s.Ephemeral)
	if err != nil {
		return nil, fmt.Errorf("%w: slot %s: %v", ErrSlotTable, s.ID, err)
	}
	shared, err := priv.ECDH(eph)
	if err != nil {
		return nil, fmt.Errorf("%w: slot %s: %v", ErrSlotTable, s.ID, err)
	}
	aead, err := slotAEAD(shared, &s)
	if err != nil {
		return nil, err
	}
	ns := aead.NonceSize()
	if len(s.Sealed) < ns+aead.Overhead() {
		return nil, fmt.Errorf("%w: slot %s: sealed keys too short", ErrSlotTable, s.ID)
	}
	pt, err := aead.Open(nil, s.Sealed[:ns], s.Sealed[ns:], t.aad(&s))
	if err != nil {
		return nil, fmt.Errorf("%w: slot %s: %v", ErrUnwrap, s.ID, err)
	}
	defer clear(pt)
	var p slotPayload
	if err := json.Unmarshal(pt, &p); err != nil {
		return nil, fmt.Errorf("%w: slot %s: %v", ErrSlotTable, s.ID, err)
	}
	if !slices.Equal(p.Keys.IDs(), t.Masters) {
		return nil, fmt.Errorf("%w: slot %s holds %v, not %v", ErrSlotTable, s.ID, p.Keys.IDs(), t.Masters)
	}
	for id, key := range p.Keys {
		if len(key) != KeySize {
			return nil, fmt.Errorf("%w: slot %s: master %s", ErrSlotTable, s.ID, id)
		}
	}
	return p.Keys, nil
}

// slotAEAD derives a slot sealing's key from the agreed secret, bound to
// both public keys and the slot.
func slotAEAD(shared []byte, s *Slot) (cipher.AEAD, error) {
	salt := append(slices.Clone(s.Ephemeral), s.Public...)
	key, err := hkdf.Key(sha256.New, shared, salt, "TD-KEYSLOT-v1 "+s.ID, 32)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// PublicKey returns the X25519 public key of an unlocker's private key.
func PublicKey(key []byte) ([]byte, error) {
	priv, err := ecdh.X25519().NewPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return priv.PublicKey().Bytes(), nil
}

// PassphraseKey is the unlocker's private key a passphrase makes.
func PassphraseKey(pass string, k KDF) []byte {
	return argon2.IDKey([]byte(pass), k.Salt, k.Time, k.Memory, k.Threads, KeySize)
}

// NewPassphraseKDF returns PassphraseKDF with a fresh salt.
func NewPassphraseKDF() *KDF {
	k := PassphraseKDF
	k.Salt = make([]byte, 16)
	rand.Read(k.Salt)
	return &k
}

// Recovery keys are written for people: "TDRK1-" then the key and a 3-byte
// checksum in base32, in groups of four. Base32 has no 0, 1 or 8, so those
// typed for O, I or B are read as them. Service account tokens are written
// the same way, after "TDSA1-" (ADR-0046).
const (
	recoveryPrefix     = "TDRK1"
	serviceTokenPrefix = "TDSA1"
)

var recoveryEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func keySum(prefix string, key []byte) []byte {
	h := sha256.Sum256(append([]byte(prefix), key...))
	return h[:3]
}

// keyText writes a key for people, after prefix.
func keyText(prefix string, key []byte) string {
	enc := recoveryEncoding.EncodeToString(append(slices.Clone(key), keySum(prefix, key)...))
	var b strings.Builder
	b.WriteString(prefix)
	for i := 0; i < len(enc); i += 4 {
		b.WriteByte('-')
		b.WriteString(enc[i:min(i+4, len(enc))])
	}
	return b.String()
}

// parseKeyText reads a key keyText wrote, ignoring case, spaces and
// dashes; false if it is not one, or is mistyped.
func parseKeyText(prefix, text string) ([]byte, bool) {
	s := strings.ToUpper(text)
	s = strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, s)
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return nil, false
	}
	rest = strings.NewReplacer("0", "O", "1", "I", "8", "B").Replace(rest)
	raw, err := recoveryEncoding.DecodeString(rest)
	if err != nil || len(raw) != KeySize+3 {
		return nil, false
	}
	key := raw[:KeySize]
	if !bytes.Equal(raw[KeySize:], keySum(prefix, key)) {
		return nil, false
	}
	return key, true
}

// NewRecoveryKey returns a fresh recovery key: the private key, and the
// text to keep.
func NewRecoveryKey() (key []byte, text string) {
	key = GenerateKey()
	return key, keyText(recoveryPrefix, key)
}

// ParseRecoveryKey reads a recovery key's text, ignoring case, spaces and
// dashes.
func ParseRecoveryKey(text string) ([]byte, error) {
	key, ok := parseKeyText(recoveryPrefix, text)
	if !ok {
		return nil, ErrRecoveryKey
	}
	return key, nil
}

// NewServiceToken returns a fresh service account token (ADR-0046): the
// account's X25519 private key, and the text to give the client.
func NewServiceToken() (key []byte, text string) {
	key = GenerateKey()
	return key, keyText(serviceTokenPrefix, key)
}

// ParseServiceToken reads a service account token's text.
func ParseServiceToken(text string) ([]byte, error) {
	key, ok := parseKeyText(serviceTokenPrefix, text)
	if !ok {
		return nil, ErrServiceToken
	}
	return key, nil
}
