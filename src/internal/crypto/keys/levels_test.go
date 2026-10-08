package keys

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// keyPair is an account's key pair, as users.key keeps its public half.
func keyPair(t *testing.T) (priv, pub []byte) {
	t.Helper()
	priv = GenerateKey()
	pub, err := PublicKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

func kinds(k *Keeper) []string {
	var out []string
	for _, s := range k.Status().Slots {
		out = append(out, s.Kind)
	}
	slices.Sort(out)
	return out
}

// TestKeeperLevels (ADR-0049): a level is refused while it would leave too
// few ways in; above Automatic the key file goes and the node starts
// locked, and only the slots the level keeps unlock it; back at Automatic
// a new key file unlocks it by itself.
func TestKeeperLevels(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, NodeKeyFile)
	k := openKeeper(t, dir, "")
	check := sealWith(t, k.Ring())
	if lvl, _ := k.Level(); lvl != "" {
		t.Fatalf("a fresh node's level: %q", lvl)
	}
	adminPriv, adminPub := keyPair(t)
	svcPriv, svcPub := keyPair(t)
	userPriv, userPub := keyPair(t)
	admin := Way{SlotAdmin, "admin", adminPub}

	for _, c := range []struct {
		level string
		ways  []Way
		why   string
	}{
		{LevelAdmin, nil, "no administrator has a password yet"},
		{LevelAdmin, []Way{admin}, "save a recovery key first"},
		{LevelNetwork, []Way{admin}, "add a Tang server first"},
		{LevelRecovery, nil, "save two recovery keys first"},
	} {
		var re RuleError
		if _, err := k.SetWays(c.level, nil, c.ways); !errors.As(err, &re) || re.Why != c.why || !errors.Is(err, ErrSlotRule) {
			t.Fatalf("%s with %d ways: %v", c.level, len(c.ways), err)
		}
	}
	if _, err := k.SetWays("high", nil, nil); err == nil {
		t.Fatal("an unknown level was taken")
	}
	text, _, err := k.AddRecovery("safe")
	if err != nil {
		t.Fatal(err)
	}
	removed, err := k.SetWays(LevelAdmin, []string{AlsoServices}, []Way{admin, {SlotService, "ci", svcPub}})
	if err != nil || !removed {
		t.Fatalf("to Administrator: removed %v, %v", removed, err)
	}
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the key file stayed: %v", err)
	}
	if lvl, also := k.Level(); lvl != LevelAdmin || !slices.Equal(also, []string{AlsoServices}) {
		t.Fatalf("level %q, also %v", lvl, also)
	}
	if got := kinds(k); !slices.Equal(got, []string{SlotAdmin, SlotRecovery, SlotService}) {
		t.Fatalf("slots: %v", got)
	}
	if h := k.Holders(); len(h) != 1 || h[0].Slot.Kind != SlotRecovery {
		t.Fatalf("private volumes' holders: %+v", h)
	}
	// The same ways again change nothing.
	if removed, err := k.SetWays(LevelAdmin, []string{AlsoServices}, []Way{admin, {SlotService, "ci", svcPub}}); err != nil || removed {
		t.Fatalf("again: removed %v, %v", removed, err)
	}

	// After a restart it is locked; each way in unlocks it, and nothing
	// else does.
	for _, priv := range [][]byte{adminPriv, svcPriv} {
		k = openKeeper(t, dir, "")
		if !k.Locked() {
			t.Fatal("not locked after a restart")
		}
		if _, err := k.Unlock(userPriv); !errors.Is(err, ErrNoSlot) || !k.Locked() {
			t.Fatalf("a key with no slot: %v", err)
		}
		s, err := k.Unlock(priv)
		if err != nil || k.Locked() || s.Kind == "" {
			t.Fatalf("unlocking: %+v, %v", s, err)
		}
		check(t, k.Ring())
	}
	k = openKeeper(t, dir, "")
	if _, err := k.UnlockSecret(text); err != nil || k.Locked() {
		t.Fatalf("with the recovery key: %v", err)
	}

	// The pool's copy has no local slot, and still opens with the recovery
	// key on another machine.
	raw, _ := k.Offline()
	off, err := ParseTable(raw)
	if err != nil || len(off.Slots) != 1 || off.Slots[0].Kind != SlotRecovery || off.LocalMAC != nil {
		t.Fatalf("the pool's copy: %+v, %v", off, err)
	}
	if _, err := Unlock(raw, text); err != nil {
		t.Fatalf("importing with the pool's copy: %v", err)
	}
	// Its MAC does not cover local slots, so an import never takes one: a
	// slot slipped into the clouds' copy is left behind.
	_, theirs := keyPair(t)
	slipped := off.Clone()
	s := off.Slots[0]
	s.ID, s.Kind, s.Label, s.Public = "0badc0de", SlotAdmin, "them", theirs
	slipped.Slots = append(slipped.Slots, s)
	u, err := Unlock(slipped.Marshal(), text)
	if err != nil || len(u.Slots) != 1 || u.Slots[0].Kind != SlotRecovery {
		t.Fatalf("a slot slipped into the pool's copy: %+v, %v", u, err)
	}

	// Taking services away removes the service account's slot.
	if removed, err := k.SetWays(LevelAdmin, nil, []Way{admin, {SlotUser, "pat", userPub}}); err != nil || !removed {
		t.Fatalf("services off, a user on: removed %v, %v", removed, err)
	}
	k = openKeeper(t, dir, "")
	if _, err := k.Unlock(svcPriv); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("a removed service account: %v", err)
	}
	if _, err := k.Unlock(userPriv); err != nil {
		t.Fatal(err)
	}

	// Recovery key only: two of them, and none of the accounts.
	if _, _, err := k.AddRecovery("second"); err != nil {
		t.Fatal(err)
	}
	if removed, err := k.SetWays(LevelRecovery, []string{AlsoUsers}, []Way{admin}); err != nil || !removed {
		t.Fatalf("to Recovery key only: %v, %v", removed, err)
	}
	if got := kinds(k); !slices.Equal(got, []string{SlotRecovery, SlotRecovery}) {
		t.Fatalf("slots at Recovery key only: %v", got)
	}
	if lvl, also := k.Level(); lvl != LevelRecovery || also != nil {
		t.Fatalf("level %q, also %v", lvl, also)
	}
	id := k.Status().Slots[0].ID
	if err := k.Remove(id); !errors.Is(err, ErrSlotRule) {
		t.Fatalf("removing one of the two recovery keys: %v", err)
	}
	k = openKeeper(t, dir, "")
	if _, err := k.Unlock(adminPriv); !errors.Is(err, ErrNoSlot) {
		t.Fatalf("an administrator at Recovery key only: %v", err)
	}
	if _, err := k.UnlockSecret(text); err != nil {
		t.Fatal(err)
	}

	// Back to Automatic: a new key file, and a restart unlocks by itself.
	if removed, err := k.SetWays(LevelAutomatic, nil, []Way{admin}); err != nil || removed {
		t.Fatalf("to Automatic: removed %v, %v", removed, err)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("no key file at Automatic: %v", err)
	}
	k = openKeeper(t, dir, "")
	if k.Locked() {
		t.Fatal("locked at Automatic")
	}
	check(t, k.Ring())
	if got := kinds(k); !slices.Equal(got, []string{SlotNode, SlotRecovery, SlotRecovery}) {
		t.Fatalf("slots at Automatic: %v", got)
	}
}

// TestKeeperLevelTampered: someone who can write to the data directory but
// has no master key can neither add a slot of their own, to have the keys
// sealed for it at the next change, nor lower the level: the next unlock
// refuses the table.
func TestKeeperLevelTampered(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, TableFile)
	k := openKeeper(t, dir, "")
	if _, _, err := k.AddRecovery(""); err != nil {
		t.Fatal(err)
	}
	adminPriv, adminPub := keyPair(t)
	if _, err := k.SetWays(LevelAdmin, nil, []Way{{SlotAdmin, "admin", adminPub}}); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, theirs := keyPair(t)
	for name, change := range map[string]func(*Table){
		"a slot of theirs": func(t *Table) {
			s := t.Slots[len(t.Slots)-1]
			s.ID, s.Label, s.Public = "0badc0de", "them", theirs
			t.Slots = append(t.Slots, s)
		},
		"the level lowered":   func(t *Table) { t.Level = LevelAutomatic },
		"the level forgotten": func(t *Table) { t.Level, t.LocalMAC = "", nil },
		"no local MAC":        func(t *Table) { t.LocalMAC = nil },
	} {
		var tb Table
		if err := json.Unmarshal(good, &tb); err != nil {
			t.Fatal(err)
		}
		change(&tb)
		if err := os.WriteFile(path, tb.Marshal(), 0o600); err != nil {
			t.Fatal(err)
		}
		k := openKeeper(t, dir, "")
		if _, err := k.Unlock(adminPriv); !errors.Is(err, ErrTampered) || !k.Locked() {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openKeeper(t, dir, "").Unlock(adminPriv); err != nil {
		t.Fatalf("the table as it was: %v", err)
	}
}

// TestKeeperLevelWithTDKEK: a key TD_KEK names unlocks the node by itself,
// so no other level is taken.
func TestKeeperLevelWithTDKEK(t *testing.T) {
	t.Setenv("TD_TEST_KEK", hex.EncodeToString(GenerateKey()))
	k := openKeeper(t, t.TempDir(), "env://TD_TEST_KEK")
	if _, _, err := k.AddRecovery(""); err != nil {
		t.Fatal(err)
	}
	_, pub := keyPair(t)
	if _, err := k.SetWays(LevelAdmin, nil, []Way{{SlotAdmin, "admin", pub}}); !errors.Is(err, ErrSlotRule) {
		t.Fatalf("Administrator with TD_KEK: %v", err)
	}
	if removed, err := k.SetWays(LevelAutomatic, nil, nil); err != nil || removed {
		t.Fatalf("Automatic with TD_KEK: %v, %v", removed, err)
	}
}

// TestKeeperLostKeyFile: a node at Automatic whose key file is lost starts
// locked; a recovery key unlocks it, and Automatic again makes a new key
// file in place of the lost one's slot.
func TestKeeperLostKeyFile(t *testing.T) {
	dir := t.TempDir()
	k := openKeeper(t, dir, "")
	check := sealWith(t, k.Ring())
	text, _, err := k.AddRecovery("")
	if err != nil {
		t.Fatal(err)
	}
	lost, _ := os.ReadFile(filepath.Join(dir, NodeKeyFile))
	os.Remove(filepath.Join(dir, NodeKeyFile))
	k = openKeeper(t, dir, "")
	if !k.Locked() {
		t.Fatal("not locked without the key file")
	}
	if _, err := k.UnlockSecret(text); err != nil {
		t.Fatal(err)
	}
	if removed, err := k.SetWays(LevelAutomatic, nil, nil); err != nil || !removed {
		t.Fatalf("a new key file: removed %v, %v", removed, err)
	}
	found, err := os.ReadFile(filepath.Join(dir, NodeKeyFile))
	if err != nil || string(found) == string(lost) {
		t.Fatalf("the new key file: %v", err)
	}
	k = openKeeper(t, dir, "")
	if k.Locked() {
		t.Fatal("locked with the new key file")
	}
	check(t, k.Ring())
	if got := kinds(k); !slices.Equal(got, []string{SlotNode, SlotRecovery}) {
		t.Fatalf("slots: %v", got)
	}
}
