package crypto

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

func contextTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func seal(t testing.TB, f *fixture, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := f.e.Seal(ctx, &buf, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func openBlob(f *fixture, blob []byte) ([]byte, error) {
	var out bytes.Buffer
	n, err := f.e.OpenBlob(ctx, &out, bytes.NewReader(blob))
	if err == nil && n != int64(out.Len()) {
		return nil, errors.New("size mismatch")
	}
	return out.Bytes(), err
}

func TestBlobRoundTrip(t *testing.T) {
	f := newFixture(t)
	for _, size := range []int{0, 1, tPlain - 1, tPlain, tPlain + 1, 10*tPlain + 3} {
		data := payload(uint64(size), size)
		blob := seal(t, f, data)
		if size >= 16 && bytes.Contains(blob, data[:16]) {
			t.Fatal("plaintext visible in the blob")
		}
		got, err := openBlob(f, blob)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("size %d: %v", size, err)
		}
	}
	// Two seals of the same data differ (fresh key and salt each time).
	if bytes.Equal(seal(t, f, []byte("same")), seal(t, f, []byte("same"))) {
		t.Fatal("sealing is deterministic")
	}
}

// headerLen is the length of a blob header written by f's engine.
func headerLen(blob []byte) int {
	kek := int(blob[8+1+4+8+16])
	wl := int(binary.BigEndian.Uint16(blob[8+1+4+8+16+1+kek:]))
	return 8 + 1 + 4 + 8 + 16 + 1 + kek + 2 + wl + SaltSize
}

func TestBlobTamperDetected(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.DEKCacheSize = -1 })
	data := payload(9, 5*tPlain+7) // six frames
	blob := seal(t, f, data)
	h := headerLen(blob)

	// Every single-bit flip anywhere in the blob is detected.
	for i := 0; i < len(blob); i++ {
		if _, err := openBlob(f, flip(blob, i)); err == nil {
			t.Fatalf("flipped byte %d (header is %d bytes) not detected", i, h)
		}
	}
	frame := func(i int) []byte { return blob[h+i*tFrame : min(len(blob), h+(i+1)*tFrame)] }
	reordered := append(append(append([]byte(nil), blob[:h]...), frame(1)...), frame(0)...)
	for i := 2; i < 6; i++ {
		reordered = append(reordered, frame(i)...)
	}
	for name, tc := range map[string]struct {
		blob []byte
		want error
	}{
		"truncated by a frame":  {blob[:len(blob)-7-TagOverhead], ErrBlob},
		"truncated by a byte":   {blob[:len(blob)-1], ErrBlob},
		"extended":              {append(bytes.Clone(blob), 0), ErrBlob},
		"frames reordered":      {reordered, ErrAuth},
		"header only":           {blob[:h], ErrBlob},
		"half a header":         {blob[:h/2], ErrBlob},
		"empty":                 {nil, ErrBlob},
		"not a blob":            {[]byte("TDBLOB99" + strings.Repeat("x", 100)), ErrBlob},
		"size says more":        {setU64(blob, 13, uint64(len(data)+1)), ErrAuth},
		"size says less":        {setU64(blob, 13, uint64(len(data)-1)), ErrAuth},
		"bad frame size":        {setU32(blob, 9, 3), ErrBlob},
		"future format":         {append(append(bytes.Clone(blob[:8]), 2), blob[9:]...), ErrBlob},
		"oversized wrapped key": {setU16(blob, 8+1+4+8+16+1+int(blob[8+1+4+8+16]), 5000), ErrBlob},
	} {
		if _, err := openBlob(f, tc.blob); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}

	// Another deployment cannot open it: a KEK with the same name but other
	// key material fails to unwrap, and one with another name is unknown.
	sameName := newFixture(t)
	if _, err := openBlob(sameName, blob); !errors.Is(err, keys.ErrUnwrap) {
		t.Fatalf("blob opened under a same-named KEK: %v", err)
	}
	otherName := newFixture(t)
	otherName.ring, _ = keys.NewRing(keys.NewMock("kek-2"))
	otherName.e.ring = otherName.ring
	if _, err := openBlob(otherName, blob); !errors.Is(err, keys.ErrUnknownKEK) {
		t.Fatalf("blob opened under another KEK: %v", err)
	}
}

func setU16(b []byte, at int, v uint16) []byte {
	c := bytes.Clone(b)
	binary.BigEndian.PutUint16(c[at:], v)
	return c
}

type failingWriter struct{ after int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.after <= 0 {
		return 0, errors.New("disk full")
	}
	w.after--
	return len(p), nil
}

func TestBlobStreamErrors(t *testing.T) {
	f := newFixture(t)
	data := payload(10, 3*tPlain)
	var buf bytes.Buffer
	if err := f.e.Seal(ctx, &buf, bytes.NewReader(data[:10]), int64(len(data))); err == nil {
		t.Fatal("source shorter than the declared size accepted")
	}
	if err := f.e.Seal(ctx, &buf, bytes.NewReader(data), 10); err == nil {
		t.Fatal("source longer than the declared size accepted")
	}
	if err := f.e.Seal(ctx, &buf, bytes.NewReader(nil), -1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative size: %v", err)
	}
	for after := 0; after < 3; after++ {
		if err := f.e.Seal(ctx, &failingWriter{after}, bytes.NewReader(data), int64(len(data))); err == nil {
			t.Fatalf("write failure after %d writes not reported", after)
		}
	}
	blob := seal(t, f, data)
	if _, err := f.e.OpenBlob(ctx, &failingWriter{1}, bytes.NewReader(blob)); err == nil {
		t.Fatal("output write failure not reported")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.e.Seal(cctx, &buf, bytes.NewReader(data), int64(len(data))); !errors.Is(err, context.Canceled) {
		t.Fatalf("Seal with a cancelled context: %v", err)
	}
	f.kms.SetOffline(true)
	f.e.ForgetKeys()
	if _, err := f.e.OpenBlob(ctx, io.Discard, bytes.NewReader(blob)); !errors.Is(err, keys.ErrUnavailable) {
		t.Fatalf("open with KMS down: %v", err)
	}
}

func TestSealFileHelpers(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "namespace.db")
	data := payload(11, 7*tPlain+1)
	os.WriteFile(src, data, 0o600)
	sealed := filepath.Join(dir, "namespace.db.sealed")
	if err := f.e.SealFile(ctx, src, sealed); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "restored.db")
	if err := f.e.OpenFile(ctx, sealed, out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, data) {
		t.Fatal("restored file differs")
	}

	// A corrupt blob leaves no output file, and no temporary file either.
	raw, _ := os.ReadFile(sealed)
	os.WriteFile(sealed, flip(raw, len(raw)-3), 0o600)
	bad := filepath.Join(dir, "bad.db")
	if err := f.e.OpenFile(ctx, sealed, bad); !errors.Is(err, ErrAuth) {
		t.Fatalf("OpenFile of a corrupt blob: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() == "bad.db" || strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("failed OpenFile left %s behind", e.Name())
		}
	}
	if err := f.e.SealFile(ctx, filepath.Join(dir, "missing"), sealed); err == nil {
		t.Fatal("sealing a missing file succeeded")
	}
	if err := f.e.OpenFile(ctx, filepath.Join(dir, "missing"), bad); err == nil {
		t.Fatal("opening a missing blob succeeded")
	}
	if err := f.e.SealFile(ctx, src, filepath.Join(dir, "no-such-dir", "x")); err == nil {
		t.Fatal("sealing into a missing directory succeeded")
	}
}

func FuzzOpenBlob(f *testing.F) {
	fx := newFixture(f)
	f.Add(seal(f, fx, []byte("hello, metadata")))
	f.Add(seal(f, fx, nil))
	f.Add([]byte("TDBLOB01"))
	f.Fuzz(func(t *testing.T, blob []byte) {
		out, err := openBlob(fx, blob)
		if err == nil {
			// Anything that opens must re-seal to something that opens to the
			// same bytes: no input yields a partial, unauthenticated result.
			back, err := openBlob(fx, seal(t, fx, out))
			if err != nil || !bytes.Equal(back, out) {
				t.Fatal("round trip of an accepted blob failed")
			}
		}
	})
}

func TestSealBytesAndStorelessEngine(t *testing.T) {
	ring, _ := keys.NewRing(keys.NewMock("k"))
	e, err := New(Options{Keys: ring})
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("s3 secret key: abc123")
	sealed, err := e.SealBytes(ctx, secret)
	if err != nil || bytes.Contains(sealed, secret) {
		t.Fatalf("SealBytes: %v", err)
	}
	got, err := e.OpenBytes(ctx, sealed)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("OpenBytes: %v", err)
	}
	if _, err := e.OpenBytes(ctx, flip(sealed, len(sealed)-1)); err == nil {
		t.Fatal("tampered secret opened")
	}
	// The header says which KEK wrapped its key, without opening it.
	if kek, err := SealedKEK(sealed); err != nil || kek != "k" {
		t.Fatalf("SealedKEK = %q, %v", kek, err)
	}
	for name, bad := range map[string][]byte{
		"empty":      nil,
		"not sealed": []byte("plain text, long enough to have a header's length"),
		"truncated":  sealed[:len(blobMagic)+1+4+8+KeyIDSize+1],
	} {
		if _, err := SealedKEK(bad); !errors.Is(err, ErrBlob) {
			t.Errorf("SealedKEK of %s: %v", name, err)
		}
	}
	// File operations need a store.
	if _, _, err := e.Write(ctx, []byte("x")); !errors.Is(err, ErrNoStore) {
		t.Fatalf("Write without a store: %v", err)
	}
	m := FileMeta{Format: FormatVersion, FrameSize: FrameSize, BlockFrames: 1, Size: 1,
		Key: FileKey{ID: [KeyIDSize]byte{1}, KEK: "k", Wrapped: []byte{1}}, Blocks: []BlockRef{{ID: [32]byte{1}, Salt: [32]byte{1}}}}
	e.cache.put(m.Key.ID, make([]byte, DEKSize))
	if _, err := e.Read(ctx, m, 0, 1); !errors.Is(err, ErrNoStore) {
		t.Fatalf("Read without a store: %v", err)
	}
	if e.BlockPlainSize() != m.BlockPlainSize()*DefaultBlockFrames {
		t.Fatalf("BlockPlainSize %d vs %d", e.BlockPlainSize(), m.BlockPlainSize())
	}
}
