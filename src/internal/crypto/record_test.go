package crypto

import (
	"bytes"
	"errors"
	"testing"
)

func TestRecordsOpenOnlyForTheirFileAndPlace(t *testing.T) {
	x := newFixture(t)
	a, err := x.e.Open(ctx, x.write(payload(1, 100)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := x.e.Open(ctx, x.write(payload(2, 100)))
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("four kibibytes, or a little less")
	sealed, err := a.SealRecord(plain, []byte("ino 5 at 4096"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("the sealed record holds the plaintext")
	}
	again, _ := a.SealRecord(plain, []byte("ino 5 at 4096"))
	if bytes.Equal(again, sealed) {
		t.Fatal("two seals of the same bytes are the same: the salt is not random")
	}
	got, err := a.OpenRecord(sealed, []byte("ino 5 at 4096"))
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("OpenRecord: %q, %v", got, err)
	}
	// The same file, read again from its metadata, opens it: the key is the
	// file's, not the handle's.
	a2, err := x.e.Open(ctx, a.Meta())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a2.OpenRecord(sealed, []byte("ino 5 at 4096")); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("reopened file: %q, %v", got, err)
	}
	for name, try := range map[string]func() ([]byte, error){
		"another place": func() ([]byte, error) { return a.OpenRecord(sealed, []byte("ino 5 at 8192")) },
		"another file":  func() ([]byte, error) { return b.OpenRecord(sealed, []byte("ino 5 at 4096")) },
		"changed": func() ([]byte, error) {
			bad := bytes.Clone(sealed)
			bad[len(bad)-1] ^= 1
			return a.OpenRecord(bad, []byte("ino 5 at 4096"))
		},
		"short": func() ([]byte, error) { return a.OpenRecord(sealed[:SaltSize], nil) },
	} {
		if _, err := try(); !errors.Is(err, ErrAuth) {
			t.Errorf("%s: %v, want ErrAuth", name, err)
		}
	}
}
