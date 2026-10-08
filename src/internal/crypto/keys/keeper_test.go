package keys

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openKeeper(t *testing.T, dir, uri string) *Keeper {
	t.Helper()
	k, err := OpenKeeper(KeeperOptions{Dir: dir, KeyURI: uri})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// sealWith wraps a data key with a ring and returns a check that another
// ring unwraps it.
func sealWith(t *testing.T, r *Ring) func(*testing.T, *Ring) {
	t.Helper()
	dek := GenerateKey()
	id, wrapped, err := r.Wrap(context.Background(), dek, []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	return func(t *testing.T, r *Ring) {
		t.Helper()
		got, err := r.Unwrap(context.Background(), id, wrapped, []byte("aad"))
		if err != nil || !bytes.Equal(got, dek) {
			t.Fatalf("unwrap with %s: %v", id, err)
		}
	}
}

func writeKey(t *testing.T, path string, key []byte) {
	t.Helper()
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestKeeperFresh: a first start makes a master key and a node slot whose
// key file opens it again.
func TestKeeperFresh(t *testing.T) {
	dir := t.TempDir()
	k := openKeeper(t, dir, "")
	st := k.Status()
	if len(st.Slots) != 1 || st.Slots[0].Kind != SlotNode || len(st.Masters) != 1 || st.Current != st.Masters[0] || len(st.Legacy) != 0 || st.Generation != 1 {
		t.Fatalf("status %+v", st)
	}
	node, err := readKeyFile(filepath.Join(dir, NodeKeyFile))
	if err != nil || node == nil {
		t.Fatalf("key file: %v", err)
	}
	if Fingerprint(node) == st.Current {
		t.Fatal("the key file is the master key")
	}
	check := sealWith(t, k.Ring())
	again := openKeeper(t, dir, "")
	if again.Ring().Current() != st.Current {
		t.Fatalf("reopened with %s", again.Ring().Current())
	}
	check(t, again.Ring())
	if raw, _ := os.ReadFile(filepath.Join(dir, TableFile)); bytes.Contains(raw, node) || strings.Contains(string(raw), hex.EncodeToString(node)) {
		t.Fatal("the table holds the key file")
	}
}

// TestKeeperMigrates: a node's key file from before key slots becomes the
// master key -- what it sealed still opens -- and the node gets a new key
// file. With TD_KEK naming the key, the key stays where it is and opens
// the node slot.
func TestKeeperMigrates(t *testing.T) {
	t.Run("own key file", func(t *testing.T) {
		dir := t.TempDir()
		old := GenerateKey()
		writeKey(t, filepath.Join(dir, NodeKeyFile), old)
		before, _ := NewLocal("", old)
		ring, _ := NewRing(before)
		check := sealWith(t, ring)

		k := openKeeper(t, dir, "")
		st := k.Status()
		if st.Current != Fingerprint(old) || !slices.Equal(st.Legacy, []string{Fingerprint(old)}) {
			t.Fatalf("status %+v", st)
		}
		check(t, k.Ring())
		if now, _ := readKeyFile(filepath.Join(dir, NodeKeyFile)); bytes.Equal(now, old) || now == nil {
			t.Fatal("the key file was kept")
		}
		check(t, openKeeper(t, dir, "").Ring())
	})
	t.Run("TD_KEK", func(t *testing.T) {
		dir, elsewhere := t.TempDir(), t.TempDir()
		old := GenerateKey()
		path := filepath.Join(elsewhere, "kek.key")
		writeKey(t, path, old)
		uri := "local://" + filepath.ToSlash(path) + "?id=kek-2026"
		before, _ := NewLocal("kek-2026", old)
		ring, _ := NewRing(before)
		check := sealWith(t, ring)

		k := openKeeper(t, dir, uri)
		if st := k.Status(); st.Current != "kek-2026" || len(st.Slots) != 1 {
			t.Fatalf("status %+v", st)
		}
		check(t, k.Ring())
		if _, err := os.Stat(filepath.Join(dir, NodeKeyFile)); err == nil {
			t.Fatal("a key file was made in the data directory")
		}
		if now, _ := readKeyFile(path); !bytes.Equal(now, old) {
			t.Fatal("TD_KEK's key file changed")
		}
		check(t, openKeeper(t, dir, uri).Ring())
	})
	t.Run("env", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TD_TEST_NODE_KEY", hex.EncodeToString(GenerateKey()))
		k := openKeeper(t, dir, "env://TD_TEST_NODE_KEY")
		check := sealWith(t, k.Ring())
		check(t, openKeeper(t, dir, "env://TD_TEST_NODE_KEY").Ring())
		t.Setenv("TD_TEST_NODE_KEY", hex.EncodeToString(GenerateKey()))
		if _, err := OpenKeeper(KeeperOptions{Dir: dir, KeyURI: "env://TD_TEST_NODE_KEY"}); !errors.Is(err, ErrNoSlot) {
			t.Fatalf("another key: %v", err)
		}
	})
	t.Run("other schemes", func(t *testing.T) {
		if _, err := OpenKeeper(KeeperOptions{Dir: t.TempDir(), KeyURI: "vault://x"}); err == nil {
			t.Fatal("opened with vault://")
		}
	})
}

// TestKeeperInterrupted: a first start stopped after the table was written
// but before the new key file was put in place is finished by the next.
func TestKeeperInterrupted(t *testing.T) {
	for _, migrating := range []bool{false, true} {
		dir := t.TempDir()
		keyPath := filepath.Join(dir, NodeKeyFile)
		var old []byte
		if migrating {
			old = GenerateKey()
			writeKey(t, keyPath, old)
		}
		k := openKeeper(t, dir, "")
		check := sealWith(t, k.Ring())
		if err := os.Rename(keyPath, keyPath+".new"); err != nil {
			t.Fatal(err)
		}
		if migrating {
			writeKey(t, keyPath, old)
		}
		check(t, openKeeper(t, dir, "").Ring())
		if _, err := os.Stat(keyPath + ".new"); err == nil {
			t.Errorf("migrating %v: the new key file stayed aside", migrating)
		}
	}
	// Without its key file the node starts locked (ADR-0049), and a
	// recovery key unlocks it.
	dir := t.TempDir()
	k := openKeeper(t, dir, "")
	check := sealWith(t, k.Ring())
	text, _, err := k.AddRecovery("")
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, NodeKeyFile))
	k, err = OpenKeeper(KeeperOptions{Dir: dir})
	if err != nil || !k.Locked() || !k.Status().Locked {
		t.Fatalf("without the key file: %v", err)
	}
	if _, _, err := k.Ring().Wrap(context.Background(), []byte("x"), nil); !errors.Is(err, ErrLocked) {
		t.Fatalf("wrapping while locked: %v", err)
	}
	if _, err := k.UnlockSecret(text); err != nil || k.Locked() {
		t.Fatalf("unlocking with the recovery key: %v", err)
	}
	check(t, k.Ring())
}

// TestKeeperSlots: recovery keys and passphrases are added and removed,
// each change a generation saved; this node's slot and the last way in
// from elsewhere stay.
func TestKeeperSlots(t *testing.T) {
	dir := t.TempDir()
	k := openKeeper(t, dir, "")
	node := k.Status().Slots[0].ID
	if err := k.Remove(node); !errors.Is(err, ErrSlotRule) {
		t.Fatalf("removed the node slot: %v", err)
	}
	text, rec, err := k.AddRecovery("safe")
	if err != nil || rec.Kind != SlotRecovery || rec.Label != "safe" {
		t.Fatalf("recovery: %+v, %v", rec, err)
	}
	if _, err := k.AddPassphrase("", "too short"); err == nil {
		t.Fatal("took a short passphrase")
	}
	pass, err := k.AddPassphrase("family", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if g := k.Status().Generation; g != 3 {
		t.Fatalf("generation %d after two changes", g)
	}
	raw, gen := k.Offline()
	off, err := ParseTable(raw)
	if err != nil || gen != 3 || len(off.Slots) != 2 {
		t.Fatalf("offline: %d slots, generation %d, %v", len(off.Slots), gen, err)
	}
	key, _ := ParseRecoveryKey(text)
	if _, _, err := off.Open(key); err != nil {
		t.Fatalf("the recovery key: %v", err)
	}
	if strings.Contains(string(raw), text) || bytes.Contains(raw, key) {
		t.Fatal("the recovery key is stored")
	}
	if err := k.Remove(rec.ID); err != nil {
		t.Fatal(err)
	}
	if err := k.Remove(pass.ID); !errors.Is(err, ErrSlotRule) {
		t.Fatalf("removed the last way in: %v", err)
	}
	if err := k.Remove("nope"); err == nil {
		t.Fatal("removed a slot not there")
	}
	again := openKeeper(t, dir, "")
	if st := again.Status(); len(st.Slots) != 2 || st.Generation != 4 {
		t.Fatalf("reopened: %+v", st)
	}
}

// TestKeeperAdopt: a new node opens a pool's slot table from the clouds
// with a recovery key or passphrase, holds its masters for the import, and
// adopts them: the pool's master wraps, the node's own still unwraps, and
// the pool's recovery keys open this node's table too.
func TestKeeperAdopt(t *testing.T) {
	old := openKeeper(t, t.TempDir(), "")
	text, _, err := old.AddRecovery("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.AddPassphrase("", "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	pooled := sealWith(t, old.Ring())
	raw, _ := old.Offline()

	for name, secret := range map[string]string{"recovery key": text, "passphrase": "correct horse battery staple"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			k := openKeeper(t, dir, "")
			own := sealWith(t, k.Ring())
			u, err := Unlock(raw, secret)
			if err != nil {
				t.Fatal(err)
			}
			if err := k.Hold(u); err != nil {
				t.Fatal(err)
			}
			pooled(t, k.Ring())
			if k.Ring().Current() == old.Ring().Current() {
				t.Fatal("held masters wrap before adoption")
			}
			if err := k.Adopt(u); err != nil {
				t.Fatal(err)
			}
			st := k.Status()
			if st.Current != old.Ring().Current() || len(st.Masters) != 2 || len(st.Slots) != 3 {
				t.Fatalf("adopted: %+v", st)
			}
			again := openKeeper(t, dir, "")
			pooled(t, again.Ring())
			own(t, again.Ring())
			raw2, _ := again.Offline()
			if _, err := Unlock(raw2, text); err != nil {
				t.Fatalf("the pool's recovery key on the new node's table: %v", err)
			}
		})
	}
	for name, secret := range map[string]string{
		"another recovery key": func() string { _, s := NewRecoveryKey(); return s }(),
		"another passphrase":   "incorrect horse battery staple",
		"a mistyped key":       mistype(text),
		"another key file":     hex.EncodeToString(GenerateKey()),
	} {
		if _, err := Unlock(raw, secret); err == nil {
			t.Errorf("%s unlocked the pool", name)
		}
	}
	if _, err := Unlock(raw, mistype(text)); !errors.Is(err, ErrRecoveryKey) {
		t.Errorf("a mistyped recovery key: %v", err)
	}
}

// mistype changes a recovery key's last character.
func mistype(text string) string {
	c := byte('Q')
	if text[len(text)-1] == c {
		c = 'R'
	}
	return text[:len(text)-1] + string(c)
}

// TestKeeperAdoptLegacy: a pool from before key slots has no table in the
// clouds; the recovery file downloaded then is its master key.
func TestKeeperAdoptLegacy(t *testing.T) {
	master := GenerateKey()
	w, _ := NewLocal("", master)
	r, _ := NewRing(w)
	pooled := sealWith(t, r)
	k := openKeeper(t, t.TempDir(), "")
	if _, err := Unlock(nil, "not a key"); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("legacy pool, no key: %v", err)
	}
	u, err := Unlock(nil, hex.EncodeToString(master)+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Adopt(u); err != nil {
		t.Fatal(err)
	}
	pooled(t, k.Ring())
	if st := k.Status(); st.Current != Fingerprint(master) || !slices.Contains(st.Legacy, Fingerprint(master)) {
		t.Fatalf("status %+v", st)
	}
}

// TestKeeperAdoptTampered: a recovery key slipped into a pool's slot table
// by someone able to write to a cloud is refused, whatever unlocks it.
func TestKeeperAdoptTampered(t *testing.T) {
	old := openKeeper(t, t.TempDir(), "")
	text, _, err := old.AddRecovery("")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := old.Offline()
	tab, _ := ParseTable(raw)
	theirs, _ := NewRecoveryKey()
	pub, _ := PublicKey(theirs)
	tab.Slots = append(tab.Slots, Slot{ID: "beef0001", Kind: SlotRecovery, Created: time.Now(), Public: pub, Ephemeral: pub, Sealed: make([]byte, 40)})
	bad := tab.Marshal()
	if _, err := Unlock(bad, text); !errors.Is(err, ErrTampered) {
		t.Fatalf("unlocked a changed table: %v", err)
	}
	if _, ok, err := old.Held(bad); ok || !errors.Is(err, ErrTampered) {
		t.Fatalf("held a changed table: %v, %v", ok, err)
	}
	if u, ok, err := old.Held(raw); !ok || err != nil || len(u.Slots) != 1 {
		t.Fatalf("held its own table: %+v, %v, %v", u, ok, err)
	}
	if _, ok, err := openKeeper(t, t.TempDir(), "").Held(raw); ok || err != nil {
		t.Fatalf("another node held it: %v, %v", ok, err)
	}
	// Changed on the node itself: it does not start.
	dir := t.TempDir()
	k := openKeeper(t, dir, "")
	k.AddRecovery("")
	path := filepath.Join(dir, TableFile)
	local, _ := os.ReadFile(path)
	lt, _ := ParseTable(local)
	lt.Slots[1].Public = pub
	os.WriteFile(path, lt.Marshal(), 0o600)
	if _, err := OpenKeeper(KeeperOptions{Dir: dir}); !errors.Is(err, ErrTampered) {
		t.Fatalf("started with a changed table: %v", err)
	}
}

// TestKeeperRotation: a new master key goes into every slot beside the old,
// becomes current, and then the old one is retired: the slots, the node's
// key file and the recovery key all open the new one only, and the ring
// still unwraps what the old wrapped until a restart.
func TestKeeperRotation(t *testing.T) {
	dir := t.TempDir()
	k := openKeeper(t, dir, "")
	text, _, err := k.AddRecovery("")
	if err != nil {
		t.Fatal(err)
	}
	old := k.Status().Current
	check := sealWith(t, k.Ring())
	id, err := k.AddMaster()
	if err != nil || id == old {
		t.Fatalf("AddMaster = %s, %v", id, err)
	}
	if st := k.Status(); st.Current != old || len(st.Masters) != 2 || k.Ring().Current() != old || !k.Ring().Has(id) {
		t.Fatalf("after AddMaster: %+v, ring %s", st, k.Ring().Current())
	}
	if err := k.SetCurrent("local-nope"); !errors.Is(err, ErrUnknownKEK) {
		t.Fatalf("SetCurrent of no master: %v", err)
	}
	if err := k.SetCurrent(id); err != nil {
		t.Fatal(err)
	}
	if st := k.Status(); st.Current != id || k.Ring().Current() != id {
		t.Fatalf("after SetCurrent: %+v", st)
	}
	// A restart part way finds both, the new one current.
	if again := openKeeper(t, dir, ""); again.Ring().Current() != id || !again.Ring().Has(old) {
		t.Fatal("a restart before retiring lost a master")
	}
	gone, err := k.Retire()
	if err != nil || !slices.Equal(gone, []string{old}) {
		t.Fatalf("Retire = %v, %v", gone, err)
	}
	if st := k.Status(); len(st.Masters) != 1 || st.Masters[0] != id {
		t.Fatalf("after Retire: %+v", st)
	}
	check(t, k.Ring()) // still held until a restart
	if again, _ := k.Retire(); again != nil {
		t.Fatalf("retired again: %v", again)
	}
	raw, _ := k.Offline()
	key, _ := ParseRecoveryKey(text)
	u, err := Unlock(raw, text)
	if err != nil || len(u.Masters) != 1 || u.Current != id {
		t.Fatalf("the recovery key after Retire: %+v, %v", u, err)
	}
	tab, _ := ParseTable(raw)
	if m, _, err := tab.Open(key); err != nil || m[old] != nil {
		t.Fatalf("the old master is still sealed: %v", err)
	}
	again := openKeeper(t, dir, "")
	if again.Ring().Has(old) || again.Ring().Current() != id {
		t.Fatal("a restart after retiring still holds the old master")
	}
}

// TestKeeperRetiresLegacy: retiring the master that was a node's key file
// from before key slots clears the legacy mark.
func TestKeeperRetiresLegacy(t *testing.T) {
	dir := t.TempDir()
	writeKey(t, filepath.Join(dir, NodeKeyFile), GenerateKey())
	k := openKeeper(t, dir, "")
	if len(k.Status().Legacy) != 1 {
		t.Fatal("not legacy")
	}
	id, _ := k.AddMaster()
	k.SetCurrent(id)
	if len(k.Status().Legacy) != 1 {
		t.Fatal("the legacy mark went before retiring")
	}
	k.Retire()
	if st := k.Status(); len(st.Legacy) != 0 || st.Current != id {
		t.Fatalf("after Retire: %+v", st)
	}
}

// TestKeeperHolders: the recovery key and passphrase slots' public keys,
// for sealing private volumes' keys, and the private key a recovery key or
// passphrase makes for its slot (ADR-0045).
func TestKeeperHolders(t *testing.T) {
	k := openKeeper(t, t.TempDir(), "")
	if h := k.Holders(); len(h) != 0 {
		t.Fatalf("holders with only the node slot: %+v", h)
	}
	text, rec, err := k.AddRecovery("safe")
	if err != nil {
		t.Fatal(err)
	}
	pass, err := k.AddPassphrase("family", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	h := k.Holders()
	if len(h) != 2 || h[0].Slot.ID != rec.ID || h[1].Slot.ID != pass.ID {
		t.Fatalf("holders = %+v", h)
	}
	for _, secret := range []string{text, strings.ToLower(text), "correct horse battery staple"} {
		slot, priv, err := k.SlotKey(secret)
		if err != nil {
			t.Fatalf("SlotKey: %v", err)
		}
		i := slices.IndexFunc(h, func(x Holder) bool { return x.Slot.ID == slot.ID })
		sealed, _ := SealFor(h[i].Public, []byte("volume key"), nil)
		if got, err := OpenSealed(priv, sealed, nil); err != nil || string(got) != "volume key" {
			t.Fatalf("slot %s's key opens what was sealed for it: %v", slot.ID, err)
		}
	}
	_, otherText := NewRecoveryKey()
	for _, secret := range []string{otherText, "Correct horse battery staple", ""} {
		if _, _, err := k.SlotKey(secret); !errors.Is(err, ErrNoSlot) {
			t.Fatalf("SlotKey(%q): %v", secret, err)
		}
	}
}
