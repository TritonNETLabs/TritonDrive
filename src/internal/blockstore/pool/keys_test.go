package pool

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// TestKeysRoundTrip: the key slot table comes back as written, the newest
// generation of any copy; copies damaged or of another pool are skipped.
func TestKeysRoundTrip(t *testing.T) {
	ms, bs := mems(3)
	v := NewVault("p1", bs)
	if _, _, err := v.ReadKeys(ctx); !errors.Is(err, ErrNoKeys) {
		t.Fatalf("no copies: %v", err)
	}
	if err := v.WriteKeys(ctx, 4, []byte(`{"slots":"four"}`)); err != nil {
		t.Fatal(err)
	}
	ms[2].SetOffline(true)
	if err := v.WriteKeys(ctx, 5, []byte(`{"slots":"five"}`)); err != nil {
		t.Fatal(err)
	}
	ms[2].SetOffline(false)
	gen, raw, err := v.ReadKeys(ctx)
	if err != nil || gen != 5 || string(raw) != `{"slots":"five"}` {
		t.Fatalf("read %d %q, %v", gen, raw, err)
	}
	// Damaged where the newest is: the older valid copy is not taken over
	// the other newest one.
	obj := keysObject("p1")
	data, _ := ms[0].Get(ctx, obj, 0, -1)
	ms[0].Put(ctx, obj, bytes.Replace(data, []byte(`"generation": 5`), []byte(`"generation": 9`), 1))
	if gen, _, err := v.ReadKeys(ctx); err != nil || gen != 5 {
		t.Fatalf("with a damaged copy: %d, %v", gen, err)
	}
	// Another pool's copy put in place is not taken.
	other, _ := ms[2].Get(ctx, obj, 0, -1)
	ms[1].Delete(ctx, obj)
	ms[0].Delete(ctx, obj)
	foreign := NewVault("p2", bs)
	foreign.WriteKeys(ctx, 7, []byte(`{}`))
	theirs, _ := ms[0].Get(ctx, keysObject("p2"), 0, -1)
	ms[0].Put(ctx, obj, theirs)
	if gen, _, err := v.ReadKeys(ctx); err != nil || gen != 4 {
		t.Fatalf("with another pool's copy: %d, %v", gen, err)
	}
	ms[2].Put(ctx, obj, other)

	// Unreachable backends that may hold the newest copy: not "none".
	for _, m := range ms {
		m.SetOffline(true)
	}
	if _, _, err := v.ReadKeys(ctx); err == nil || errors.Is(err, ErrNoKeys) {
		t.Fatalf("every backend offline: %v", err)
	}
}

func TestWriteKeysNeedsMajority(t *testing.T) {
	ms, bs := mems(3)
	ms[0].SetOffline(true)
	ms[1].SetOffline(true)
	if err := NewVault("p1", bs).WriteKeys(ctx, 1, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "reached 1 of 3") {
		t.Fatalf("1 of 3 backends: %v", err)
	}
}

// TestKeysNotAPool: the key slot object is not taken for a pool by Discover.
func TestKeysNotAPool(t *testing.T) {
	_, bs := mems(1)
	NewVault("p1", bs).WriteKeys(ctx, 1, []byte(`{}`))
	if ids, err := Discover(ctx, bs); err != nil || len(ids) != 0 {
		t.Fatalf("discovered %v, %v", ids, err)
	}
}
