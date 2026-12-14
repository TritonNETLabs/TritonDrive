package crypto

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// FileKey is a file's data key as stored: wrapped by a KEK. The DEK itself is
// never stored.
type FileKey struct {
	// ID names this key. It is bound into the wrapping and into every frame,
	// so a wrapped key or a frame cannot be moved to another file key.
	ID [KeyIDSize]byte
	// KEK is the id of the key-encryption key that wrapped the DEK.
	KEK string
	// Wrapped is the DEK sealed by that KEK.
	Wrapped []byte
}

// BlockRef is one block of a file: its Layer 1 id and the salt its key was
// derived from. A zero ID is a hole: the block is all zeros and stored
// nowhere.
type BlockRef struct {
	ID   blockstore.BlockID
	Salt [SaltSize]byte
}

// IsHole reports whether the block is an unstored run of zeros.
func (b BlockRef) IsHole() bool { return b.ID.IsZero() }

// FileMeta is everything needed to read one version of a file: Layer 3
// stores it per file version. It is integrity-critical -- the salts are what
// defeat rollback -- so it must be kept as trusted state, but it is not
// secret: the data key inside is wrapped.
type FileMeta struct {
	Format      int
	FrameSize   int
	BlockFrames int
	Size        int64
	Key         FileKey
	Blocks      []BlockRef
}

// Clone returns a deep copy.
func (m FileMeta) Clone() FileMeta {
	m.Key.Wrapped = bytes.Clone(m.Key.Wrapped)
	m.Blocks = append([]BlockRef(nil), m.Blocks...)
	return m
}

// BlockIDs lists the stored blocks the file references, in order, holes
// left out.
func (m FileMeta) BlockIDs() []blockstore.BlockID {
	var out []blockstore.BlockID
	for _, b := range m.Blocks {
		if !b.IsHole() {
			out = append(out, b.ID)
		}
	}
	return out
}

func (m FileMeta) geometry() (geometry, error) { return newGeometry(m.FrameSize, m.BlockFrames) }

// BlockPlainSize is how many plaintext bytes each block of the file holds
// (every block but the last is full). Layer 3 buffers writes per block of
// this size.
func (m FileMeta) BlockPlainSize() int64 {
	return int64(m.FrameSize-TagOverhead) * int64(m.BlockFrames)
}

// BlockPlainSize is the block size of files this engine creates.
func (e *Engine) BlockPlainSize() int64 { return e.geom.block }

// SmallBlockPlainSize is the block size of the files it creates with small
// blocks (Options.SmallBlockFrames).
func (e *Engine) SmallBlockPlainSize() int64 { return e.small.block }

// Validate checks the metadata is well-formed and self-consistent.
func (m FileMeta) Validate() error {
	if m.Format != FormatVersion {
		return fmt.Errorf("%w: format %d, this build reads %d", ErrInvalidMeta, m.Format, FormatVersion)
	}
	g, err := m.geometry()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidMeta, err)
	}
	if m.Size < 0 {
		return fmt.Errorf("%w: negative size", ErrInvalidMeta)
	}
	if err := m.Key.validate(); err != nil {
		return err
	}
	if want := g.blocks(m.Size); int64(len(m.Blocks)) != want {
		return fmt.Errorf("%w: %d blocks recorded for %d bytes, want %d", ErrInvalidMeta, len(m.Blocks), m.Size, want)
	}
	for i, b := range m.Blocks {
		zeroSalt := b.Salt == [SaltSize]byte{}
		if b.IsHole() != zeroSalt {
			return fmt.Errorf("%w: block %d: a hole has neither id nor salt, a stored block has both", ErrInvalidMeta, i)
		}
	}
	return nil
}

func (k FileKey) validate() error {
	switch {
	case k.ID == [KeyIDSize]byte{}:
		return fmt.Errorf("%w: zero file key id", ErrInvalidMeta)
	case k.KEK == "" || len(k.KEK) > 255:
		return fmt.Errorf("%w: KEK id must be 1-255 bytes", ErrInvalidMeta)
	case len(k.Wrapped) == 0 || len(k.Wrapped) > 0xffff:
		return fmt.Errorf("%w: wrapped key must be 1-65535 bytes", ErrInvalidMeta)
	}
	return nil
}

var metaMagic = []byte("TDF1")

// MarshalBinary encodes the metadata compactly: a fixed header, the file
// key, then 64 bytes per block.
func (m FileMeta) MarshalBinary() ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(64 + len(m.Key.KEK) + len(m.Key.Wrapped) + 64*len(m.Blocks))
	b.Write(metaMagic)
	b.WriteByte(byte(m.Format))
	binary.Write(&b, binary.BigEndian, uint32(m.FrameSize))
	binary.Write(&b, binary.BigEndian, uint16(m.BlockFrames))
	binary.Write(&b, binary.BigEndian, uint64(m.Size))
	writeKey(&b, m.Key)
	binary.Write(&b, binary.BigEndian, uint32(len(m.Blocks)))
	for _, blk := range m.Blocks {
		b.Write(blk.ID[:])
		b.Write(blk.Salt[:])
	}
	return b.Bytes(), nil
}

func writeKey(b *bytes.Buffer, k FileKey) {
	b.Write(k.ID[:])
	b.WriteByte(byte(len(k.KEK)))
	b.WriteString(k.KEK)
	binary.Write(b, binary.BigEndian, uint16(len(k.Wrapped)))
	b.Write(k.Wrapped)
}

// UnmarshalBinary decodes and validates metadata written by MarshalBinary.
func (m *FileMeta) UnmarshalBinary(data []byte) error {
	r := reader{b: data}
	if !bytes.Equal(r.take(len(metaMagic)), metaMagic) {
		return fmt.Errorf("%w: not file metadata", ErrInvalidMeta)
	}
	out := FileMeta{
		Format:      int(r.u8()),
		FrameSize:   int(r.u32()),
		BlockFrames: int(r.u16()),
		Size:        int64(r.u64()),
		Key:         readKey(&r),
	}
	n := int64(r.u32())
	if r.err == nil && n*64 != int64(len(r.b)-r.off) {
		return fmt.Errorf("%w: %d blocks declared, %d bytes of block data", ErrInvalidMeta, n, len(r.b)-r.off)
	}
	for i := int64(0); i < n && r.err == nil; i++ {
		var blk BlockRef
		copy(blk.ID[:], r.take(32))
		copy(blk.Salt[:], r.take(SaltSize))
		out.Blocks = append(out.Blocks, blk)
	}
	if r.err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidMeta, r.err)
	}
	if out.Size < 0 {
		return fmt.Errorf("%w: size overflows", ErrInvalidMeta)
	}
	if err := out.Validate(); err != nil {
		return err
	}
	*m = out
	return nil
}

func readKey(r *reader) FileKey {
	var k FileKey
	copy(k.ID[:], r.take(KeyIDSize))
	k.KEK = string(r.take(int(r.u8())))
	k.Wrapped = bytes.Clone(r.take(int(r.u16())))
	return k
}

// reader is a bounds-checked cursor: after the first short read every call
// returns zero values and err records the problem.
type reader struct {
	b   []byte
	off int
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || len(r.b)-r.off < n {
		r.err = fmt.Errorf("truncated at byte %d", r.off)
		return nil
	}
	out := r.b[r.off : r.off+n]
	r.off += n
	return out
}

func (r *reader) u8() uint8 {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) u16() uint16 {
	if b := r.take(2); b != nil {
		return binary.BigEndian.Uint16(b)
	}
	return 0
}

func (r *reader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}
