package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// The construction is frozen by TestKnownAnswer: changing any of these
// strings or the layout below is a format change.
const (
	blockKeyInfo = "TritonDrive L2 v1 block key"
	blobKeyInfo  = "TritonDrive L2 v1 blob key"
	dekAADPrefix = "TD-L2-DEK-v1"
)

var (
	frameAADPrefix = []byte("TD-L2-FRAME-v1")
	blobAADPrefix  = []byte("TD-L2-BLOB-v1")
)

// errFrame means one frame failed authentication. Reads treat it as a cue to
// re-read the whole, verified block before reporting ErrAuth.
var errFrame = errors.New("frame failed authentication")

// deriveAEAD returns AES-256-GCM under HKDF-SHA256(dek, salt, info || keyID).
func deriveAEAD(dek []byte, salt [SaltSize]byte, info string, keyID [KeyIDSize]byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, dek, salt[:], info+string(keyID[:]), 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// nonce is 4 zero bytes then the frame index, big-endian. Each derived key
// seals each frame index at most once, so nonces never repeat under a key.
func nonce(frame uint64) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[4:], frame)
	return n
}

func frameAAD(keyID [KeyIDSize]byte, frame uint64) []byte {
	aad := make([]byte, 0, len(frameAADPrefix)+KeyIDSize+8)
	aad = append(aad, frameAADPrefix...)
	aad = append(aad, keyID[:]...)
	return binary.BigEndian.AppendUint64(aad, frame)
}

func dekAAD(keyID [KeyIDSize]byte) []byte {
	return append([]byte(dekAADPrefix), keyID[:]...)
}

// sealBlock encrypts one block's plaintext. firstFrame is the file-wide index
// of its first frame.
func sealBlock(aead cipher.AEAD, g geometry, keyID [KeyIDSize]byte, firstFrame uint64, plain []byte) []byte {
	out := make([]byte, 0, g.cipherLen(int64(len(plain))))
	for f := int64(0); f*g.plain < int64(len(plain)); f++ {
		chunk := plain[f*g.plain : min(int64(len(plain)), (f+1)*g.plain)]
		idx := firstFrame + uint64(f)
		out = aead.Seal(out, nonce(idx), chunk, frameAAD(keyID, idx))
	}
	return out
}

// openFrames decrypts frames [f0, f1] of a block holding blockPlain
// plaintext bytes, given exactly those frames' ciphertext. firstFrame is the
// file-wide index of the block's frame 0. A length mismatch or a failed tag
// returns errFrame.
func openFrames(aead cipher.AEAD, g geometry, keyID [KeyIDSize]byte, firstFrame uint64,
	blockPlain, f0, f1 int64, ct []byte) ([]byte, error) {
	want := (f1-f0)*g.frame + g.framePlain(blockPlain, f1) + TagOverhead
	if int64(len(ct)) != want {
		return nil, fmt.Errorf("%w: %d bytes of ciphertext for frames %d-%d, want %d", errFrame, len(ct), f0, f1, want)
	}
	out := make([]byte, 0, len(ct)-int(f1-f0+1)*TagOverhead)
	off := int64(0)
	for f := f0; f <= f1; f++ {
		n := g.framePlain(blockPlain, f) + TagOverhead
		idx := firstFrame + uint64(f)
		var err error
		out, err = aead.Open(out, nonce(idx), ct[off:off+n], frameAAD(keyID, idx))
		if err != nil {
			return nil, fmt.Errorf("%w: frame %d", errFrame, idx)
		}
		off += n
	}
	return out, nil
}
