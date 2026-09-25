package crypto

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Sealed blobs (L2-R10) are standalone encrypted files with no external
// metadata, for Layer 3's metadata snapshots:
//
//	header: "TDBLOB01" | format u8 | frame size u32 | plaintext size u64 |
//	        file key (id, KEK id, wrapped DEK) | salt[32]
//	frames: AES-256-GCM under HKDF(DEK, salt, blob key info || key id),
//	        additional data = "TD-L2-BLOB-v1" || SHA-256(header) || frame index
//
// Binding the header hash -- which includes the total size -- into every
// frame detects any change to the header, the frames, their order, or the
// length.

var blobMagic = []byte("TDBLOB01")

// maxWrappedKey bounds the wrapped key read from an untrusted header.
const maxWrappedKey = 4096

// Seal encrypts exactly size bytes from src into dst as a sealed blob, under
// a fresh data key wrapped by the current KEK. src must hold exactly size
// bytes.
func (e *Engine) Seal(ctx context.Context, dst io.Writer, src io.Reader, size int64) error {
	if size < 0 {
		return fmt.Errorf("%w: negative size", ErrInvalidRange)
	}
	fk, dek, err := e.newFileKey(ctx)
	if err != nil {
		return err
	}
	defer clear(dek)
	var salt [SaltSize]byte
	if err := e.random(salt[:]); err != nil {
		return err
	}
	var hdr bytes.Buffer
	hdr.Write(blobMagic)
	hdr.WriteByte(FormatVersion)
	binary.Write(&hdr, binary.BigEndian, uint32(e.frameSize))
	binary.Write(&hdr, binary.BigEndian, uint64(size))
	writeKey(&hdr, fk)
	hdr.Write(salt[:])
	if _, err := dst.Write(hdr.Bytes()); err != nil {
		return err
	}
	hh := sha256.Sum256(hdr.Bytes())
	aead, err := deriveAEAD(dek, salt, blobKeyInfo, fk.ID)
	if err != nil {
		return err
	}

	g := e.geom
	buf := make([]byte, g.plain)
	var out []byte
	for idx, remaining := uint64(0), size; remaining > 0; idx++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(remaining, g.plain)
		if _, err := io.ReadFull(src, buf[:n]); err != nil {
			return fmt.Errorf("crypto: seal: source shorter than %d bytes: %w", size, err)
		}
		out = aead.Seal(out[:0], nonce(idx), buf[:n], blobAAD(hh, idx))
		if _, err := dst.Write(out); err != nil {
			return err
		}
		remaining -= n
	}
	var one [1]byte
	if n, _ := src.Read(one[:]); n > 0 {
		return fmt.Errorf("crypto: seal: source longer than %d bytes", size)
	}
	return nil
}

func blobAAD(headerHash [32]byte, idx uint64) []byte {
	aad := make([]byte, 0, len(blobAADPrefix)+32+8)
	aad = append(aad, blobAADPrefix...)
	aad = append(aad, headerHash[:]...)
	return binary.BigEndian.AppendUint64(aad, idx)
}

// OpenBlob decrypts a sealed blob from src into dst and returns its size.
// Plaintext is written frame by frame as it is verified; if an error is
// returned, whatever was written must be discarded (OpenFile does).
func (e *Engine) OpenBlob(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	br := bufio.NewReader(src)
	var hdr bytes.Buffer
	read := func(n int) ([]byte, error) {
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return nil, fmt.Errorf("%w: header truncated", ErrBlob)
		}
		hdr.Write(b)
		return b, nil
	}
	magic, err := read(len(blobMagic))
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(magic, blobMagic) {
		return 0, fmt.Errorf("%w: not a sealed blob", ErrBlob)
	}
	fixed, err := read(1 + 4 + 8)
	if err != nil {
		return 0, err
	}
	if fixed[0] != FormatVersion {
		return 0, fmt.Errorf("%w: format %d", ErrBlob, fixed[0])
	}
	frameSize := int(binary.BigEndian.Uint32(fixed[1:5]))
	size := int64(binary.BigEndian.Uint64(fixed[5:13]))
	g, err := newGeometry(frameSize, 1)
	if err != nil || size < 0 {
		return 0, fmt.Errorf("%w: bad frame size or size", ErrBlob)
	}
	var fk FileKey
	id, err := read(KeyIDSize)
	if err != nil {
		return 0, err
	}
	copy(fk.ID[:], id)
	kl, err := read(1)
	if err != nil {
		return 0, err
	}
	kek, err := read(int(kl[0]))
	if err != nil {
		return 0, err
	}
	fk.KEK = string(kek)
	wl, err := read(2)
	if err != nil {
		return 0, err
	}
	if n := int(binary.BigEndian.Uint16(wl)); n > maxWrappedKey {
		return 0, fmt.Errorf("%w: wrapped key of %d bytes", ErrBlob, n)
	}
	if fk.Wrapped, err = read(int(binary.BigEndian.Uint16(wl))); err != nil {
		return 0, err
	}
	saltB, err := read(SaltSize)
	if err != nil {
		return 0, err
	}
	var salt [SaltSize]byte
	copy(salt[:], saltB)
	if err := fk.validate(); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrBlob, err)
	}

	dek, err := e.dek(ctx, fk)
	if err != nil {
		return 0, err
	}
	defer clear(dek)
	aead, err := deriveAEAD(dek, salt, blobKeyInfo, fk.ID)
	if err != nil {
		return 0, err
	}
	hh := sha256.Sum256(hdr.Bytes())

	buf := make([]byte, g.frame)
	var out []byte
	for idx, remaining := uint64(0), size; remaining > 0; idx++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n := min(remaining, g.plain)
		ct := buf[:n+TagOverhead]
		if _, err := io.ReadFull(br, ct); err != nil {
			return 0, fmt.Errorf("%w: truncated at frame %d", ErrBlob, idx)
		}
		out, err = aead.Open(out[:0], nonce(idx), ct, blobAAD(hh, idx))
		if err != nil {
			return 0, fmt.Errorf("%w: blob frame %d", ErrAuth, idx)
		}
		if _, err := dst.Write(out); err != nil {
			return 0, err
		}
		remaining -= n
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("%w: extra bytes after the last frame", ErrBlob)
	}
	return size, nil
}

// SealedKEK returns the id of the KEK that wrapped the data key of a sealed
// blob, from its header alone, so a rotation knows what to seal again
// (ADR-0044). Nothing is decrypted or verified.
func SealedKEK(sealed []byte) (string, error) {
	fixed := len(blobMagic) + 1 + 4 + 8 + KeyIDSize
	if len(sealed) <= fixed || !bytes.Equal(sealed[:len(blobMagic)], blobMagic) {
		return "", fmt.Errorf("%w: not a sealed blob", ErrBlob)
	}
	kl := int(sealed[fixed])
	if len(sealed) < fixed+1+kl {
		return "", fmt.Errorf("%w: header truncated", ErrBlob)
	}
	return string(sealed[fixed+1 : fixed+1+kl]), nil
}

// SealBytes seals a small secret, such as stored credentials, as a blob.
func (e *Engine) SealBytes(ctx context.Context, plaintext []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := e.Seal(ctx, &out, bytes.NewReader(plaintext), int64(len(plaintext))); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// OpenBytes opens a blob made by SealBytes.
func (e *Engine) OpenBytes(ctx context.Context, sealed []byte) ([]byte, error) {
	var out bytes.Buffer
	if _, err := e.OpenBlob(ctx, &out, bytes.NewReader(sealed)); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// SealFile seals the file at src into dst, atomically: dst appears only when
// complete.
func (e *Engine) SealFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	return writeAtomically(dst, func(w io.Writer) error { return e.Seal(ctx, w, in, st.Size()) })
}

// OpenFile decrypts the sealed blob at src into dst, atomically: dst appears
// only when every frame has verified.
func (e *Engine) OpenFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeAtomically(dst, func(w io.Writer) error {
		_, err := e.OpenBlob(ctx, w, in)
		return err
	})
}

func writeAtomically(dst string, fill func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-"+filepath.Base(dst)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	bw := bufio.NewWriter(tmp)
	if err := fill(bw); err != nil {
		tmp.Close()
		return err
	}
	if err := bw.Flush(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
