package keys

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

func mustLocal(t *testing.T, id string) *Local {
	t.Helper()
	l, err := NewLocal(id, GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLocalWrapUnwrap(t *testing.T) {
	l := mustLocal(t, "kek-1")
	dek := bytes.Repeat([]byte{7}, 32)
	aad := []byte("file-key-123")

	w1, err := l.Wrap(ctx, dek, aad)
	if err != nil {
		t.Fatal(err)
	}
	w2, _ := l.Wrap(ctx, dek, aad)
	if bytes.Equal(w1, w2) {
		t.Fatal("two wraps of the same key are identical: nonce not random")
	}
	if bytes.Contains(w1, dek) {
		t.Fatal("wrapped key contains the plaintext")
	}
	got, err := l.Unwrap(ctx, w1, aad)
	if err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("Unwrap = %x, %v", got, err)
	}

	for name, tc := range map[string]struct {
		wrapped []byte
		aad     []byte
	}{
		"other aad":      {w1, []byte("file-key-124")},
		"flipped byte":   {flip(w1, len(w1)-1), aad},
		"flipped nonce":  {flip(w1, 3), aad},
		"unknown format": {append([]byte{9}, w1[1:]...), aad},
		"too short":      {w1[:10], aad},
		"empty":          {nil, aad},
	} {
		if _, err := l.Unwrap(ctx, tc.wrapped, tc.aad); !errors.Is(err, ErrUnwrap) {
			t.Errorf("%s: err = %v, want ErrUnwrap", name, err)
		}
	}

	// The same key material under another id cannot open it: the id is bound.
	key := GenerateKey()
	a, _ := NewLocal("a", key)
	b, _ := NewLocal("b", key)
	wa, _ := a.Wrap(ctx, dek, aad)
	if _, err := b.Unwrap(ctx, wa, aad); !errors.Is(err, ErrUnwrap) {
		t.Fatalf("unwrap under a different KEK id: %v", err)
	}
}

func flip(b []byte, i int) []byte {
	c := bytes.Clone(b)
	c[i] ^= 0x01
	return c
}

func TestLocalKeyChecks(t *testing.T) {
	if _, err := NewLocal("x", make([]byte, 16)); err == nil {
		t.Fatal("16-byte KEK accepted")
	}
	key := GenerateKey()
	if len(key) != KeySize || bytes.Equal(key, GenerateKey()) {
		t.Fatal("GenerateKey not random 32 bytes")
	}
	l, _ := NewLocal("", key)
	if l.ID() != Fingerprint(key) || !strings.HasPrefix(l.ID(), "local-") || len(l.ID()) != 22 {
		t.Fatalf("default id = %q", l.ID())
	}
	if Fingerprint(key) == Fingerprint(GenerateKey()) {
		t.Fatal("fingerprints collide")
	}
}

func TestLocalCancelledContext(t *testing.T) {
	l := mustLocal(t, "k")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := l.Wrap(cctx, []byte("x"), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wrap: %v", err)
	}
	if _, err := l.Unwrap(cctx, []byte("x"), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Unwrap: %v", err)
	}
}

func TestRing(t *testing.T) {
	old := mustLocal(t, "old")
	cur := mustLocal(t, "new")
	r, err := NewRing(cur, old)
	if err != nil {
		t.Fatal(err)
	}
	if r.Current() != "new" || strings.Join(r.IDs(), ",") != "new,old" {
		t.Fatalf("ring current=%s ids=%v", r.Current(), r.IDs())
	}
	dek := []byte("0123456789abcdef0123456789abcdef")
	id, wrapped, err := r.Wrap(ctx, dek, []byte("a"))
	if err != nil || id != "new" {
		t.Fatalf("Wrap = %s, %v", id, err)
	}
	if got, err := r.Unwrap(ctx, id, wrapped, []byte("a")); err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("Unwrap current: %v", err)
	}
	// A key wrapped by the older KEK still opens.
	wOld, _ := old.Wrap(ctx, dek, []byte("a"))
	if got, err := r.Unwrap(ctx, "old", wOld, []byte("a")); err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("Unwrap older: %v", err)
	}
	if _, err := r.Unwrap(ctx, "retired", wOld, []byte("a")); !errors.Is(err, ErrUnknownKEK) {
		t.Fatalf("unknown KEK: %v", err)
	}
	// Naming the wrong KEK for a wrapped key fails to unwrap.
	if _, err := r.Unwrap(ctx, "new", wOld, []byte("a")); !errors.Is(err, ErrUnwrap) {
		t.Fatalf("wrong KEK: %v", err)
	}

	if _, err := NewRing(nil); err == nil {
		t.Fatal("ring without a current KEK accepted")
	}
	if _, err := NewRing(cur, mustLocal(t, "new")); err == nil {
		t.Fatal("duplicate KEK id accepted")
	}
	if _, err := NewRing(cur, nil); err == nil {
		t.Fatal("nil older KEK accepted")
	}
}

func TestRingWrapFailure(t *testing.T) {
	m := NewMock("m")
	m.SetOffline(true)
	r, _ := NewRing(m)
	if _, _, err := r.Wrap(ctx, []byte("k"), nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Wrap with KMS offline: %v", err)
	}
}

func TestMockFaults(t *testing.T) {
	m := NewMock("kms")
	dek := []byte("abcdefghabcdefghabcdefghabcdefgh")
	w, err := m.Wrap(ctx, dek, nil)
	if err != nil {
		t.Fatal(err)
	}

	m.SetOffline(true)
	if _, err := m.Unwrap(ctx, w, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("offline Unwrap: %v", err)
	}
	if _, err := m.Wrap(ctx, dek, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("offline Wrap: %v", err)
	}
	m.SetOffline(false)

	boom := errors.New("boom")
	m.FailNext(OpUnwrap, 1, boom)
	m.FailNext(OpUnwrap, 1, nil)
	if _, err := m.Unwrap(ctx, w, nil); !errors.Is(err, boom) {
		t.Fatalf("first injected: %v", err)
	}
	if _, err := m.Unwrap(ctx, w, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("second injected: %v", err)
	}
	if got, err := m.Unwrap(ctx, w, nil); err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("after faults: %v", err)
	}
	if m.Calls(OpUnwrap) != 4 || m.Calls(OpWrap) != 2 {
		t.Fatalf("calls unwrap=%d wrap=%d", m.Calls(OpUnwrap), m.Calls(OpWrap))
	}

	m.SetLatency(time.Hour)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := m.Unwrap(cctx, w, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow KMS: %v", err)
	}
}

func TestOpenURIs(t *testing.T) {
	dir := t.TempDir()
	key := GenerateKey()
	raw := filepath.Join(dir, "raw.key")
	os.WriteFile(raw, key, 0o600)
	hexFile := filepath.Join(dir, "hex.key")
	os.WriteFile(hexFile, []byte("  "+hex.EncodeToString(key)+"\n"), 0o600)
	t.Setenv("TD_TEST_KEK", hex.EncodeToString(key))

	dek := GenerateKey()
	var wrappers []Wrapper
	for _, uri := range []string{
		"local://" + filepath.ToSlash(raw),
		"local://" + filepath.ToSlash(hexFile),
		"env://TD_TEST_KEK",
	} {
		w, err := Open(ctx, uri)
		if err != nil {
			t.Fatalf("Open(%s): %v", uri, err)
		}
		if w.ID() != Fingerprint(key) {
			t.Fatalf("Open(%s) id = %s", uri, w.ID())
		}
		wrappers = append(wrappers, w)
	}
	// All three are the same KEK.
	wrapped, _ := wrappers[0].Wrap(ctx, dek, nil)
	for _, w := range wrappers[1:] {
		if got, err := w.Unwrap(ctx, wrapped, nil); err != nil || !bytes.Equal(got, dek) {
			t.Fatalf("same key from another URI cannot unwrap: %v", err)
		}
	}
	w, err := Open(ctx, "env://TD_TEST_KEK?id=main")
	if err != nil || w.ID() != "main" {
		t.Fatalf("id override: %v, %v", w, err)
	}

	os.WriteFile(filepath.Join(dir, "short.key"), []byte("abc"), 0o600)
	os.WriteFile(filepath.Join(dir, "nothex.key"), []byte(strings.Repeat("zz", 32)), 0o600)
	t.Setenv("TD_BAD_KEK", "nothex")
	for _, uri := range []string{
		"gcpkms://projects/p/keys/k", // not registered in this build
		"local://",
		"local://" + filepath.ToSlash(filepath.Join(dir, "missing.key")),
		"local://" + filepath.ToSlash(filepath.Join(dir, "short.key")),
		"local://" + filepath.ToSlash(filepath.Join(dir, "nothex.key")),
		"env://",
		"env://TD_UNSET_KEK",
		"env://TD_BAD_KEK",
		"::not a uri",
	} {
		if _, err := Open(ctx, uri); err == nil {
			t.Errorf("Open(%q) succeeded", uri)
		}
	}
}

func TestOpenRedactsCredentials(t *testing.T) {
	_, err := Open(ctx, "vault://user:s3cret@vault.example/kek")
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks credentials: %v", err)
	}
}

func TestRegistry(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: no panic", name)
			}
		}()
		fn()
	}
	factory := func(_ context.Context, u *url.URL) (Wrapper, error) { return NewMock("from-" + u.Host), nil }
	Register("test-kms", factory)
	defer func() { registryMu.Lock(); delete(registry, "test-kms"); registryMu.Unlock() }()
	if !strings.Contains(strings.Join(Schemes(), ","), "test-kms") {
		t.Fatalf("Schemes() = %v", Schemes())
	}
	w, err := Open(ctx, "test-kms://region-1/key")
	if err != nil || w.ID() != "from-region-1" {
		t.Fatalf("Open via registered scheme: %v, %v", w, err)
	}
	mustPanic("empty scheme", func() { Register("", factory) })
	mustPanic("nil factory", func() { Register("test-nil", nil) })
	mustPanic("duplicate", func() { Register("test-kms", factory) })
}
