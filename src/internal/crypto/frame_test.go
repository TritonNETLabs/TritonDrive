package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

func seq(start byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = start + byte(i)
	}
	return b
}

// TestKnownAnswer freezes the construction (ADR-0010). It checks HKDF
// against RFC 5869, rebuilds a block from literal parameters without the
// package's helpers, and pins the result. If it fails, the on-disk format
// changed: that needs a new FormatVersion, not a new expected value.
func TestKnownAnswer(t *testing.T) {
	// RFC 5869, test case 1: we use crypto/hkdf the way the RFC defines it.
	okm, err := hkdf.Key(sha256.New, bytes.Repeat([]byte{0x0b}, 22), seq(0x00, 13), string(seq(0xf0, 10)), 42)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(okm) != "3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865" {
		t.Fatalf("HKDF does not match RFC 5869: %x", okm)
	}

	dek := seq(0x00, 32)
	var salt [SaltSize]byte
	copy(salt[:], seq(0x20, 32))
	var keyID [KeyIDSize]byte
	copy(keyID[:], seq(0x40, 16))
	g, _ := newGeometry(tFrame, tFrames)
	plain := bytes.Repeat([]byte("TritonDrive KAT "), 7)[:100] // three frames: 48 + 48 + 4
	const blockIndex = 2                                       // frames 8, 9, 10

	// Independent reconstruction from the specification.
	key, _ := hkdf.Key(sha256.New, dek, salt[:], "TritonDrive L2 v1 block key"+string(keyID[:]), 32)
	blk, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(blk)
	var want []byte
	for f := 0; f*tPlain < len(plain); f++ {
		idx := uint64(blockIndex*tFrames + f)
		n := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, byte(idx)}
		aad := append(append([]byte("TD-L2-FRAME-v1"), keyID[:]...), 0, 0, 0, 0, 0, 0, 0, byte(idx))
		want = gcm.Seal(want, n, plain[f*tPlain:min(len(plain), (f+1)*tPlain)], aad)
	}

	aead, err := deriveAEAD(dek, salt, blockKeyInfo, keyID)
	if err != nil {
		t.Fatal(err)
	}
	got := sealBlock(aead, g, keyID, blockIndex*tFrames, plain)
	if !bytes.Equal(got, want) {
		t.Fatal("sealBlock does not match the specification")
	}
	if len(got) != 100+3*TagOverhead {
		t.Fatalf("ciphertext is %d bytes", len(got))
	}
	sum := sha256.Sum256(got)
	const frozen = "9ffe93e2680395091aec24bd125f02d7b5828c6aaf41d50a1f829cee01f25792"
	if hex.EncodeToString(sum[:]) != frozen {
		t.Fatalf("known-answer ciphertext changed: sha256 = %x", sum)
	}
	back, err := openFrames(aead, g, keyID, blockIndex*tFrames, 100, 0, 2, got)
	if err != nil || !bytes.Equal(back, plain) {
		t.Fatalf("openFrames: %v", err)
	}
}

func testAEAD(t *testing.T, saltByte byte, keyByte byte) (cipher.AEAD, [KeyIDSize]byte) {
	t.Helper()
	var salt [SaltSize]byte
	salt[0] = saltByte
	var id [KeyIDSize]byte
	id[0] = keyByte
	a, err := deriveAEAD(seq(1, 32), salt, blockKeyInfo, id)
	if err != nil {
		t.Fatal(err)
	}
	return a, id
}

func TestTamperedFrameDetected(t *testing.T) {
	g, _ := newGeometry(tFrame, tFrames)
	aead, id := testAEAD(t, 1, 1)
	plain := payload(1, tBlock-5) // last frame short
	ct := sealBlock(aead, g, id, 0, plain)
	// Every single-bit flip anywhere -- ciphertext or tag, any frame -- fails.
	for i := 0; i < len(ct); i++ {
		for _, f0 := range []int64{0} {
			if _, err := openFrames(aead, g, id, 0, int64(len(plain)), f0, 3, flip(ct, i)); !errors.Is(err, errFrame) {
				t.Fatalf("flipped byte %d not detected: %v", i, err)
			}
		}
	}
	// Wrong lengths fail too.
	for _, bad := range [][]byte{ct[:len(ct)-1], append(bytes.Clone(ct), 0), nil} {
		if _, err := openFrames(aead, g, id, 0, int64(len(plain)), 0, 3, bad); !errors.Is(err, errFrame) {
			t.Fatalf("wrong length %d not detected", len(bad))
		}
	}
}

func TestFrameBinding(t *testing.T) {
	g, _ := newGeometry(tFrame, tFrames)
	aead, id := testAEAD(t, 1, 1)
	otherSalt, _ := testAEAD(t, 2, 1)
	_, otherID := testAEAD(t, 1, 2)
	plain := payload(2, tBlock)
	ct := sealBlock(aead, g, id, 4, plain) // block 1: frames 4-7

	if _, err := openFrames(aead, g, id, 4, tBlock, 0, 3, ct); err != nil {
		t.Fatalf("genuine block: %v", err)
	}
	for name, open := range map[string]func() error{
		"read as another block (frame index)": func() error {
			_, err := openFrames(aead, g, id, 0, tBlock, 0, 3, ct)
			return err
		},
		"another block key (salt)": func() error {
			_, err := openFrames(otherSalt, g, id, 4, tBlock, 0, 3, ct)
			return err
		},
		"another file key id": func() error {
			_, err := openFrames(aead, g, otherID, 4, tBlock, 0, 3, ct)
			return err
		},
		"frames reordered": func() error {
			sw := append(append(bytes.Clone(ct[tFrame:2*tFrame]), ct[:tFrame]...), ct[2*tFrame:]...)
			_, err := openFrames(aead, g, id, 4, tBlock, 0, 3, sw)
			return err
		},
		"one frame read as another": func() error {
			_, err := openFrames(aead, g, id, 4, tBlock, 1, 1, ct[:tFrame])
			return err
		},
	} {
		if err := open(); !errors.Is(err, errFrame) {
			t.Errorf("%s: err = %v, want errFrame", name, err)
		}
	}

	// Each frame opens alone, given its own bytes.
	for f := int64(0); f < 4; f++ {
		got, err := openFrames(aead, g, id, 4, tBlock, f, f, ct[f*tFrame:(f+1)*tFrame])
		if err != nil || !bytes.Equal(got, plain[f*tPlain:(f+1)*tPlain]) {
			t.Fatalf("frame %d alone: %v", f, err)
		}
	}

	// The same plaintext under two salts gives unrelated ciphertext.
	if bytes.Equal(ct, sealBlock(otherSalt, g, id, 4, plain)) {
		t.Fatal("different salts produced the same ciphertext")
	}
}

func TestGeometry(t *testing.T) {
	g, err := newGeometry(FrameSize, DefaultBlockFrames)
	if err != nil {
		t.Fatal(err)
	}
	if g.block != 64*FramePlaintextSize || g.cipherLen(g.block) != 16<<20 {
		t.Fatalf("default geometry: block %d plaintext, %d on the wire", g.block, g.cipherLen(g.block))
	}
	small, err := newGeometry(FrameSize, DefaultSmallBlockFrames)
	if err != nil {
		t.Fatal(err)
	}
	if small.block != 16*FramePlaintextSize || small.cipherLen(small.block) != 4<<20 {
		t.Fatalf("small blocks: %d plaintext, %d on the wire", small.block, small.cipherLen(small.block))
	}
	if _, err := newGeometry(FrameSize, 256); err != nil {
		t.Fatal("256 frames of 256 KiB is exactly the largest block")
	}
	for _, bad := range [][2]int{{MinFrameSize - 1, 1}, {FrameSize + 1, 1}, {FrameSize, 0}, {FrameSize, 257}} {
		if _, err := newGeometry(bad[0], bad[1]); err == nil {
			t.Errorf("geometry %v accepted", bad)
		}
	}

	t2, _ := newGeometry(tFrame, tFrames)
	for _, tc := range []struct {
		size, blocks, lastPlain int64
	}{
		{0, 0, 0}, {1, 1, 1}, {tBlock - 1, 1, tBlock - 1}, {tBlock, 1, tBlock},
		{tBlock + 1, 2, 1}, {5*tBlock + 7, 6, 7},
	} {
		if n := t2.blocks(tc.size); n != tc.blocks {
			t.Errorf("blocks(%d) = %d, want %d", tc.size, n, tc.blocks)
		}
		if tc.blocks > 0 {
			if p := t2.blockPlain(tc.size, tc.blocks-1); p != tc.lastPlain {
				t.Errorf("last block of %d = %d bytes, want %d", tc.size, p, tc.lastPlain)
			}
		}
	}
	for _, tc := range []struct{ plain, frames, cipher int64 }{
		{1, 1, 17}, {tPlain, 1, tFrame}, {tPlain + 1, 2, tFrame + 17}, {tBlock, 4, 4 * tFrame},
	} {
		if t2.framesIn(tc.plain) != tc.frames || t2.cipherLen(tc.plain) != tc.cipher {
			t.Errorf("%d plain bytes: %d frames, %d on the wire; want %d, %d",
				tc.plain, t2.framesIn(tc.plain), t2.cipherLen(tc.plain), tc.frames, tc.cipher)
		}
	}
	if t2.framePlain(100, 2) != 4 || t2.framePlain(100, 0) != tPlain {
		t.Fatal("framePlain wrong")
	}
}

func TestNonceAndAADLayout(t *testing.T) {
	if hex.EncodeToString(nonce(0x0102030405060708)) != "000000000102030405060708" {
		t.Fatalf("nonce = %x", nonce(0x0102030405060708))
	}
	var id [KeyIDSize]byte
	id[15] = 0xaa
	aad := frameAAD(id, 3)
	if !bytes.HasPrefix(aad, []byte("TD-L2-FRAME-v1")) || len(aad) != 14+16+8 || aad[29] != 0xaa || aad[37] != 3 {
		t.Fatalf("frame AAD = %x", aad)
	}
	if string(dekAAD(id)[:12]) != "TD-L2-DEK-v1" {
		t.Fatal("DEK AAD prefix changed")
	}
}
