package server

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

func init() {
	// Argon2id at a cost tests can afford.
	keys.PassphraseKDF = keys.KDF{Time: 1, Memory: 1024, Threads: 1}
}

// withKeeper keeps the server's master keys in key slots in its data
// directory (ADR-0044), as tritond does.
func withKeeper(t *testing.T) func(*Config) {
	return func(c *Config) {
		k, err := keys.OpenKeeper(keys.KeeperOptions{Dir: c.DataDir, Logger: c.Logger})
		if err != nil {
			t.Fatal(err)
		}
		c.Keeper = k
	}
}

// mistype changes one character of a recovery key.
func mistype(text string) string {
	b := []byte(text)
	i := len(b) - 1
	if b[i] == 'Q' {
		b[i] = 'R'
	} else {
		b[i] = 'Q'
	}
	return string(b)
}

// TestKeySlots: an administrator adds and removes recovery keys and
// passphrases, proving it is them again; this node's slot and the last way
// in stay; the pool's copy follows each change, and a missed one goes with
// the next snapshot.
func TestKeySlots(t *testing.T) {
	if _, err := newFixture(t).s.Keys(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("without key slots: %v", err)
	}
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	st, err := x.s.Keys(ctx)
	if err != nil || st.Current == "" || st.Legacy || len(st.Older) != 0 || len(st.Slots) != 1 || st.Slots[0].Kind != keys.SlotNode || !st.Saved {
		t.Fatalf("a fresh node: %+v, %v", st, err)
	}
	node := st.Slots[0].ID
	if _, err := x.s.AddRecoveryKey(ctx, tok, "wrong one!", ""); !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := x.s.AddRecoveryKey(ctx, "made-up", "correct horse", ""); !errors.Is(err, ErrDenied) {
		t.Fatalf("no session: %v", err)
	}
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", strings.Repeat("x", 65)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a long label: %v", err)
	}
	x.pool(1)
	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "  in the safe ")
	if err != nil || !strings.HasPrefix(rk.Key, "TDRK1-") || rk.Slot.Kind != keys.SlotRecovery || rk.Slot.Label != "in the safe" || !rk.Saved {
		t.Fatalf("AddRecoveryKey = %+v, %v", rk, err)
	}
	if _, err := x.s.AddPassphrase(ctx, tok, "correct horse", "", "too short"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a short passphrase: %v", err)
	}
	if _, err := x.s.AddPassphrase(ctx, tok, "wrong one!", "", "a long enough passphrase"); !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong password: %v", err)
	}
	ps, err := x.s.AddPassphrase(ctx, tok, "correct horse", "family", "a long enough passphrase")
	if err != nil || ps.Kind != keys.SlotPassphrase {
		t.Fatalf("AddPassphrase = %+v, %v", ps, err)
	}

	// The pool's copy has them, less this node's slot.
	cloud := func() *keys.Table {
		t.Helper()
		_, raw, err := x.s.store.current().ReadKeys(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tab, err := keys.ParseTable(raw)
		if err != nil {
			t.Fatal(err)
		}
		return tab
	}
	if tab := cloud(); len(tab.Slots) != 2 || tab.Slots[0].ID != rk.Slot.ID || tab.Slots[1].ID != ps.ID {
		t.Fatalf("the pool's copy = %+v", tab.Slots)
	}

	if err := x.s.RemoveKeySlot(ctx, tok, "correct horse", node); !errors.Is(err, ErrConflict) {
		t.Fatalf("removing this node's slot: %v", err)
	}
	if err := x.s.RemoveKeySlot(ctx, tok, "correct horse", "00000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing no slot: %v", err)
	}
	if err := x.s.RemoveKeySlot(ctx, tok, "wrong one!", rk.Slot.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong password: %v", err)
	}
	if err := x.s.RemoveKeySlot(ctx, tok, "correct horse", rk.Slot.ID); err != nil {
		t.Fatal(err)
	}
	if err := x.s.RemoveKeySlot(ctx, tok, "correct horse", ps.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("removing the last way in: %v", err)
	}
	if tab := cloud(); len(tab.Slots) != 1 || tab.Slots[0].ID != ps.ID {
		t.Fatalf("the pool's copy after a removal = %+v", tab.Slots)
	}

	// A change the clouds missed shows, and goes with the next snapshot.
	x.s.setSetting(ctx, keysSaved, []byte("someone else's 1"))
	if st, _ := x.s.Keys(ctx); st.Saved {
		t.Fatal("saved, by another pool's record")
	}
	if err := x.s.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := x.s.Keys(ctx); !st.Saved {
		t.Fatal("not saved after a snapshot")
	}

	// They last: a restart opens the same slots.
	k, err := keys.OpenKeeper(keys.KeeperOptions{Dir: x.cfg.DataDir})
	if err != nil {
		t.Fatal(err)
	}
	x.cfg.Keeper = k
	x.reopen()
	again, err := x.s.Keys(ctx)
	if err != nil || again.Current != st.Current || len(again.Slots) != 2 {
		t.Fatalf("after a restart: %+v, %v", again, err)
	}
}

// keySlotPool makes a pool on node a over three folders, with a file, a
// recovery key and a passphrase, and closes a: the machine is lost.
func keySlotPool(t *testing.T) (dirs []string, recovery, passphrase string, a KeyStatus, photo []byte) {
	t.Helper()
	c := &clock{t: time.Now().UTC()}
	cfg := testConfig(t, nil, t.TempDir(), c)
	withKeeper(t)(&cfg)
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, _ := s.Setup(ctx, "admin", "correct horse")
	for _, n := range []string{"d1", "d2", "d3"} {
		dir := t.TempDir()
		dirs = append(dirs, dir)
		if _, err := s.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dir}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreatePool(ctx, "family", []string{"d1", "d2", "d3"}); err != nil {
		t.Fatal(err)
	}
	s.CreateVolume(ctx, "photos", "parity", 0)
	v, _ := s.Volume(ctx, "photos")
	photo = bytes.Repeat([]byte{1, 2, 3, 4, 5}, 1000)
	if err := v.WriteFile(ctx, "beach.jpg", photo, 0o644); err != nil {
		t.Fatal(err)
	}
	rk, err := s.AddRecoveryKey(ctx, tok, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	passphrase = "a long enough passphrase"
	if _, err := s.AddPassphrase(ctx, tok, "correct horse", "", passphrase); err != nil {
		t.Fatal(err)
	}
	a, _ = s.Keys(ctx)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dirs, rk.Key, passphrase, a, photo
}

// newMachine is a fresh node, with key slots of its own, and the pool's
// accounts registered.
func newMachine(t *testing.T, dirs []string, tweak ...func(*Config)) *fixture {
	t.Helper()
	x := newFixture(t, append(tweak, withKeeper(t))...)
	x.admin()
	for i, n := range []string{"d1", "d2", "d3"} {
		if _, err := x.s.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dirs[i]}}); err != nil {
			t.Fatal(err)
		}
	}
	return x
}

func readPhoto(t *testing.T, s *Server, want []byte) {
	t.Helper()
	v, err := s.Volume(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.ReadFile(ctx, "beach.jpg"); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the imported file: %v", err)
	}
}

var accounts3 = []string{"d1", "d2", "d3"}

// TestImportWithKeySlots: a new machine imports the pool with its recovery
// key, or with a passphrase, and nothing else of the old one; the pool's
// master keys and its recovery keys and passphrases become its own.
func TestImportWithKeySlots(t *testing.T) {
	dirs, recovery, passphrase, a, photo := keySlotPool(t)

	b := newMachine(t, dirs)
	found, err := b.s.ScanPools(ctx, accounts3)
	if err != nil || len(found) != 1 || found[0].Keys != "slots" || !slices.Equal(found[0].Unlock, []string{keys.SlotRecovery, keys.SlotPassphrase}) {
		t.Fatalf("ScanPools = %+v, %v", found, err)
	}
	for name, secret := range map[string]string{
		"nothing":            "",
		"a mistyped key":     mistype(recovery),
		"another passphrase": "not the passphrase at all",
		"another's key":      strings.Repeat("ab", 32),
	} {
		if _, err := b.s.ImportPool(ctx, "", accounts3, secret); !errors.Is(err, ErrDenied) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := b.s.ImportPool(ctx, "", accounts3, mistype(recovery)); err == nil || !strings.Contains(err.Error(), "mistyped") {
		t.Fatalf("a mistyped key: %v", err)
	}
	if _, err := b.s.FS(); !errors.Is(err, ErrNoPool) {
		t.Fatal("a failed import left a pool behind")
	}
	own, _ := b.s.Keys(ctx)
	if _, err := b.s.ImportPool(ctx, "", accounts3, " "+strings.ToLower(recovery)+"\n"); err != nil {
		t.Fatal(err)
	}
	readPhoto(t, b.s, photo)
	st, err := b.s.Keys(ctx)
	if err != nil || st.Current != a.Current || !slices.Equal(st.Older, []string{own.Current}) || len(st.Slots) != 3 || !st.Saved || st.Legacy {
		t.Fatalf("keys after the import: %+v, %v", st, err)
	}
	// After a restart, the node's own key opens them.
	k, err := keys.OpenKeeper(keys.KeeperOptions{Dir: b.cfg.DataDir})
	if err != nil {
		t.Fatal(err)
	}
	b.cfg.Keeper = k
	b.reopen()
	readPhoto(t, b.s, photo)

	// Another machine, with the passphrase.
	c := newMachine(t, dirs)
	if _, err := c.s.ImportPool(ctx, "", accounts3, passphrase); err != nil {
		t.Fatal(err)
	}
	readPhoto(t, c.s, photo)
}

// TestImportHeldKeys: a node holding the pool's master keys -- its key
// files restored from a backup -- imports it without a secret, and takes
// on its recovery keys and passphrases.
func TestImportHeldKeys(t *testing.T) {
	c := &clock{t: time.Now().UTC()}
	dataDir := t.TempDir()
	cfg := testConfig(t, nil, dataDir, c)
	withKeeper(t)(&cfg)
	a, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, _ := a.Setup(ctx, "admin", "correct horse")
	var dirs []string
	for _, n := range accounts3 {
		dir := t.TempDir()
		dirs = append(dirs, dir)
		a.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dir}})
	}
	if err := a.CreatePool(ctx, "family", accounts3); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddRecoveryKey(ctx, tok, "correct horse", "kept"); err != nil {
		t.Fatal(err)
	}
	a.Close()

	b := newMachine(t, dirs, func(c *Config) {
		for _, f := range []string{keys.TableFile, keys.NodeKeyFile} {
			raw, err := os.ReadFile(filepath.Join(dataDir, f))
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(c.DataDir, f), raw, 0o600)
		}
	})
	if found, _ := b.s.ScanPools(ctx, accounts3); len(found) != 1 || found[0].Keys != "held" {
		t.Fatalf("ScanPools = %+v", found)
	}
	if _, err := b.s.ImportPool(ctx, "", accounts3, ""); err != nil {
		t.Fatal(err)
	}
	if st, _ := b.s.Keys(ctx); len(st.Slots) != 2 || st.Slots[1].Label != "kept" || !st.Saved {
		t.Fatalf("keys after the import: %+v", st)
	}
}

// TestImportLegacyPool: a pool from before key slots is imported with the
// key file of then; its master is marked legacy, and the pool's copy of the
// slots is made.
func TestImportLegacyPool(t *testing.T) {
	old := bytes.Repeat([]byte{7}, 32)
	w, _ := keys.NewLocal("", old)
	ring, _ := keys.NewRing(w)
	c := &clock{t: time.Now().UTC()}
	a, err := Open(ctx, testConfig(t, ring, t.TempDir(), c))
	if err != nil {
		t.Fatal(err)
	}
	a.Setup(ctx, "admin", "correct horse")
	var dirs []string
	for _, n := range accounts3 {
		dir := t.TempDir()
		dirs = append(dirs, dir)
		a.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dir}})
	}
	if err := a.CreatePool(ctx, "family", accounts3); err != nil {
		t.Fatal(err)
	}
	a.CreateVolume(ctx, "photos", "parity", 0)
	v, _ := a.Volume(ctx, "photos")
	photo := []byte("from before key slots")
	v.WriteFile(ctx, "beach.jpg", photo, 0o644)
	a.Close()

	b := newMachine(t, dirs)
	if found, _ := b.s.ScanPools(ctx, accounts3); len(found) != 1 || found[0].Keys != "legacy" {
		t.Fatalf("ScanPools = %+v", found)
	}
	if _, err := b.s.ImportPool(ctx, "", accounts3, ""); !errors.Is(err, ErrDenied) {
		t.Fatalf("without the key: %v", err)
	}
	if _, err := b.s.ImportPool(ctx, "", accounts3, "TDRK1-AAAA"); !errors.Is(err, ErrDenied) {
		t.Fatalf("with a recovery key: %v", err)
	}
	if _, err := b.s.ImportPool(ctx, "", accounts3, hex.EncodeToString(old)+"\n"); err != nil {
		t.Fatal(err)
	}
	readPhoto(t, b.s, photo)
	st, _ := b.s.Keys(ctx)
	if st.Current != keys.Fingerprint(old) || !st.Legacy || !st.Saved {
		t.Fatalf("keys after the import: %+v", st)
	}
	if found, _ := b.s.ScanPools(ctx, accounts3); len(found) != 1 || found[0].Keys != "held" {
		t.Fatalf("ScanPools after = %+v", found)
	}
}

// TestImportTamperedSlots: someone with write access to the clouds, but
// no key, adds a slot of their own to the pool's copy, hoping an import
// seals the master keys into it. The import refuses the table.
func TestImportTamperedSlots(t *testing.T) {
	dirs, recovery, _, _, _ := keySlotPool(t)
	b := newMachine(t, dirs)
	rows, err := b.s.selectAccounts(ctx, accounts3)
	if err != nil {
		t.Fatal(err)
	}
	_, backends, err := b.s.backendsFor(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	found, _ := b.s.ScanPools(ctx, accounts3)
	vault := pool.NewVault(found[0].ID, backends)
	gen, raw, err := vault.ReadKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tab, _ := keys.ParseTable(raw)
	theirs, _ := keys.NewRecoveryKey()
	pub, _ := keys.PublicKey(theirs)
	fake := keys.Masters{}
	for _, id := range tab.Masters {
		fake[id] = keys.GenerateKey()
	}
	if _, err := tab.AddSlot(keys.SlotRecovery, "", pub, nil, fake, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := vault.WriteKeys(ctx, gen+1, tab.Marshal()); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.ImportPool(ctx, "", accounts3, recovery); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "changed by someone") {
		t.Fatalf("import of a tampered table: %v", err)
	}
	if _, err := b.s.FS(); !errors.Is(err, ErrNoPool) {
		t.Fatal("a refused import left a pool behind")
	}
}
