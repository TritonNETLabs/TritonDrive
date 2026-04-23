package crypto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"testing"
)

// sampleMeta is a real file's metadata: stored blocks and a hole.
func sampleMeta(t testing.TB) (*fixture, FileMeta, []byte) {
	f := newFixture(t)
	data := payload(3, 3*tBlock+20)
	clear(data[tBlock : 2*tBlock]) // block 1 is a hole
	return f, f.write(data), data
}

func TestFileMetaRoundTrip(t *testing.T) {
	f, m, data := sampleMeta(t)
	raw, err := m.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if want := 4 + 1 + 4 + 2 + 8 + 16 + 1 + len(m.Key.KEK) + 2 + len(m.Key.Wrapped) + 4 + 64*4; len(raw) != want {
		t.Fatalf("encoding is %d bytes, want %d", len(raw), want)
	}
	var back FileMeta
	if err := back.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, m) {
		t.Fatalf("round trip changed the metadata:\n%+v\n%+v", back, m)
	}
	f.mustEqual(back, data)
	if !m.Blocks[1].IsHole() || len(m.BlockIDs()) != 3 {
		t.Fatalf("holes: %v, ids %d", m.Blocks[1].IsHole(), len(m.BlockIDs()))
	}

	// An empty file.
	empty := f.write(nil)
	raw, _ = empty.MarshalBinary()
	var e2 FileMeta
	if err := e2.UnmarshalBinary(raw); err != nil || e2.Size != 0 || len(e2.Blocks) != 0 {
		t.Fatalf("empty file round trip: %+v, %v", e2, err)
	}

	// Clone is deep.
	c := m.Clone()
	c.Key.Wrapped[0] ^= 1
	c.Blocks[0].Salt[0] ^= 1
	if m.Key.Wrapped[0] == c.Key.Wrapped[0] || m.Blocks[0].Salt == c.Blocks[0].Salt {
		t.Fatal("Clone shares memory with the original")
	}
}

func TestFileMetaRejectsMalformed(t *testing.T) {
	_, good, _ := sampleMeta(t)
	mutate := map[string]func(m *FileMeta){
		"format":             func(m *FileMeta) { m.Format = 2 },
		"frame too small":    func(m *FileMeta) { m.FrameSize = MinFrameSize - 1 },
		"frame too large":    func(m *FileMeta) { m.FrameSize = FrameSize + 1 },
		"no frames":          func(m *FileMeta) { m.BlockFrames = 0 },
		"negative size":      func(m *FileMeta) { m.Size = -1 },
		"too few blocks":     func(m *FileMeta) { m.Blocks = m.Blocks[:3] },
		"too many blocks":    func(m *FileMeta) { m.Blocks = append(m.Blocks, m.Blocks[0]) },
		"size mismatch":      func(m *FileMeta) { m.Size += tBlock },
		"zero key id":        func(m *FileMeta) { m.Key.ID = [KeyIDSize]byte{} },
		"no KEK":             func(m *FileMeta) { m.Key.KEK = "" },
		"long KEK":           func(m *FileMeta) { m.Key.KEK = string(make([]byte, 256)) },
		"no wrapped key":     func(m *FileMeta) { m.Key.Wrapped = nil },
		"hole with salt":     func(m *FileMeta) { m.Blocks[1].Salt[0] = 1 },
		"block without salt": func(m *FileMeta) { m.Blocks[0].Salt = [SaltSize]byte{} },
	}
	for name, fn := range mutate {
		m := good.Clone()
		fn(&m)
		if err := m.Validate(); !errors.Is(err, ErrInvalidMeta) {
			t.Errorf("%s: Validate = %v", name, err)
		}
		if _, err := m.MarshalBinary(); err == nil {
			t.Errorf("%s: MarshalBinary accepted it", name)
		}
	}

	raw, _ := good.MarshalBinary()
	var m FileMeta
	for n := 0; n < len(raw); n++ {
		if err := m.UnmarshalBinary(raw[:n]); !errors.Is(err, ErrInvalidMeta) {
			t.Fatalf("truncated to %d bytes: %v", n, err)
		}
	}
	for name, bad := range map[string][]byte{
		"trailing byte": append(bytes.Clone(raw), 0),
		"bad magic":     append([]byte("XDF1"), raw[4:]...),
		"huge size":     setU64(raw, 11, 1<<63),
		"block count":   setU32(raw, len(raw)-4*64-4, 5),
	} {
		if err := m.UnmarshalBinary(bad); !errors.Is(err, ErrInvalidMeta) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func setU64(b []byte, at int, v uint64) []byte {
	c := bytes.Clone(b)
	binary.BigEndian.PutUint64(c[at:], v)
	return c
}

func setU32(b []byte, at int, v uint32) []byte {
	c := bytes.Clone(b)
	binary.BigEndian.PutUint32(c[at:], v)
	return c
}

func FuzzDecodeFileMeta(f *testing.F) {
	_, m, _ := sampleMeta(f)
	raw, _ := m.MarshalBinary()
	f.Add(raw)
	f.Add([]byte("TDF1"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		var m FileMeta
		if err := m.UnmarshalBinary(data); err != nil {
			if !errors.Is(err, ErrInvalidMeta) {
				t.Fatalf("error not ErrInvalidMeta: %v", err)
			}
			return
		}
		again, err := m.MarshalBinary()
		if err != nil || !bytes.Equal(again, data) {
			t.Fatalf("decoded metadata does not re-encode to its input: %v", err)
		}
	})
}
