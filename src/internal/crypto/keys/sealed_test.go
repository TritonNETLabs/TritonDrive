package keys

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestSealFor(t *testing.T) {
	priv, other := GenerateKey(), GenerateKey()
	pub, err := PublicKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	secret := GenerateKey()
	sealed, err := SealFor(pub, secret, []byte("volume a"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenSealed(priv, sealed, []byte("volume a"))
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("open: %x, %v", got, err)
	}
	again, _ := SealFor(pub, secret, []byte("volume a"))
	if bytes.Equal(again, sealed) {
		t.Fatal("two sealings of one secret are the same")
	}

	if _, err := OpenSealed(other, sealed, []byte("volume a")); !errors.Is(err, ErrNotSealedFor) {
		t.Fatalf("another key opened it: %v", err)
	}
	if _, err := OpenSealed(priv, sealed, []byte("volume b")); !errors.Is(err, ErrNotSealedFor) {
		t.Fatalf("other aad opened it: %v", err)
	}
	for i := range sealed {
		bad := bytes.Clone(sealed)
		bad[i] ^= 1
		if _, err := OpenSealed(priv, bad, []byte("volume a")); !errors.Is(err, ErrNotSealedFor) {
			t.Fatalf("byte %d changed, opened: %v", i, err)
		}
	}
	if _, err := OpenSealed(priv, sealed[:40], []byte("volume a")); !errors.Is(err, ErrNotSealedFor) {
		t.Fatalf("short: %v", err)
	}
	if _, err := SealFor([]byte("short"), secret, nil); err == nil {
		t.Fatal("sealed for a bad public key")
	}
}

func TestPasswordKey(t *testing.T) {
	k := NewPasswordKey("correct horse")
	priv, err := k.Private("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if pub, _ := PublicKey(priv); !bytes.Equal(pub, k.Public) {
		t.Fatal("the private key is not the public key's")
	}
	if _, err := k.Private("Correct horse"); !errors.Is(err, ErrNotSealedFor) {
		t.Fatalf("another password: %v", err)
	}
	if again := NewPasswordKey("correct horse"); bytes.Equal(again.Public, k.Public) {
		t.Fatal("the same password made the same key pair twice: no salt")
	}
	sealed, err := SealFor(k.Public, []byte("volume key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenSealed(priv, sealed, nil); err != nil || string(got) != "volume key" {
		t.Fatalf("open with the password's key: %q, %v", got, err)
	}
}

func TestRingWrapWithAndRemove(t *testing.T) {
	ctx := context.Background()
	master, vol := GenerateKey(), GenerateKey()
	mw, _ := NewLocal("", master)
	vw, _ := NewLocal("", vol)
	r, err := NewRing(mw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.WrapWith(ctx, vw.ID(), []byte("dek"), nil); !errors.Is(err, ErrUnknownKEK) {
		t.Fatalf("wrapped with a key not held: %v", err)
	}
	r.Add(vw)
	wrapped, err := r.WrapWith(ctx, vw.ID(), []byte("dek"), []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Current() != mw.ID() {
		t.Fatal("WrapWith changed the current KEK")
	}
	if got, err := r.Unwrap(ctx, vw.ID(), wrapped, []byte("aad")); err != nil || string(got) != "dek" {
		t.Fatalf("unwrap: %q, %v", got, err)
	}
	if err := r.Remove(mw.ID()); err == nil {
		t.Fatal("removed the current KEK")
	}
	if err := r.Remove(vw.ID()); err != nil {
		t.Fatal(err)
	}
	if r.Has(vw.ID()) {
		t.Fatal("still held after Remove")
	}
	if _, err := r.Unwrap(ctx, vw.ID(), wrapped, []byte("aad")); !errors.Is(err, ErrUnknownKEK) {
		t.Fatalf("unwrapped after Remove: %v", err)
	}
	if err := r.Remove(vw.ID()); err != nil {
		t.Fatalf("removing one not held: %v", err)
	}
}
