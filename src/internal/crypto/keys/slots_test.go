package keys

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func init() {
	// Argon2id at a cost tests can afford.
	PassphraseKDF = KDF{Time: 1, Memory: 1024, Threads: 1}
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func twoMasters() Masters {
	a, b := GenerateKey(), GenerateKey()
	return Masters{Fingerprint(a): a, Fingerprint(b): b}
}

func sameMasters(t *testing.T, got, want Masters) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("masters %v, want %v", got.IDs(), want.IDs())
	}
	for id, key := range want {
		if !bytes.Equal(got[id], key) {
			t.Fatalf("master %s differs", id)
		}
	}
}

// slotTable has a node slot, a recovery key and a passphrase.
func slotTable(t *testing.T, m Masters) (tab *Table, node, recovery []byte, pass string) {
	t.Helper()
	tab, err := NewTable(m, m.IDs()[0])
	if err != nil {
		t.Fatal(err)
	}
	node = GenerateKey()
	recovery, _ = NewRecoveryKey()
	pass = "correct horse battery staple"
	kdf := NewPassphraseKDF()
	for _, s := range []struct {
		kind string
		key  []byte
		kdf  *KDF
	}{{SlotNode, node, nil}, {SlotRecovery, recovery, nil}, {SlotPassphrase, PassphraseKey(pass, *kdf), kdf}} {
		pub, err := PublicKey(s.key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tab.AddSlot(s.kind, "", pub, s.kdf, m, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return tab, node, recovery, pass
}

// TestSlotsOpen: each unlocker opens its own slot, from the table as
// stored, and nothing else opens any.
func TestSlotsOpen(t *testing.T) {
	m := twoMasters()
	tab, node, recovery, pass := slotTable(t, m)
	tab, err := ParseTable(tab.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	for kind, key := range map[string][]byte{SlotNode: node, SlotRecovery: recovery} {
		got, s, err := tab.Open(key)
		if err != nil || s.Kind != kind {
			t.Fatalf("%s: slot %s, %v", kind, s.Kind, err)
		}
		sameMasters(t, got, m)
	}
	got, s, err := tab.OpenPassphrase(pass)
	if err != nil || s.Kind != SlotPassphrase {
		t.Fatalf("passphrase: slot %s, %v", s.Kind, err)
	}
	sameMasters(t, got, m)

	if _, _, err := tab.Open(GenerateKey()); !errors.Is(err, ErrNoSlot) {
		t.Errorf("another key: %v", err)
	}
	if _, _, err := tab.OpenPassphrase(pass + "!"); !errors.Is(err, ErrNoSlot) {
		t.Errorf("another passphrase: %v", err)
	}
	// The passphrase's key is not a key to Open with: Open skips
	// passphrase slots, so a passphrase is always worked for.
	_, ps, _ := tab.OpenPassphrase(pass)
	if _, _, err := tab.Open(PassphraseKey(pass, *ps.KDF)); !errors.Is(err, ErrNoSlot) {
		t.Errorf("a passphrase's key opened a slot directly: %v", err)
	}
	if off := tab.Offline(); len(off.Slots) != 2 || off.Slots[0].Kind == SlotNode || off.Slots[1].Kind == SlotNode {
		t.Errorf("offline copy: %+v", off.Slots)
	}
}

// TestSlotsTampered: whatever is changed in a stored table, a slot either
// fails to open or the table fails to parse.
func TestSlotsTampered(t *testing.T) {
	m := twoMasters()
	tab, node, _, _ := slotTable(t, m)
	ids := m.IDs()
	for name, change := range map[string]func(c *Table){
		"current":   func(c *Table) { c.Current = ids[1] },
		"masters":   func(c *Table) { c.Masters = ids[:1]; c.Current = ids[0] },
		"slot id":   func(c *Table) { c.Slots[0].ID = "00000000" },
		"slot kind": func(c *Table) { c.Slots[0].Kind = SlotRecovery },
		"ephemeral": func(c *Table) { c.Slots[0].Ephemeral = c.Slots[1].Ephemeral },
		"sealed":    func(c *Table) { c.Slots[0].Sealed[20] ^= 1 },
		"swapped":   func(c *Table) { c.Slots[0].Sealed, c.Slots[0].Ephemeral = c.Slots[1].Sealed, c.Slots[1].Ephemeral },
		"truncated": func(c *Table) { c.Slots[0].Sealed = c.Slots[0].Sealed[:10] },
	} {
		c, _ := ParseTable(tab.Marshal())
		change(c)
		parsed, err := ParseTable(c.Marshal())
		if err != nil {
			continue
		}
		if got, _, err := parsed.Open(node); err == nil {
			t.Errorf("%s: opened, %v", name, got.IDs())
		}
	}
	for name, raw := range map[string]string{
		"format":       `{"format":2,"current":"a","masters":["a"]}`,
		"unsorted":     `{"format":1,"current":"a","masters":["b","a"]}`,
		"no current":   `{"format":1,"current":"c","masters":["a","b"]}`,
		"twice":        `{"format":1,"current":"a","masters":["a","a"]}`,
		"short keys":   `{"format":1,"current":"a","masters":["a"],"slots":[{"id":"1","kind":"node","public":"AA==","ephemeral":"AA=="}]}`,
		"unknown kind": `{"format":1,"current":"a","masters":["a"],"slots":[{"id":"1","kind":"tpm"}]}`,
	} {
		if _, err := ParseTable([]byte(raw)); !errors.Is(err, ErrSlotTable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestSlotsReseal: a reseal puts new masters in every slot, each still
// opened by its own unlocker, and drops legacy marks of masters gone.
func TestSlotsReseal(t *testing.T) {
	m := twoMasters()
	tab, node, recovery, pass := slotTable(t, m)
	ids := m.IDs()
	tab.Legacy = []string{ids[0], ids[1]}
	fresh := GenerateKey()
	n := Masters{ids[1]: m[ids[1]], Fingerprint(fresh): fresh}
	if err := tab.Reseal(n, Fingerprint(fresh)); err != nil {
		t.Fatal(err)
	}
	if tab.Current != Fingerprint(fresh) || len(tab.Legacy) != 1 || tab.Legacy[0] != ids[1] {
		t.Fatalf("after reseal: current %s, legacy %v", tab.Current, tab.Legacy)
	}
	for _, key := range [][]byte{node, recovery} {
		got, _, err := tab.Open(key)
		if err != nil {
			t.Fatal(err)
		}
		sameMasters(t, got, n)
	}
	got, _, err := tab.OpenPassphrase(pass)
	if err != nil {
		t.Fatal(err)
	}
	sameMasters(t, got, n)
	if err := tab.Reseal(m, Fingerprint(fresh)); err == nil {
		t.Error("resealed with a current master not among them")
	}
	if _, err := tab.AddSlot(SlotRecovery, "", tab.Slots[1].Public, nil, m, time.Now()); err == nil {
		t.Error("sealed masters other than the table's")
	}
}

func TestRecoveryKeyText(t *testing.T) {
	key, text := NewRecoveryKey()
	if !strings.HasPrefix(text, "TDRK1-") {
		t.Fatalf("text %q", text)
	}
	for name, typed := range map[string]string{
		"as given":    text,
		"lower case":  strings.ToLower(text),
		"spaced":      " " + strings.ReplaceAll(text, "-", " ") + "\n",
		"no dashes":   strings.ReplaceAll(text, "-", ""),
		"look-alikes": "TDRK1" + strings.NewReplacer("O", "0", "I", "1", "B", "8").Replace(strings.TrimPrefix(text, "TDRK1")),
	} {
		got, err := ParseRecoveryKey(typed)
		if err != nil || !bytes.Equal(got, key) {
			t.Errorf("%s: %v", name, err)
		}
	}
	i := len("TDRK1-") + 3
	typo := []byte(text)
	if typo[i] == 'A' {
		typo[i] = 'C'
	} else {
		typo[i] = 'A'
	}
	for name, typed := range map[string]string{
		"a typo":    string(typo),
		"truncated": text[:len(text)-5],
		"no prefix": strings.TrimPrefix(text, "TDRK1-"),
		"hex":       strings.Repeat("ab", 32),
	} {
		if _, err := ParseRecoveryKey(typed); !errors.Is(err, ErrRecoveryKey) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestServiceTokenText: a service account's token reads back as typed or
// pasted; a recovery key is not one, nor one a service token.
func TestServiceTokenText(t *testing.T) {
	key, text := NewServiceToken()
	if !strings.HasPrefix(text, "TDSA1-") {
		t.Fatalf("text %q", text)
	}
	for _, typed := range []string{text, strings.ToLower(text), " " + text + "\n", strings.ReplaceAll(text, "-", "")} {
		if got, err := ParseServiceToken(typed); err != nil || !bytes.Equal(got, key) {
			t.Errorf("%q: %v", typed, err)
		}
	}
	_, rk := NewRecoveryKey()
	if _, err := ParseServiceToken(rk); !errors.Is(err, ErrServiceToken) {
		t.Errorf("a recovery key as a token: %v", err)
	}
	if _, err := ParseRecoveryKey(text); !errors.Is(err, ErrRecoveryKey) {
		t.Errorf("a token as a recovery key: %v", err)
	}
	if _, err := ParseServiceToken(text[:len(text)-3]); !errors.Is(err, ErrServiceToken) {
		t.Errorf("truncated: %v", err)
	}
}

// TestSlotsMAC: the current master vouches for the table's recovery keys
// and passphrases; any change to them shows, a node slot's does not.
func TestSlotsMAC(t *testing.T) {
	m := twoMasters()
	tab, _, _, _ := slotTable(t, m)
	tab.Legacy = []string{}
	if err := tab.Sign(m); err != nil {
		t.Fatal(err)
	}
	stored, err := ParseTable(tab.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.Verify(m); err != nil {
		t.Fatalf("as stored: %v", err)
	}
	if err := stored.Offline().Verify(m); err != nil {
		t.Fatalf("offline copy: %v", err)
	}
	stored.Slots[0].Label = "this node"
	if err := stored.Verify(m); err != nil {
		t.Fatalf("a node slot's label: %v", err)
	}
	for name, change := range map[string]func(c *Table){
		"a label":      func(c *Table) { c.Slots[1].Label = "mine" },
		"a public key": func(c *Table) { c.Slots[1].Public = c.Slots[0].Public },
		"a slot added": func(c *Table) { s := c.Slots[1]; s.ID = "00000001"; c.Slots = append(c.Slots, s) },
		"a slot gone":  func(c *Table) { c.Slots = c.Slots[:2] },
		"legacy":       func(c *Table) { c.Legacy = []string{c.Current} },
		"another key":  func(c *Table) { c.Sign(Masters{c.Current: GenerateKey()}) },
	} {
		c, _ := ParseTable(tab.Marshal())
		change(c)
		if err := c.Verify(m); !errors.Is(err, ErrTampered) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
